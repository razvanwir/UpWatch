// UpWatch is a concurrent uptime checker for HTTP(S) endpoints and
// TCP services. It is built for L1 support work: one command tells you
// which services are up, how slow they are, and whether a TLS
// certificate is about to expire.
//
// Usage:
//
//	upwatch https://example.com db.lab.example:5432
//	upwatch --file targets.txt --format json
//	upwatch --watch 30s --count 10 https://example.com
//	upwatch --retries 2 https://example.com
//
// Exit codes: 0 = everything up, 1 = something down, 2 = usage error.
package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const version = "0.3.0"

// maxRetries caps --retries so a typo cannot turn one check round
// into an unbounded hammering of a target that is already down.
const maxRetries = 10

// retryDelay is the pause between a failed check and its retry:
// long enough to ride out a momentary blip, short enough not to
// stall a round.
const retryDelay = 250 * time.Millisecond

// Result is the outcome of checking one target.
type Result struct {
	Target    string  `json:"target"`
	Kind      string  `json:"kind"` // "http" or "tcp"
	Up        bool    `json:"up"`
	Status    string  `json:"status,omitempty"`
	LatencyMS float64 `json:"latency_ms"`
	TLSExpiry string  `json:"tls_expiry,omitempty"`
	TLSDays   *int    `json:"tls_days_left,omitempty"`
	Error     string  `json:"error,omitempty"`
}

// classify decides whether a target is an HTTP(S) URL or a TCP host:port.
// URL schemes are case-insensitive (HTTP:// is valid). TCP targets need a
// non-empty host and a numeric port in 1-65535: a bare ":8080" would
// otherwise silently dial localhost, and service names like "host:http"
// are not accepted.
func classify(target string) (kind string, err error) {
	lower := strings.ToLower(target)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		u, err := url.Parse(target)
		if err != nil {
			return "", fmt.Errorf("invalid URL %q: %v", target, err)
		}
		if u.Hostname() == "" {
			return "", fmt.Errorf("invalid URL %q: missing host", target)
		}
		return "http", nil
	}
	if strings.Contains(target, "://") {
		return "", fmt.Errorf("unsupported scheme in %q: use http:// or https://", target)
	}
	if host, port, err := net.SplitHostPort(target); err == nil {
		if host == "" {
			return "", fmt.Errorf("cannot parse target %q: missing host", target)
		}
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return "", fmt.Errorf("cannot parse target %q: port must be a number in 1-65535", target)
		}
		return "tcp", nil
	}
	return "", fmt.Errorf("cannot parse target %q: use https://host or host:port", target)
}

// checkHTTP performs a GET request (HEAD when head is set, for
// services that only answer HEAD or reject GET) and reports status,
// latency and, for HTTPS, how many days remain on the TLS
// certificate.
func checkHTTP(ctx context.Context, client *http.Client, target string, head bool) Result {
	res := Result{Target: target, Kind: "http"}
	method := http.MethodGet
	if head {
		method = http.MethodHead
	}
	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	req.Header.Set("User-Agent", "UpWatch/"+version)

	start := time.Now()
	resp, err := client.Do(req)
	res.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	if err != nil {
		res.Error = friendlyError(err)
		return res
	}
	defer resp.Body.Close()
	if !head {
		// Drain (bounded) so the connection can be reused. A HEAD
		// response has no body, so there is nothing to drain.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 256<<10))
	}

	res.Status = resp.Status
	res.Up = resp.StatusCode >= 200 && resp.StatusCode < 400
	if resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
		expiry := resp.TLS.PeerCertificates[0].NotAfter
		days := int(time.Until(expiry).Hours() / 24)
		res.TLSExpiry = expiry.Format("2006-01-02")
		res.TLSDays = &days
	}
	return res
}

// checkTCP opens a TCP connection and measures how long it takes.
func checkTCP(ctx context.Context, dialer *net.Dialer, target string) Result {
	res := Result{Target: target, Kind: "tcp"}
	start := time.Now()
	conn, err := dialer.DialContext(ctx, "tcp", target)
	res.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	if err != nil {
		res.Error = friendlyError(err)
		return res
	}
	_ = conn.Close()
	res.Up = true
	res.Status = "connected"
	return res
}

// friendlyError trims Go's verbose network errors to the useful part by
// unwrapping url.Error / net.OpError / os.SyscallError layers, e.g.
// `Get "http://…": dial tcp …: connect: connection refused` becomes
// "connection refused" (the target is already shown in its own column).
func friendlyError(err error) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		return friendlyError(urlErr.Err)
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr.Err != "" {
		return dnsErr.Err
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Err != nil {
		return friendlyError(opErr.Err)
	}
	var sysErr *os.SyscallError
	if errors.As(err, &sysErr) && sysErr.Err != nil {
		return friendlyError(sysErr.Err)
	}
	return err.Error()
}

// sharedTransport is built once and reused by every check round.
// A fresh transport per round (the old behaviour) threw away the
// keep-alive connection pool each time, so --watch paid a new
// TCP+TLS handshake for every target on every round.
var (
	sharedTransport     *http.Transport
	sharedTransportOnce sync.Once
)

func httpTransport() *http.Transport {
	sharedTransportOnce.Do(func() {
		// Clone the default transport so proxy environment
		// variables and dial defaults keep working; only tighten
		// the TLS floor and widen the per-host idle pool (the
		// default of 2 starves reuse when many targets share a
		// host and are checked concurrently).
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		transport.MaxIdleConnsPerHost = 32
		sharedTransport = transport
	})
	return sharedTransport
}

// checkAll checks every target concurrently with a bounded worker pool
// and returns results in the original target order.
func checkAll(targets []string, timeout time.Duration, workers int) []Result {
	return checkAllWithRetries(targets, timeout, workers, 0, retryDelay, false)
}

// checkAllWithRetries is checkAll plus retries: a target that comes
// back DOWN is re-checked up to retries more times, pausing delay
// between attempts, and only the final attempt decides the verdict.
// Each attempt gets its own fresh timeout. Unparseable targets are
// not retried — they will not become parseable. A negative retries
// behaves as 0; the flag layer enforces the 0..maxRetries range.
// head switches HTTP(S) checks to HEAD; TCP targets are unaffected.
func checkAllWithRetries(targets []string, timeout time.Duration, workers, retries int, delay time.Duration, head bool) []Result {
	if retries < 0 {
		retries = 0
	}
	if workers < 1 {
		workers = 1
	}
	if workers > len(targets) {
		workers = len(targets)
	}
	client := &http.Client{
		Timeout:   timeout,
		Transport: httpTransport(),
	}
	dialer := &net.Dialer{Timeout: timeout}

	results := make([]Result, len(targets))
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for i, target := range targets {
		// Acquire before spawning so a huge target list cannot create
		// an unbounded number of goroutines waiting on the semaphore.
		sem <- struct{}{}
		wg.Add(1)
		go func(i int, target string) {
			defer wg.Done()
			defer func() { <-sem }()
			kind, err := classify(target)
			if err != nil {
				results[i] = Result{Target: target, Error: err.Error()}
				return
			}
			for attempt := 0; ; attempt++ {
				ctx, cancel := context.WithTimeout(context.Background(), timeout)
				if kind == "http" {
					results[i] = checkHTTP(ctx, client, target, head)
				} else {
					results[i] = checkTCP(ctx, dialer, target)
				}
				cancel()
				if results[i].Up || attempt >= retries {
					return
				}
				if delay > 0 {
					time.Sleep(delay)
				}
			}
		}(i, target)
	}
	wg.Wait()
	return results
}

// readTargetsFile loads targets from a file, one per line.
// Blank lines and lines starting with # are ignored, as are trailing
// " # comment" annotations. A UTF-8 BOM (common from Windows editors)
// on the first line is stripped. Duplicate lines are kept as given.
func readTargetsFile(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var targets []string
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		line = strings.TrimSpace(strings.TrimPrefix(line, "\ufeff"))
		// Strip an inline comment; a "#" without preceding whitespace
		// is part of the target (e.g. a URL fragment).
		for _, sep := range []string{" #", "\t#"} {
			if idx := strings.Index(line, sep); idx >= 0 {
				line = strings.TrimSpace(line[:idx])
			}
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		targets = append(targets, line)
	}
	return targets, scanner.Err()
}

// --- Terminal UI ---------------------------------------------------
//
// Decoration is strictly for interactive runs. The banner and colour
// appear only when stdout is a terminal; piped output, --format json,
// NO_COLOR and --no-banner all keep stdout plain and script-friendly.

// bannerLines is the hand-drawn startup banner: figlet-style lettering
// with a pulse trace in the tagline. Pure ASCII, no emoji.
var bannerLines = []string{
	"  _   _       __        __     _       _",
	" | | | |_ __  \\ \\      / /__ _| |_ ___| |__",
	" | | | | '_ \\  \\ \\ /\\ / / _` | __/ __| '_ \\",
	" | |_| | |_) |  \\ V  V / (_| | || (__| | | |",
	"  \\___/| .__/    \\_/\\_/ \\__,_|\\__\\___|_| |_|",
	"       |_|   __/\\__  uptime checker v" + version,
}

// uiStyle controls the optional terminal decoration.
type uiStyle struct {
	color   bool // ANSI colour (TTY only, NO_COLOR unset)
	unicode bool // ✓/✗ and box-drawing; otherwise ASCII fallback
}

// paint wraps text in an ANSI SGR code when colour is enabled.
func (s uiStyle) paint(code, text string) string {
	if !s.color {
		return text
	}
	return "\x1b[" + code + "m" + text + "\x1b[0m"
}

// isTerminal reports whether w is a character device, i.e. an
// interactive terminal rather than a pipe or a regular file. In
// production w is os.Stdout.
func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// noColorSet reports whether NO_COLOR is present in the environment
// (any value, including empty, counts as set: https://no-color.org).
func noColorSet() bool {
	_, ok := os.LookupEnv("NO_COLOR")
	return ok
}

// shouldShowBanner decides whether the startup banner is printed:
// interactive text runs only, and never with --no-banner or NO_COLOR.
func shouldShowBanner(isTTY bool, format string, noBanner, noColor bool) bool {
	return isTTY && format != "json" && !noBanner && !noColor
}

// shouldUseColor decides whether ANSI colour is emitted.
func shouldUseColor(isTTY bool, format string, noColor bool, term string) bool {
	return isTTY && format != "json" && !noColor && term != "dumb"
}

// shouldUseUnicode decides whether ✓/✗ and box-drawing characters are
// used; otherwise the table falls back to plain ASCII (+/x and ---).
func shouldUseUnicode(isTTY bool, term string) bool {
	return isTTY && term != "dumb"
}

// printBanner writes the startup banner followed by a blank line.
func printBanner(w io.Writer, style uiStyle) {
	fmt.Fprintln(w, style.paint("1", strings.Join(bannerLines, "\n")))
	fmt.Fprintln(w)
}

// printText renders results as an aligned, human-readable table:
//
//	STATUS  TARGET                LATENCY  DETAIL
//	──────  ───────────────────  ────────  ──────
//	✓ UP    https://example.com    84.2ms  200 OK
//	✗ DOWN  https://old.example 5000.0ms  context deadline exceeded
//
//	1/2 up
//
// With style.unicode off the symbols and separators fall back to
// ASCII (+ UP / x DOWN, ---). The summary line keeps its historical
// "N/M up" shape either way.
func printText(w io.Writer, results []Result, style uiStyle) {
	printTextMode(w, results, style, false)
}

// printTextQuiet is printText for --quiet: only DOWN rows plus the
// "N/M up" summary. Everything up is a single summary line, which
// is what a cron job or a watch round actually needs to show.
func printTextQuiet(w io.Writer, results []Result, style uiStyle) {
	printTextMode(w, results, style, true)
}

func printTextMode(w io.Writer, results []Result, style uiStyle, quiet bool) {
	// Column widths: status fits "✓ UP"/"✗ DOWN" and its header,
	// target and latency grow to the widest value present.
	statusWidth := len("STATUS")
	targetWidth := len("TARGET")
	latencyWidth := len("LATENCY")
	latencies := make([]string, len(results))
	for i, r := range results {
		if n := utf8.RuneCountInString(r.Target); n > targetWidth {
			targetWidth = n
		}
		latencies[i] = fmt.Sprintf("%.1fms", r.LatencyMS)
		if n := len(latencies[i]); n > latencyWidth {
			latencyWidth = n
		}
	}
	sep := "-"
	if style.unicode {
		sep = "─"
	}
	row := func(status, target, latency, detail string) string {
		line := status + strings.Repeat(" ", statusWidth-utf8.RuneCountInString(status)) +
			"  " + target + strings.Repeat(" ", targetWidth-utf8.RuneCountInString(target)) +
			"  " + strings.Repeat(" ", latencyWidth-utf8.RuneCountInString(latency)) + latency +
			"  " + detail
		return strings.TrimRight(line, " ")
	}
	up := 0
	for _, r := range results {
		if r.Up {
			up++
		}
	}
	// In quiet mode with nothing down there is no table at all,
	// just the summary line below.
	if !quiet || up < len(results) {
		// Headers and separators are dimmed as a block; painting
		// after alignment keeps escape codes out of the width maths.
		fmt.Fprintln(w, style.paint("2", row("STATUS", "TARGET", "LATENCY", "DETAIL")))
		fmt.Fprintln(w, style.paint("2", row(
			strings.Repeat(sep, statusWidth),
			strings.Repeat(sep, targetWidth),
			strings.Repeat(sep, latencyWidth),
			strings.Repeat(sep, len("DETAIL")),
		)))
	}

	for i, r := range results {
		if quiet && r.Up {
			continue
		}
		mark, word, code := "✗", "DOWN", "31" // red
		if !style.unicode {
			mark = "x"
		}
		if r.Up {
			mark, word, code = "✓", "UP", "32" // green
			if !style.unicode {
				mark = "+"
			}
		}
		detail := r.Status
		if r.Error != "" {
			detail = r.Error
		}
		if r.TLSDays != nil {
			detail += fmt.Sprintf("  (TLS expires %s, %dd left)", r.TLSExpiry, *r.TLSDays)
			if *r.TLSDays < 14 {
				detail += style.paint("33", "  <-- renew soon") // yellow
			}
		}
		// Paint the status cell, then pad by its visible width.
		status := mark + " " + word
		line := style.paint(code, status) +
			strings.Repeat(" ", statusWidth-utf8.RuneCountInString(status)) +
			"  " + r.Target + strings.Repeat(" ", targetWidth-utf8.RuneCountInString(r.Target)) +
			"  " + strings.Repeat(" ", latencyWidth-len(latencies[i])) + latencies[i] +
			"  " + detail
		fmt.Fprintln(w, strings.TrimRight(line, " "))
	}
	if quiet && up == len(results) {
		fmt.Fprintf(w, "%d/%d up\n", up, len(results))
	} else {
		fmt.Fprintf(w, "\n%d/%d up\n", up, len(results))
	}
}

// printJSON renders results as indented JSON.
func printJSON(w io.Writer, results []Result) error {
	up := 0
	for _, r := range results {
		if r.Up {
			up++
		}
	}
	payload := map[string]any{
		"checked_at": time.Now().UTC().Format(time.RFC3339),
		"up":         up,
		"total":      len(results),
		"results":    results,
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(payload)
}

// sortByLatency returns a copy sorted slowest-first (for --slowest).
func sortByLatency(results []Result) []Result {
	sorted := make([]Result, len(results))
	copy(sorted, results)
	sort.SliceStable(sorted, func(i, j int) bool {
		return sorted[i].LatencyMS > sorted[j].LatencyMS
	})
	return sorted
}

// reorderArgs moves flags before positional targets. Go's flag
// package stops parsing at the first non-flag argument, so without
// this `upwatch https://example.com --format json` treated
// "--format" and "json" as targets and reported them DOWN instead
// of applying the flag. Known value-flags consume the next argument
// even if it starts with "-"; "--" ends flag handling; unknown
// flags are passed through so the flag package reports them.
func reorderArgs(args []string) []string {
	valueFlags := map[string]bool{
		"file": true, "timeout": true, "workers": true,
		"retries": true, "format": true, "watch": true,
		"count": true,
	}
	var flags, targets []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			targets = append(targets, args[i+1:]...)
			break
		}
		if len(arg) > 1 && arg[0] == '-' && arg != "-" {
			flags = append(flags, arg)
			name := strings.TrimLeft(arg, "-")
			if eq := strings.IndexByte(name, '='); eq >= 0 {
				name = name[:eq]
			} else if valueFlags[name] && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
			continue
		}
		targets = append(targets, arg)
	}
	if len(targets) == 0 {
		return flags
	}
	return append(append(flags, "--"), targets...)
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("upwatch", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("file", "", "read targets from file (one per line)")
	timeout := fs.Duration("timeout", 5*time.Second, "per-target timeout")
	workers := fs.Int("workers", 16, "max concurrent checks")
	retries := fs.Int("retries", 0, "re-check a DOWN target this many times before the verdict (0-10)")
	head := fs.Bool("head", false, "use HEAD instead of GET for HTTP(S) checks (TCP targets unaffected)")
	format := fs.String("format", "text", "output format: text or json")
	watch := fs.Duration("watch", 0, "repeat checks at this interval (e.g. 30s)")
	count := fs.Int("count", 0, "with --watch: stop after N rounds (0 = forever)")
	slowest := fs.Bool("slowest", false, "sort results slowest first")
	noBanner := fs.Bool("no-banner", false, "suppress the startup banner")
	quiet := fs.Bool("quiet", false, "print only DOWN targets and the summary (text format; JSON is unaffected)")
	showVersion := fs.Bool("version", false, "print version and exit")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: upwatch [flags] <target...>")
		fmt.Fprintln(stderr, "Targets: https://host/path  or  host:port")
		fs.PrintDefaults()
	}
	if err := fs.Parse(reorderArgs(args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *showVersion {
		fmt.Fprintf(stdout, "upwatch %s\n", version)
		return 0
	}
	if *format != "text" && *format != "json" {
		fmt.Fprintf(stderr, "invalid --format %q (use text or json)\n", *format)
		return 2
	}
	if *timeout <= 0 {
		fmt.Fprintf(stderr, "invalid --timeout %s (must be > 0)\n", *timeout)
		return 2
	}
	if *workers < 1 {
		fmt.Fprintf(stderr, "invalid --workers %d (must be >= 1)\n", *workers)
		return 2
	}
	if *retries < 0 || *retries > maxRetries {
		fmt.Fprintf(stderr, "invalid --retries %d (must be between 0 and %d)\n", *retries, maxRetries)
		return 2
	}
	if *watch < 0 {
		fmt.Fprintf(stderr, "invalid --watch %s (must be >= 0)\n", *watch)
		return 2
	}
	if *count < 0 {
		fmt.Fprintf(stderr, "invalid --count %d (must be >= 0)\n", *count)
		return 2
	}
	if *count > 0 && *watch == 0 {
		fmt.Fprintln(stderr, "invalid --count without --watch (count only limits watch rounds)")
		return 2
	}

	targets := fs.Args()
	if *file != "" {
		fromFile, err := readTargetsFile(*file)
		if err != nil {
			fmt.Fprintf(stderr, "cannot read targets file: %v\n", err)
			return 2
		}
		targets = append(targets, fromFile...)
	}
	if len(targets) == 0 {
		fs.Usage()
		return 2
	}

	// Decoration is decided once, from the real stdout: banner and
	// colour only on an interactive terminal, never for JSON, pipes,
	// NO_COLOR or --no-banner. On Windows, enable ANSI processing
	// first; if the console is too old for it, fall back to plain
	// ASCII instead of emitting escape codes it cannot render.
	isTTY := isTerminal(stdout)
	noColor := noColorSet()
	term := os.Getenv("TERM")
	style := uiStyle{
		color:   shouldUseColor(isTTY, *format, noColor, term),
		unicode: shouldUseUnicode(isTTY, term),
	}
	if isTTY && *format != "json" && term != "dumb" && !enableANSI(stdout) {
		style.color = false
		style.unicode = false
	}
	if !*quiet && shouldShowBanner(isTTY, *format, *noBanner, noColor) {
		printBanner(stdout, style)
	}

	rounds := 1
	if *watch > 0 {
		rounds = *count // 0 means run until interrupted
	}
	exitCode := 0
	for round := 0; rounds == 0 || round < rounds; round++ {
		if round > 0 {
			time.Sleep(*watch)
		}
		// Round headers/separators are text-mode only: in JSON mode
		// stdout must stay a clean stream of JSON objects.
		if *format != "json" && !*quiet {
			if round > 0 {
				fmt.Fprintln(stdout)
			}
			if *watch > 0 {
				if style.unicode {
					fmt.Fprintln(stdout, style.paint("2",
						"── "+time.Now().Format("15:04:05")+" "+strings.Repeat("─", 24)))
				} else {
					fmt.Fprintf(stdout, "--- %s ---\n", time.Now().Format("15:04:05"))
				}
			}
		}
		results := checkAllWithRetries(targets, *timeout, *workers, *retries, retryDelay, *head)
		if *slowest {
			results = sortByLatency(results)
		}
		if *format == "json" {
			_ = printJSON(stdout, results)
		} else if *quiet {
			printTextQuiet(stdout, results, style)
		} else {
			printText(stdout, results, style)
		}
		exitCode = 0
		for _, r := range results {
			if !r.Up {
				exitCode = 1
			}
		}
	}
	return exitCode
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}
