<p align="center"><img src="docs/banner.svg" alt="UpWatch" width="100%"></p>

# UpWatch

> Concurrent uptime checker for HTTP(S) endpoints and TCP services, written in Go.

![stack](https://img.shields.io/badge/go-0a0f0d?style=flat-square&logo=go&logoColor=ff5c5c) ![license](https://img.shields.io/badge/license-MIT-0a0f0d?style=flat-square)

One command tells you which services are up, how slow
they are, and whether a TLS certificate is about to expire — built
for L1 support work, where "is it down for everyone or just me?" is a
daily question.

## Install

Needs Go 1.22 or newer to build.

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
upwatch https://example.com db.lab.example:5432

# Targets from a file (one per line, # for comments, inline " # note" ok)
upwatch --file targets.txt

# JSON output for scripts and tickets
upwatch --format json https://example.com

# Watch mode: re-check every 30 seconds, 10 rounds
upwatch --watch 30s --count 10 https://example.com

# Slowest first, tighter timeout
upwatch --slowest --timeout 2s https://a.example https://b.example

# Ride out momentary blips: re-check a DOWN target up to 2 more times
upwatch --retries 2 https://example.com

# Quiet: only DOWN targets and the summary (cron/watch friendly)
upwatch --quiet --file targets.txt

# Flags may also come after the targets
upwatch https://example.com --format json
```

Example output (interactive terminal):

```
  _   _       __        __     _       _
 | | | |_ __  \ \      / /__ _| |_ ___| |__
 | | | | '_ \  \ \ /\ / / _` | __/ __| '_ \
 | |_| | |_) |  \ V  V / (_| | || (__| | | |
  \___/| .__/    \_/\_/ \__,_|\__\___|_| |_|
       |_|   __/\__  uptime checker v0.3.0

STATUS  TARGET                LATENCY  DETAIL
──────  ───────────────────  ────────  ──────
✓ UP    https://example.com    84.2ms  200 OK  (TLS expires 2027-03-14, 71d left)
✓ UP    db.lab.example:5432        3.1ms  connected
✗ DOWN  https://old.example  5000.0ms  context deadline exceeded

2/3 up
```

The banner and colour appear only on an interactive terminal. They
are suppressed when output is piped, with `--format json`, with
`--no-banner`, or when the `NO_COLOR` environment variable is set
(which also disables colour, per [no-color.org](https://no-color.org)).
Terminals without Unicode support (`TERM=dumb`, older Windows
consoles) get an ASCII fallback table (`+ UP` / `x DOWN`, `---`
separators) instead of `✓`/`✗` and box-drawing characters.

## How it decides "up"

- **HTTP(S):** response status 200–399 after following redirects.
  For HTTPS it also reports the certificate expiry date and warns
  when fewer than 14 days remain.
- **TCP (`host:port`):** a connection can be established. The port
  must be numeric (1–65535); service names like `host:http` are rejected.

Checks run concurrently (16 workers by default), results keep the
order you gave them unless `--slowest` is set. HTTP connections are
kept alive and reused across watch rounds, so `--watch` does not pay
a fresh TCP+TLS handshake for every target on every round.

With `--quiet`, text output shows only the DOWN targets plus the
`N/M up` summary (everything up is a single line), and the banner and
watch round headers are suppressed. JSON output is unaffected, and
the exit code still says whether anything is down.

With `--retries N` (default `0`, max `10`) a target that comes back
DOWN is re-checked up to N more times, with a short pause between
attempts, and only the final attempt decides the verdict — handy for
riding out a momentary blip instead of paging on it. Each attempt
gets its own fresh `--timeout`.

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
| `--retries` | `0` | Re-check a DOWN target this many times before the verdict (0–10) |
| `--head` | off | Use `HEAD` instead of `GET` for HTTP(S) checks, for services that only answer `HEAD` or reject `GET` (TCP targets unaffected) |
| `--format` | `text` | `text` or `json` |
| `--watch` | off | Repeat checks at this interval |
| `--count` | `0` | With `--watch`, stop after N rounds |
| `--slowest` | off | Sort results slowest first |
| `--no-banner` | off | Suppress the startup banner |
| `--quiet` | off | Print only DOWN targets and the summary (text format) |
| `--version` | — | Print version |

## Development

```bash
go vet ./...
go test ./... -v
```

Tests use local `httptest` servers and TCP listeners only — no
external network needed.

## Limits

- HTTP checks send a real `GET` by default and follow redirects;
  `--head` switches them to `HEAD`. A service that needs auth can
  still report DOWN/401 while it is running, and some servers
  reject `HEAD` (405) while answering `GET` fine. 200–399 counts
  as up, everything else down.
- `--watch` sleeps the interval between rounds, so the period is
  interval + check time, not a fixed schedule.
- Targets are checked as given: duplicate lines are checked twice,
  and a target file is read once at startup.
- Verified on Linux; Windows console handling (ANSI/Unicode
  fallback) is unit-tested but not yet run on a live Windows host.

## License

MIT — see [LICENSE](LICENSE)
