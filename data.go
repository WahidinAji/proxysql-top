package main

import (
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

// ProxySQL's admin interface has no prepared statements, so every query is a plain string
// built from numbers this program computes. Nothing user-typed goes into SQL.

func readCredentials(path string) (user, pass string, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", "", err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if v, ok := strings.CutPrefix(line, "user: "); ok {
			user = strings.TrimSpace(v)
		}
		if v, ok := strings.CutPrefix(line, "password: "); ok {
			pass = strings.TrimSpace(v)
		}
	}
	if user == "" || pass == "" {
		return "", "", fmt.Errorf("%s needs 'user: ' and 'password: ' lines", path)
	}
	return user, pass, nil
}

func openDB(addr, user, pass string) (*sql.DB, error) {
	cfg := mysql.NewConfig()
	cfg.User, cfg.Passwd = user, pass
	cfg.Net, cfg.Addr = "tcp", addr
	cfg.Timeout = 3 * time.Second
	cfg.ReadTimeout = 10 * time.Second
	cfg.AllowNativePasswords = true
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(3)
	db.SetConnMaxLifetime(10 * time.Minute)
	return db, nil
}

// rowsOf returns every value as a string; ProxySQL's admin interface sends text anyway.
func rowsOf(db *sql.DB, q string) ([][]string, error) {
	rows, err := db.Query(q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out [][]string
	for rows.Next() {
		vals := make([]sql.NullString, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := make([]string, len(cols))
		for i, v := range vals {
			row[i] = v.String
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func num(s string) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return 0
	}
	return v
}

type poolRow struct {
	hostgroup, status                       string
	used, free, ok, connErr, maxUsed, latUs float64
}

type procRow struct {
	session, client, command string
	timeMs                   float64
	info                     string
}

// latency buckets, merged from ProxySQL's twelve into six.
var latLabels = []string{"<100µs", "<1ms", "<10ms", "<100ms", "<1s", "≥1s"}

type liveData struct {
	at       time.Time
	sample   point
	uptime   float64
	activeTx float64
	pool     []poolRow
	procs    []procRow
	latency  map[string][6]float64 // per command, plus "ALL"
	commands []string              // commands with traffic, busiest first
	errKinds float64
	errCount float64
	err      error
}

func fetchLive(db *sql.DB) liveData {
	d := liveData{at: time.Now(), latency: map[string][6]float64{}}
	d.sample.t = float64(d.at.UnixNano()) / 1e9

	g, err := rowsOf(db, `SELECT Variable_Name, Variable_Value FROM stats_mysql_global WHERE Variable_Name IN
		('Questions','Slow_queries','ConnPool_get_conn_failure','Client_Connections_aborted',
		 'Client_Connections_connected','Server_Connections_connected','ProxySQL_Uptime','Active_Transactions')`)
	if err != nil {
		d.err = err
		return d
	}
	for _, r := range g {
		v := num(r[1])
		switch r[0] {
		case "Questions":
			d.sample.counters[cQuestions] = v
		case "Slow_queries":
			d.sample.counters[cSlow] = v
		case "ConnPool_get_conn_failure":
			d.sample.counters[cConnFail] = v
		case "Client_Connections_aborted":
			d.sample.counters[cAborted] = v
		case "Client_Connections_connected":
			d.sample.gauges[gClient] = v
		case "Server_Connections_connected":
			d.sample.gauges[gServer] = v
		case "ProxySQL_Uptime":
			d.uptime = v
		case "Active_Transactions":
			d.activeTx = v
		}
	}

	if rows, err := rowsOf(db, `SELECT hostgroup, status, ConnUsed, ConnFree, ConnOK, ConnERR, MaxConnUsed, Latency_us
		FROM stats_mysql_connection_pool ORDER BY hostgroup`); err == nil {
		for _, r := range rows {
			d.pool = append(d.pool, poolRow{r[0], r[1], num(r[2]), num(r[3]), num(r[4]), num(r[5]), num(r[6]), num(r[7])})
		}
	} else {
		d.err = err
	}

	if rows, err := rowsOf(db, `SELECT SessionID, cli_host, command, time_ms, COALESCE(info, '')
		FROM stats_mysql_processlist WHERE command <> 'Sleep' ORDER BY time_ms DESC LIMIT 50`); err == nil {
		for _, r := range rows {
			d.procs = append(d.procs, procRow{r[0], r[1], r[2], num(r[3]), oneLine(r[4])})
		}
	} else {
		d.err = err
	}

	if rows, err := rowsOf(db, `SELECT Command, Total_cnt, cnt_100us, cnt_500us + cnt_1ms, cnt_5ms + cnt_10ms,
		cnt_50ms + cnt_100ms, cnt_500ms + cnt_1s, cnt_5s + cnt_10s + cnt_INFs
		FROM stats_mysql_commands_counters WHERE Total_cnt > 0 ORDER BY Total_cnt DESC`); err == nil {
		var all [6]float64
		for _, r := range rows {
			var b [6]float64
			for i := range b {
				b[i] = num(r[2+i])
				all[i] += b[i]
			}
			d.latency[r[0]] = b
			d.commands = append(d.commands, r[0])
		}
		d.latency["ALL"] = all
	} else {
		d.err = err
	}

	if rows, err := rowsOf(db, `SELECT COUNT(*), COALESCE(SUM(count_star), 0) FROM stats_mysql_errors`); err == nil && len(rows) == 1 {
		d.errKinds, d.errCount = num(rows[0][0]), num(rows[0][1])
	}
	return d
}

// fetchHistory reads ProxySQL's saved snapshots for [from, now]: hourly rollups for long
// windows, then the per-minute rows after the last full hour.
func fetchHistory(db *sql.DB, from float64, hourly bool) ([]point, error) {
	const cols = `Questions, Slow_queries, ConnPool_get_conn_failure, Client_Connections_aborted,
		Client_Connections_connected, Server_Connections_connected`
	parse := func(r []string, shift float64) point {
		p := point{t: num(r[0]) + shift}
		for c := 0; c < nCounters; c++ {
			p.counters[c] = num(r[1+c])
		}
		p.gauges[gClient], p.gauges[gServer] = num(r[5]), num(r[6])
		return p
	}

	var pts []point
	minuteFrom := from - 120
	if hourly {
		// An hourly row is stamped with the hour's start; its counters are the value at the end.
		rows, err := rowsOf(db, fmt.Sprintf(`SELECT timestamp, %s FROM stats_history.mysql_connections_hour
			WHERE timestamp >= %d ORDER BY timestamp`, cols, int64(from-7200)))
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			pts = append(pts, parse(r, 3600))
		}
		if len(pts) > 0 {
			minuteFrom = pts[len(pts)-1].t
		}
	}
	rows, err := rowsOf(db, fmt.Sprintf(`SELECT timestamp, %s FROM stats_history.mysql_connections
		WHERE timestamp >= %d ORDER BY timestamp`, cols, int64(minuteFrom)))
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		pts = append(pts, parse(r, 0))
	}
	return pts, nil
}

type digestRow struct {
	digest, text                         string
	calls, sumUs, minUs, maxUs, rowsSent float64
	firstSeen, lastSeen                  float64
}

var sortModes = []struct{ name, expr string }{
	{"total time", "SUM(sum_time)"},
	{"avg time", "SUM(sum_time) * 1.0 / SUM(count_star)"},
	{"calls", "SUM(count_star)"},
	{"max time", "MAX(max_time)"},
}

// fetchDigests adds the live digest table (the current minute) to the saved minutes since from.
func fetchDigests(db *sql.DB, from float64, sortMode int) ([]digestRow, error) {
	const cols = "digest, digest_text, count_star, sum_time, min_time, max_time, first_seen, last_seen, sum_rows_sent"
	q := fmt.Sprintf(`SELECT digest, MAX(digest_text), SUM(count_star), SUM(sum_time), MIN(min_time), MAX(max_time),
		MIN(first_seen), MAX(last_seen), SUM(sum_rows_sent)
		FROM (SELECT %s FROM stats_mysql_query_digest
		      UNION ALL SELECT %s FROM stats_history.history_mysql_query_digest WHERE dump_time >= %d)
		GROUP BY digest ORDER BY %s DESC LIMIT 200`, cols, cols, int64(from), sortModes[sortMode].expr)
	rows, err := rowsOf(db, q)
	if err != nil {
		return nil, err
	}
	out := make([]digestRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, digestRow{
			digest: r[0], text: oneLine(r[1]),
			calls: num(r[2]), sumUs: num(r[3]), minUs: num(r[4]), maxUs: num(r[5]),
			firstSeen: num(r[6]), lastSeen: num(r[7]), rowsSent: num(r[8]),
		})
	}
	return out, nil
}

// containerNames maps Docker container IPs to short service names, e.g. "worker-long".
// Best effort: without Docker access the TUI shows IPs.
func containerNames(project string) map[string]string {
	names := map[string]string{}
	ids, err := exec.Command("docker", "ps", "-q").Output()
	if err != nil || len(strings.TrimSpace(string(ids))) == 0 {
		return names
	}
	args := append([]string{"inspect", "-f", `{{.Name}}{{range .NetworkSettings.Networks}} {{.IPAddress}}{{end}}`},
		strings.Fields(string(ids))...)
	out, err := exec.Command("docker", args...).Output()
	if err != nil {
		return names
	}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		name := strings.TrimPrefix(f[0], "/")
		if project != "" {
			name = strings.TrimPrefix(name, project+"-")
		}
		name = strings.TrimSuffix(name, "-1")
		for _, ip := range f[1:] {
			names[ip] = name
		}
	}
	return names
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
