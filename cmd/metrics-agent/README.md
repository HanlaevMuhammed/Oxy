# metrics-agent

A tiny, dependency-light HTTP server reporting one box's own CPU/RAM/disk
usage — deployed standalone to **both** ENTRY and EXIT. Polled every 60s by
the main `oxy` binary's admin package (see `admin/monitor.go`), which runs
only on ENTRY; EXIT has no other Go process running at all, so this is the
only thing that needs deploying there for monitoring to work.

Reads `/proc/stat` and `/proc/meminfo` directly (Linux-only paths — this
binary is meant to run on the actual servers, not be executed on a dev
machine) and `statfs("/")` via `golang.org/x/sys/unix` for disk usage.

## Building

Cross-compile from this repo for the target servers (adjust `GOARCH` if
they're not x86_64):

```
GOOS=linux GOARCH=amd64 go build -o metrics-agent ./cmd/metrics-agent
```

## Deploying

I have no SSH/network access to either server — apply this yourself. Same
steps on both ENTRY (`91.107.126.96`) and EXIT (`77.221.148.146`); pick
**one shared secret** and use it for both, and for `metrics_token` in this
repo's `config.yaml`.

```
scp metrics-agent root@<server-ip>:/usr/local/bin/metrics-agent
ssh root@<server-ip> 'chmod +x /usr/local/bin/metrics-agent'
```

Then create a systemd unit — `/etc/systemd/system/metrics-agent.service`:

```ini
[Unit]
Description=Server metrics agent (CPU/RAM/disk, polled by oxy admin panel)
After=network.target

[Service]
ExecStart=/usr/local/bin/metrics-agent -addr 127.0.0.1:9100 -token YOUR_SHARED_SECRET_HERE
Restart=on-failure
User=nobody

[Install]
WantedBy=multi-user.target
```

**`-addr 127.0.0.1:9100`, not `0.0.0.0:9100`** — this endpoint has no
purpose being reachable from the public internet at all; the admin
package on ENTRY needs to reach EXIT's agent specifically, which does
require it to listen on a routable address there, not loopback. Two
realistic options for that:

- If ENTRY can already reach EXIT over a private link (e.g. the `wg1`
  tunnel this project already has between them), bind to that tunnel's
  interface address instead of `0.0.0.0`, and point `exit_host` in
  `config.yaml` at that private IP rather than EXIT's public one.
- Otherwise, bind `0.0.0.0` on EXIT and rely on the bearer token alone —
  acceptable given the token is a real secret, but if you'd rather not
  expose the port publicly at all, restrict it with `iptables` to only
  accept connections from ENTRY's IP specifically.

ENTRY's own agent, by contrast, is only ever polled by the `oxy` process
running on ENTRY itself — `127.0.0.1:9100` is correct there regardless,
and `entry_host: "91.107.126.96"` in `config.yaml` combined with a
loopback-bound agent would actually fail to connect. If you bind ENTRY's
agent to loopback (as the unit file above does), set `entry_host:
"127.0.0.1"` in `config.yaml` to match — the two need to agree with each
other.

```
ssh root@<server-ip> 'systemctl daemon-reload && systemctl enable --now metrics-agent && systemctl status metrics-agent --no-pager'
```

## Verifying

```
curl -H "Authorization: Bearer YOUR_SHARED_SECRET_HERE" http://<the address you bound to>:9100/metrics
```

Should return `{"cpu_percent":...,"ram_percent":...,"disk_percent":...}`.
A `401` means the token doesn't match; check both the systemd unit's
`-token` and `metrics_token` in `config.yaml` are identical.
