# UpWatch

Concurrent uptime checker for HTTP(S) endpoints and TCP services,
written in Go. One command tells you which services are up, how slow
they are, and whether a TLS certificate is about to expire — built
for L1 support work, where "is it down for everyone or just me?" is a
daily question.

## Install

```bash
go install github.com/razvanwir/UpWatch@latest
```

Or build from source:

```bash
git clone https://github.com/razvanwir/UpWatch
cd UpWatch
go build -o upwatch .
```

## Usage

```bash
# Check a website and a database port
upwatch https://example.com db.internal:5432

# Targets from a file (one per line, # for comments, inline " # note" ok)
upwatch --file targets.txt

# JSON output for scripts and tickets
upwatch --format json https://example.com

# Watch mode: re-check every 30 seconds, 10 rounds
upwatch --watch 30s --count 10 https://example.com

# Slowest first, tighter timeout
upwatch --slowest --timeout 2s https://a.example https://b.example
```

Example output:

```
[UP  ] https://example.com      84.2ms  200 OK  (TLS expires 2026-03-14, 71d left)
[UP  ] db.internal:5432          3.1ms  connected
[DOWN] https://old.example     5000.0ms  context deadline exceeded

2/3 up
```

## How it decides "up"

- **HTTP(S):** response status 200–399 after following redirects.
  For HTTPS it also reports the certificate expiry date and warns
  when fewer than 14 days remain.
- **TCP (`host:port`):** a connection can be established. The port
  must be numeric (1–65535); service names like `host:http` are rejected.

Checks run concurrently (16 workers by default), results keep the
order you gave them unless `--slowest` is set.

## Exit codes

| Code | Meaning |
|------|---------|
| 0 | Everything is up |
| 1 | At least one target is down |
| 2 | Usage error (bad flags, no targets, unreadable file) |

That makes it cron- and script-friendly:

```bash
upwatch --file targets.txt || notify-send "A service is down"
```

## Flags

| Flag | Default | Description |
|------|---------|-------------|
| `--file` | — | Read targets from file, one per line |
| `--timeout` | `5s` | Per-target timeout |
| `--workers` | `16` | Max concurrent checks |
| `--format` | `text` | `text` or `json` |
| `--watch` | off | Repeat checks at this interval |
| `--count` | `0` | With `--watch`, stop after N rounds |
| `--slowest` | off | Sort results slowest first |
| `--version` | — | Print version |

## Development

```bash
go vet ./...
go test ./... -v
```

Tests use local `httptest` servers and TCP listeners only — no
external network needed.

## License

MIT
