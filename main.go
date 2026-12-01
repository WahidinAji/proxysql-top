// proxysql-top: a btop-style terminal dashboard for ProxySQL.
//
// While it runs it samples ProxySQL every second and keeps those samples in memory. For longer
// windows it reads the snapshots ProxySQL saves itself (stats_history), so the graphs reach back
// to before the dashboard was opened. It logs in as ProxySQL's read-only stats user.
package main

import (
	"database/sql"
	"flag"
	"fmt"
	"math"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

type window struct {
	label  string
	dur    time.Duration
	hourly bool // read hourly rollups instead of per-minute rows
}

var windows = []window{
	{"5m", 5 * time.Minute, false},
	{"1h", time.Hour, false},
	{"8h", 8 * time.Hour, false},
	{"24h", 24 * time.Hour, false},
	{"7d", 7 * 24 * time.Hour, true},
	{"30d", 30 * 24 * time.Hour, true},
}

const keepLive = 20 * time.Minute

var (
	cDim    = lipgloss.Color("245")
	cBorder = lipgloss.Color("240")
	cBlue   = lipgloss.Color("39")
	cGreen  = lipgloss.Color("42")
	cCyan   = lipgloss.Color("44")
	cPurple = lipgloss.Color("141")
	cYellow = lipgloss.Color("214")
	cRed    = lipgloss.Color("196")

	sDim    = lipgloss.NewStyle().Foreground(cDim)
	sBorder = lipgloss.NewStyle().Foreground(cBorder)
	sBold   = lipgloss.NewStyle().Bold(true)
	sSel    = lipgloss.NewStyle().Reverse(true)
)

func fg(c lipgloss.Color) lipgloss.Style { return lipgloss.NewStyle().Foreground(c) }

type config struct {
	addr, name, project string
	cap                 float64
	interval            time.Duration
}

type (
	tickMsg struct{}
	liveMsg liveData
	histMsg struct {
		win int
		pts []point
		err error
	}
	digMsg struct {
		win, sort int
		rows      []digestRow
		err       error
	}
	namesMsg map[string]string
)

type model struct {
	db  *sql.DB
	cfg config

	win  int
	live []point
	cur  liveData
	base liveData // first good sample, for "since you opened" alerts
	err  error

	hist        []point
	histWin     int
	histAt      time.Time
	histLoading bool
	histErr     error

	digests    []digestRow
	digAt      time.Time
	digLoading bool
	digErr     error
	sortMode   int
	sel        int
	selDigest  string
	detail     bool

	theme   int
	latCmd  int // 0 = all commands
	names   map[string]string
	namesAt time.Time

	width, height int
}

func (m model) Init() tea.Cmd {
	return tea.Batch(m.fetchLive(), m.fetchHist(), m.fetchDigests(), m.fetchNames())
}

func (m model) fetchLive() tea.Cmd {
	return func() tea.Msg { return liveMsg(fetchLive(m.db)) }
}

func (m *model) fetchHist() tea.Cmd {
	m.histLoading = true
	win, db := m.win, m.db
	from := float64(time.Now().Add(-windows[win].dur).Unix())
	return func() tea.Msg {
		pts, err := fetchHistory(db, from, windows[win].hourly)
		return histMsg{win, pts, err}
	}
}

func (m *model) fetchDigests() tea.Cmd {
	m.digLoading = true
	win, sortMode, db := m.win, m.sortMode, m.db
	from := float64(time.Now().Add(-windows[win].dur).Unix())
	return func() tea.Msg {
		rows, err := fetchDigests(db, from, sortMode)
		return digMsg{win, sortMode, rows, err}
	}
}

func (m *model) fetchNames() tea.Cmd {
	m.namesAt = time.Now()
	project := m.cfg.project
	return func() tea.Msg { return namesMsg(containerNames(project)) }
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height

	case tea.KeyMsg:
		switch msg.String() {
		case "q", "ctrl+c":
			return m, tea.Quit
		case "1", "2", "3", "4", "5", "6":
			i, _ := strconv.Atoi(msg.String())
			if i-1 != m.win {
				m.win = i - 1
				return m, tea.Batch(m.fetchHist(), m.fetchDigests())
			}
		case "s":
			m.sortMode = (m.sortMode + 1) % len(sortModes)
			return m, m.fetchDigests()
		case "up", "k":
			m.moveSel(-1)
		case "down", "j":
			m.moveSel(1)
		case "pgup":
			m.moveSel(-10)
		case "pgdown":
			m.moveSel(10)
		case "enter":
			m.detail = !m.detail && len(m.digests) > 0
		case "esc":
			m.detail = false
		case "c":
			m.latCmd = (m.latCmd + 1) % (len(m.cur.commands) + 1)
		case "t":
			m.theme = (m.theme + 1) % len(themes)
			applyTheme(themes[m.theme])
			saveTheme(m.theme)
		case "r":
			return m, tea.Batch(m.fetchHist(), m.fetchDigests(), m.fetchNames())
		}

	case tickMsg:
		return m, m.fetchLive()

	case liveMsg:
		d := liveData(msg)
		m.err = d.err
		cmds := []tea.Cmd{tea.Tick(m.cfg.interval, func(time.Time) tea.Msg { return tickMsg{} })}
		if d.err == nil {
			m.cur = d
			if m.base.at.IsZero() {
				m.base = d
			}
			m.live = append(m.live, d.sample)
			cutoff := float64(time.Now().Add(-keepLive).Unix())
			for len(m.live) > 0 && m.live[0].t < cutoff {
				m.live = m.live[1:]
			}
		}
		if !m.histLoading && time.Since(m.histAt) > time.Minute {
			cmds = append(cmds, m.fetchHist())
		}
		if !m.digLoading && time.Since(m.digAt) > 5*time.Second {
			cmds = append(cmds, m.fetchDigests())
		}
		if time.Since(m.namesAt) > time.Minute {
			cmds = append(cmds, m.fetchNames())
		}
		return m, tea.Batch(cmds...)

	case histMsg:
		if msg.win == m.win {
			m.histLoading = false
			m.histAt = time.Now()
			m.histErr = msg.err
			if msg.err == nil {
				m.hist, m.histWin = msg.pts, msg.win
			}
		}

	case digMsg:
		if msg.win == m.win && msg.sort == m.sortMode {
			m.digLoading = false
			m.digAt = time.Now()
			m.digErr = msg.err
			if msg.err == nil {
				m.digests = msg.rows
				m.sel = 0
				for i, r := range m.digests {
					if r.digest == m.selDigest {
						m.sel = i
					}
				}
				m.syncSel()
			}
		}

	case namesMsg:
		m.names = msg
	}
	return m, nil
}

func (m *model) moveSel(by int) {
	m.sel = max(0, min(len(m.digests)-1, m.sel+by))
	m.syncSel()
}

func (m *model) syncSel() {
	if m.sel >= 0 && m.sel < len(m.digests) {
		m.selDigest = m.digests[m.sel].digest
	}
}

// ---- view ----

func (m model) View() string {
	if m.width == 0 {
		return "starting…"
	}
	W, H := max(m.width, 80), m.height
	now := time.Now()
	win := windows[m.win]
	from, to := float64(now.Add(-win.dur).UnixNano())/1e9, float64(now.UnixNano())/1e9

	var hist []point
	if m.histWin == m.win {
		hist = m.hist
	}
	tl := newTimeline(hist, m.live)

	var out []string
	out = append(out, m.header(W))

	// Queries per second.
	qpsH := max(4, min(10, (H-30)/2+4))
	inner := W - 2
	cols := inner - 7
	qps := tl.rates(cQuestions, from, to, cols)
	_, peak := stats(qps)
	nowRate := math.NaN()
	if n := len(m.live); n >= 2 {
		a, b := m.live[n-2], m.live[n-1]
		nowRate = (b.counters[cQuestions] - a.counters[cQuestions]) / (b.t - a.t)
	}
	total := tl.delta(cQuestions, from, to)
	span := to - from
	if !tl.empty() {
		span = to - math.Max(from, tl.pts[0].t)
	}
	title := fmt.Sprintf("Queries/s  now %s  avg %s  peak %s  · %s queries in %s  · 1 column = %s",
		fg(cBlue).Render(fmtNum(nowRate)), fmtNum(total/math.Max(span, 1)), fmtNum(peak),
		fmtInt(total), win.label, colDur(win.dur, cols))
	// Say where the data starts, so an empty left side reads as "no history", not "no traffic".
	if !tl.empty() && tl.pts[0].t > from+2*(to-from)/float64(cols) {
		first := time.Unix(int64(tl.pts[0].t), 0)
		layout := "15:04"
		if now.Sub(first) > 20*time.Hour {
			layout = "Jan 02 15:04"
		}
		title += fg(cYellow).Render("  · data from " + first.Format(layout))
	}
	out = append(out, box(title, chartLines(qps, niceMax(peak, 1), qpsH, cBlue, from, to, win, cols), W, 0)...)

	// Connections, app side and MySQL side, on one scale.
	half := W / 2
	ccols := half - 2 - 7
	app := tl.gaugeCols(gClient, from, to, ccols)
	srv := tl.gaugeCols(gServer, from, to, W-half-2-7)
	appNow, appPeak := stats(app)
	srvNow, srvPeak := stats(srv)
	scale := niceMax(math.Max(appPeak, srvPeak), 5)
	left := box(fmt.Sprintf("App → ProxySQL  now %s  peak %s", fg(cCyan).Render(fmtNum(appNow)), fmtNum(appPeak)),
		chartLines(app, scale, 3, cCyan, from, to, win, ccols), half, 0)
	right := box(fmt.Sprintf("ProxySQL → MySQL  now %s  peak %s%s", fg(cGreen).Render(fmtNum(srvNow)), fmtNum(srvPeak), m.capText()),
		chartLines(srv, scale, 3, cGreen, from, to, win, W-half-2-7), W-half, 0)
	out = append(out, joinH(left, right)...)

	// Pool and health, latency, running queries.
	midH := 11
	poolW, latW := 40, 38
	if W < 120 {
		poolW, latW = 36, 34
	}
	pool := box("Pool & health", m.poolLines(tl, from, to, win), poolW, midH)
	lat := box(m.latTitle(), m.latLines(latW-2), latW, midH)
	run := box(fmt.Sprintf("Running now (%d)", len(m.cur.procs)), m.procLines(W-poolW-latW-2), W-poolW-latW, midH)
	out = append(out, joinH(pool, lat, run)...)

	// Top queries, or one query's details.
	rest := H - len(out) - 1
	if rest >= 4 {
		if m.detail && m.sel < len(m.digests) {
			out = append(out, box("Query details  [esc] back", m.detailLines(W-2), W, rest)...)
		} else {
			out = append(out, box(m.queriesTitle(), m.queryLines(W-2, rest-2), W, rest)...)
		}
	}

	out = append(out, m.footer(W))
	if len(out) > H {
		out = out[:H]
	}
	for len(out) < H {
		out = append(out, "")
	}
	for i := range out {
		out[i] = paint(out[i], W)
	}
	return strings.Join(out, "\n")
}

// capText is the connection cap for titles, or nothing when the profile doesn't give one.
func (m model) capText() string {
	if m.cfg.cap <= 0 {
		return ""
	}
	return "  cap " + fmtNum(m.cfg.cap)
}

func (m model) header(W int) string {
	label := m.cfg.addr
	if m.cfg.name != "" {
		label = m.cfg.name + " · " + label
	}
	left := sBold.Render(" ProxySQL top") + sDim.Render(" · "+label)
	if m.cur.uptime > 0 {
		left += sDim.Render(" · up " + (time.Duration(m.cur.uptime) * time.Second).String())
	}
	var tabs []string
	for i, w := range windows {
		t := fmt.Sprintf("[%d]%s", i+1, w.label)
		if i == m.win {
			tabs = append(tabs, fg(cBlue).Bold(true).Render(t))
		} else {
			tabs = append(tabs, sDim.Render(t))
		}
	}
	right := strings.Join(tabs, " ") + "  " + m.alertBadge() + " "
	gap := W - ansi.StringWidth(left) - ansi.StringWidth(right)
	return left + strings.Repeat(" ", max(1, gap)) + right
}

func (m model) footer(W int) string {
	keys := " 1-6 window · s sort · ↑↓ select · enter details · c latency command · t theme · r reload · q quit"
	status := "updated " + m.cur.at.Format("15:04:05")
	switch {
	case m.err != nil:
		status = fg(cRed).Render("ProxySQL: " + shortErr(m.err))
	case m.histErr != nil:
		status = fg(cYellow).Render("history: " + shortErr(m.histErr))
	case m.digErr != nil:
		status = fg(cYellow).Render("digests: " + shortErr(m.digErr))
	case m.histLoading && m.histWin != m.win:
		status = "loading history…"
	}
	gap := W - ansi.StringWidth(keys) - ansi.StringWidth(status) - 1
	if gap < 1 {
		return ansi.Truncate(status, W, "…")
	}
	return sDim.Render(keys) + strings.Repeat(" ", gap) + status + " "
}

// alerts are the conditions that need a look, worst first.
func (m model) alerts() (red, yellow []string) {
	for _, p := range m.cur.pool {
		if p.status != "ONLINE" {
			red = append(red, "hostgroup "+p.hostgroup+" is "+p.status)
		}
		if m.cfg.cap > 0 && p.used >= 0.8*m.cfg.cap {
			red = append(red, "pool near cap")
		}
		for _, b := range m.base.pool {
			if b.hostgroup == p.hostgroup && p.connErr > b.connErr {
				red = append(red, "new MySQL connect errors")
			}
		}
	}
	if m.cur.errCount > m.base.errCount {
		yellow = append(yellow, "new query errors")
	}
	return red, yellow
}

func (m model) alertBadge() string {
	if m.err != nil {
		return fg(cRed).Bold(true).Render("● offline")
	}
	red, yellow := m.alerts()
	switch {
	case len(red) > 0:
		return fg(cRed).Bold(true).Render("▲ " + red[0])
	case len(yellow) > 0:
		return fg(cYellow).Bold(true).Render("▲ " + yellow[0])
	default:
		return fg(cGreen).Render("● ok")
	}
}

func (m model) poolLines(tl timeline, from, to float64, win window) []string {
	var lines []string
	for _, p := range m.cur.pool {
		st := fg(cGreen).Render(p.status)
		if p.status != "ONLINE" {
			st = fg(cRed).Bold(true).Render(p.status)
		}
		used := fmtNum(p.used)
		if m.cfg.cap > 0 && p.used >= 0.8*m.cfg.cap {
			used = fg(cRed).Render(used)
		}
		lines = append(lines, fmt.Sprintf(" hg%s %s  used %s free %s%s", p.hostgroup, st, used, fmtNum(p.free), m.capText()))
		lines = append(lines, sDim.Render(fmt.Sprintf(" peak used %s · connect errors %s", fmtNum(p.maxUsed), fmtNum(p.connErr))))
	}
	count := func(label string, v float64, bad lipgloss.Color) string {
		s := fmtInt(v)
		if v > 0 {
			s = fg(bad).Render(s)
		}
		return fmt.Sprintf("   %-20s %s", label, s)
	}
	lines = append(lines,
		sDim.Render(" in the last "+win.label+":"),
		count("slow queries (>1 s)", tl.delta(cSlow, from, to), cYellow),
		count("pool get failures", tl.delta(cConnFail, from, to), cRed),
		count("aborted clients", tl.delta(cAborted, from, to), cYellow),
		sDim.Render(" since ProxySQL started:"),
		count("query errors", m.cur.errCount, cYellow),
		sDim.Render(fmt.Sprintf(" open transactions now %s", fmtNum(m.cur.activeTx))),
	)
	return lines
}

func (m model) latCmdName() string {
	if m.latCmd == 0 || m.latCmd > len(m.cur.commands) {
		return "ALL"
	}
	return m.cur.commands[m.latCmd-1]
}

func (m model) latTitle() string {
	return "Latency · " + fg(cPurple).Render(m.latCmdName()) + sDim.Render(" · since start [c]")
}

func (m model) latLines(inner int) []string {
	b := m.cur.latency[m.latCmdName()]
	var total, top float64
	for _, v := range b {
		total += v
		top = math.Max(top, v)
	}
	barW := inner - 7 - 1 - 7 - 5
	colors := []lipgloss.Color{cGreen, cGreen, cBlue, cYellow, cRed, cRed}
	var lines []string
	for i, v := range b {
		n := 0
		if top > 0 {
			n = int(math.Round(v / top * float64(barW)))
		}
		if v > 0 && n == 0 {
			n = 1
		}
		pct := 0.0
		if total > 0 {
			pct = v / total * 100
		}
		lines = append(lines, fmt.Sprintf(" %-6s %s%s %6s %3.0f%%", latLabels[i],
			fg(colors[i]).Render(strings.Repeat("█", n)), strings.Repeat(" ", barW-n), fmtNum(v), pct))
	}
	lines = append(lines, sDim.Render(fmt.Sprintf(" %s queries", fmtInt(total))))
	return lines
}

func (m model) procLines(inner int) []string {
	if len(m.cur.procs) == 0 {
		return []string{sDim.Render(" nothing running right now")}
	}
	var lines []string
	for _, p := range m.cur.procs {
		who := p.client
		if n, ok := m.names[p.client]; ok {
			who = n
		}
		t := fmt.Sprintf("%7s ms", fmtInt(p.timeMs))
		if p.timeMs >= 1000 {
			t = fg(cRed).Render(t)
		} else if p.timeMs >= 100 {
			t = fg(cYellow).Render(t)
		}
		lines = append(lines, ansi.Truncate(fmt.Sprintf("%s  %-16s %s", t, ansi.Truncate(who, 16, "…"), p.info), inner, "…"))
	}
	return lines
}

func (m model) queriesTitle() string {
	return fmt.Sprintf("Top queries · last %s · by %s  %s", windows[m.win].label,
		fg(cBlue).Render(sortModes[m.sortMode].name), sDim.Render("[s]ort [↑↓] [enter]"))
}

func (m model) queryLines(inner, rows int) []string {
	head := sDim.Render(fmt.Sprintf(" %9s %9s %9s %10s  %s", "calls", "avg ms", "max ms", "total ms", "query"))
	lines := []string{head}
	if len(m.digests) == 0 {
		return append(lines, sDim.Render(" no queries in this window"))
	}
	n := rows - 1
	off := 0
	if m.sel >= n {
		off = m.sel - n + 1
	}
	for i := off; i < len(m.digests) && i < off+n; i++ {
		d := m.digests[i]
		avg := d.sumUs / math.Max(d.calls, 1)
		avgS := fmt.Sprintf("%9s", fmtMs(avg))
		if avg >= 100_000 {
			avgS = fg(cRed).Render(avgS)
		} else if avg >= 10_000 {
			avgS = fg(cYellow).Render(avgS)
		}
		line := fmt.Sprintf(" %9s %s %9s %10s  %s", fmtInt(d.calls), avgS, fmtMs(d.maxUs), fmtInt(d.sumUs/1000), d.text)
		line = ansi.Truncate(line, inner, "…")
		if i == m.sel {
			line = sSel.Render(line + strings.Repeat(" ", max(0, inner-ansi.StringWidth(line))))
		}
		lines = append(lines, line)
	}
	return lines
}

func (m model) detailLines(inner int) []string {
	d := m.digests[m.sel]
	ts := func(v float64) string {
		if v > 1e12 { // microseconds
			v /= 1e6
		}
		if v <= 0 {
			return "–"
		}
		return time.Unix(int64(v), 0).Format("2006-01-02 15:04:05")
	}
	lines := []string{
		fmt.Sprintf(" digest %s   in the last %s", d.digest, windows[m.win].label),
		fmt.Sprintf(" calls %s   total %s ms   avg %s ms   min %s ms   max %s ms",
			fmtInt(d.calls), fmtInt(d.sumUs/1000), fmtMs(d.sumUs/math.Max(d.calls, 1)), fmtMs(d.minUs), fmtMs(d.maxUs)),
		fmt.Sprintf(" rows sent %s (%s per call)   first seen %s   last seen %s",
			fmtInt(d.rowsSent), fmtNum(d.rowsSent/math.Max(d.calls, 1)), ts(d.firstSeen), ts(d.lastSeen)),
		"",
	}
	for _, l := range wrap(d.text, inner-2) {
		lines = append(lines, " "+fg(cBlue).Render(l))
	}
	return lines
}

// chartLines draws a bar chart with a scale gutter and a time axis.
func chartLines(vals []float64, scale float64, h int, color lipgloss.Color, from, to float64, win window, cols int) []string {
	bars := barChart(vals, scale, h)
	style := fg(color)
	lines := make([]string, 0, h+1)
	for i, row := range bars {
		label := ""
		switch i {
		case 0:
			label = fmtNum(scale)
		case h - 1:
			label = "0"
		}
		lines = append(lines, sDim.Render(fmt.Sprintf("%6s ", label))+style.Render(row))
	}
	start := timeLabel(from, win)
	mid := timeLabel((from+to)/2, win)
	axis := []rune(strings.Repeat(" ", cols))
	put := func(at int, s string) {
		for i, r := range []rune(s) {
			if at+i >= 0 && at+i < len(axis) {
				axis[at+i] = r
			}
		}
	}
	put(0, start)
	put(cols/2-len(mid)/2, mid)
	put(cols-3, "now")
	lines = append(lines, sDim.Render("       "+string(axis)))
	return lines
}

func timeLabel(t float64, win window) string {
	tm := time.Unix(int64(t), 0)
	switch {
	case win.dur <= 24*time.Hour:
		return tm.Format("15:04")
	case win.dur <= 7*24*time.Hour:
		return tm.Format("Mon 15h")
	default:
		return tm.Format("Jan 02")
	}
}

func colDur(d time.Duration, cols int) string {
	per := d / time.Duration(max(cols, 1))
	switch {
	case per < time.Minute:
		return fmt.Sprintf("%.0fs", per.Seconds())
	case per < time.Hour:
		return fmt.Sprintf("%.0fm", per.Minutes())
	default:
		return fmt.Sprintf("%.1fh", per.Hours())
	}
}

// box draws a rounded border with a title. height 0 means fit the content.
func box(title string, body []string, w, height int) []string {
	inner := w - 2
	if height == 0 {
		height = len(body) + 2
	}
	title = ansi.Truncate(title, inner-4, "…")
	top := sBorder.Render("╭─ ") + sBold.Render(title) + " "
	top += sBorder.Render(strings.Repeat("─", max(0, inner-3-ansi.StringWidth(title))) + "╮")
	lines := []string{top}
	for i := 0; i < height-2; i++ {
		l := ""
		if i < len(body) {
			l = ansi.Truncate(body[i], inner, "…")
		}
		lines = append(lines, sBorder.Render("│")+l+strings.Repeat(" ", max(0, inner-ansi.StringWidth(l)))+sBorder.Render("│"))
	}
	return append(lines, sBorder.Render("╰"+strings.Repeat("─", inner)+"╯"))
}

func joinH(boxes ...[]string) []string {
	n := 0
	for _, b := range boxes {
		n = max(n, len(b))
	}
	out := make([]string, n)
	for _, b := range boxes {
		w := 0
		if len(b) > 0 {
			w = ansi.StringWidth(b[0])
		}
		for i := 0; i < n; i++ {
			if i < len(b) {
				out[i] += b[i]
			} else {
				out[i] += strings.Repeat(" ", w)
			}
		}
	}
	return out
}

func wrap(s string, w int) []string {
	var lines []string
	var cur string
	for _, word := range strings.Fields(s) {
		for len([]rune(word)) > w {
			if cur != "" {
				lines, cur = append(lines, cur), ""
			}
			r := []rune(word)
			lines, word = append(lines, string(r[:w])), string(r[w:])
		}
		switch {
		case cur == "":
			cur = word
		case len([]rune(cur))+1+len([]rune(word)) <= w:
			cur += " " + word
		default:
			lines, cur = append(lines, cur), word
		}
	}
	if cur != "" {
		lines = append(lines, cur)
	}
	return lines
}

func shortErr(err error) string {
	s := oneLine(err.Error())
	if len(s) > 60 {
		s = s[:60] + "…"
	}
	return s
}

func main() {
	var cfg config
	var creds, themeName, profile string
	flag.StringVar(&profile, "profile", "default", "profile to load from "+profilePath("<profile>"))
	flag.StringVar(&cfg.addr, "addr", "127.0.0.1:6032", "ProxySQL admin interface")
	flag.StringVar(&creds, "credentials", "", "file with 'user: ' and 'password: ' lines (ProxySQL's read-only stats user)")
	flag.StringVar(&cfg.name, "name", "", "label shown in the header")
	flag.StringVar(&cfg.project, "compose_project", "", "Docker Compose project, to shorten client container names")
	flag.Float64Var(&cfg.cap, "cap", 0, "ProxySQL's connection cap to MySQL; 0 = don't show (the stats user can't read it)")
	flag.DurationVar(&cfg.interval, "interval", time.Second, "live sampling interval")
	flag.StringVar(&themeName, "theme", "", "dark, light or terminal (default: the last one picked with t, else dark)")
	flag.Parse()

	values, err := loadProfile(profile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "proxysql-top:", err)
		os.Exit(2)
	}
	set := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { set[f.Name] = true })
	for _, k := range profileKeys {
		if v, ok := values[k]; ok && !set[k] {
			if err := flag.Set(k, v); err != nil {
				fmt.Fprintf(os.Stderr, "proxysql-top: %s: %s: %v\n", profilePath(profile), k, err)
				os.Exit(2)
			}
		}
	}
	if creds == "" {
		fmt.Fprintf(os.Stderr, "proxysql-top: no credentials; set credentials = <file> in %s or pass -credentials\n", profilePath(profile))
		os.Exit(2)
	}
	creds = expandHome(creds)
	// The MySQL driver defaults to 3306, but ProxySQL's admin interface listens on 6032.
	if _, _, err := net.SplitHostPort(cfg.addr); err != nil {
		cfg.addr = net.JoinHostPort(strings.Trim(cfg.addr, "[]"), "6032")
	}

	user, pass, err := readCredentials(creds)
	if err != nil {
		fmt.Fprintln(os.Stderr, "proxysql-top:", err)
		os.Exit(1)
	}
	db, err := openDB(cfg.addr, user, pass)
	if err == nil {
		err = db.Ping()
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "proxysql-top: can't reach ProxySQL admin at %s: %v\n", cfg.addr, err)
		os.Exit(1)
	}
	defer db.Close()

	m := model{db: db, cfg: cfg, histWin: -1, theme: savedTheme()}
	if themeName != "" {
		if m.theme = themeIndex(themeName); m.theme < 0 {
			fmt.Fprintln(os.Stderr, "proxysql-top: -theme must be dark, light or terminal")
			os.Exit(2)
		}
	}
	applyTheme(themes[m.theme])
	if _, err := tea.NewProgram(m, tea.WithAltScreen()).Run(); err != nil {
		fmt.Fprintln(os.Stderr, "proxysql-top:", err)
		os.Exit(1)
	}
}
