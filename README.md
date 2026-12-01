# proxysql-top

`proxysql-top` is a btop-style terminal dashboard for [ProxySQL](https://proxysql.com/).

By default, it samples ProxySQL once a second and keeps the samples in memory. For longer
windows, it also reads snapshots from `stats_history` to show data from before the dashboard
started. It connects through ProxySQL's read-only stats account.

It shows:

- queries per second
- connections from the apps to ProxySQL and from ProxySQL to MySQL
- pool health per hostgroup: status, connections in use, connect errors, slow queries, pool
  failures, aborted clients and query errors
- a latency histogram for all commands or a single command
- running queries with Docker container names when the client IP matches a container
- a sortable list of top queries for the selected window. Press `enter` to see the selected query's full digest text.

## Install

On Linux or macOS, download the latest release into `/usr/local/bin`:

```bash
curl -fsSL https://raw.githubusercontent.com/WahidinAji/proxysql-top/main/install.sh | sh
```

Run the same command again to upgrade. The script needs sudo to write to `/usr/local/bin`.
To install somewhere else or pin a release, set the variables on `sh`:

```bash
curl -fsSL https://raw.githubusercontent.com/WahidinAji/proxysql-top/main/install.sh | BIN_DIR=~/.local/bin VERSION=v0.1.0 sh
```

The release binaries are static, so the server doesn't need Go. To build from source, you need
Go 1.24 or newer:

```bash
git clone https://github.com/WahidinAji/proxysql-top.git
cd proxysql-top
GOTOOLCHAIN=local go build -o proxysql-top .
ln -sfn "$PWD/proxysql-top" ~/.local/bin/proxysql-top
```

## Profiles

Save each ProxySQL instance's settings in `~/.config/proxysql-top/<name>.conf`. The default
profile is `default.conf`. To use `beta.conf`, run `proxysql-top -profile beta`.

```ini
addr            = 127.0.0.1:6032                 # ProxySQL admin interface
credentials     = ~/path/to/stats.credentials    # file with 'user: ' and 'password: ' lines
name            = shop                           # header label
compose_project = shop                           # shortens client container names
cap             = 20                             # connection cap to MySQL; omit to hide it
interval        = 1s
```

Flags with the same names override the profile, for example `proxysql-top -addr host:6032`.

## What ProxySQL needs

- Add a read-only account to `admin-stats_credentials`. If you connect through a published
  Docker port, use a name other than `stats`. ProxySQL restricts that username to local connections.
- Make the admin port reachable from the dashboard. If both run on the same Docker host, publish
  the port on loopback as `127.0.0.1:6032:6032` and set `mysql_ifaces="0.0.0.0:6032"` in the container.
- Mount `/var/lib/proxysql` on a volume to keep history when you recreate the container.
- To include older query digests in the top-queries list, set `admin-stats_mysql_query_digest_to_disk=60`.
  ProxySQL then saves digests every minute. It doesn't prune `stats_history.history_mysql_query_digest`,
  so delete old rows when you no longer need them.

## Keys

| Key | Action |
|---|---|
| `1` to `6` | Set the time window to 5m, 1h, 8h, 24h, 7d, or 30d. |
| `s` | Sort top queries by total time, average time, calls, or maximum time. |
| `↑` `↓` | Select a query. Press `enter` to see its digest text or `esc` to go back. |
| `c` | Cycle through latency histograms for all commands or a single command. |
| `t` | Cycle through dark, light, and terminal themes. The dashboard saves your choice. |
| `r` | Reload history. |
| `q` | Quit. |

The dark and light themes set their own background. The terminal theme uses your terminal's
colours. Use `-theme dark`, `-theme light`, or `-theme terminal` to pick a theme for one run.

## Tests

```bash
GOTOOLCHAIN=local go test ./...
```
