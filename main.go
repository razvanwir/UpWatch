// UpWatch is a concurrent uptime checker for HTTP(S) endpoints and
// TCP services. It is built for L1 support work: one command tells you
// which services are up, how slow they are, and whether a TLS
// certificate is about to expire.
//
// Usage:
//
//	upwatch https://example.com db.internal:5432
//	upwatch --file targets.txt --format json
//	upwatch --watch 30s --count 10 https://example.com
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

const version = "0.1.1"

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

// checkHTTP performs a GET request and reports status, latency and,
// for HTTPS, how many days remain on the TLS certificate.
func checkHTTP(ctx context.Context, client *http.Client, target string) Result {
	res := Result{Target: target, Kind: "http"}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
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
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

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

// checkAll checks every target concurrently with a bounded worker pool
// and returns results in the original target order.
func checkAll(targets []string, timeout time.Duration, workers int) []Result {
	if workers < 1 {
		workers = 1
	}
	if workers > len(targets) {
		workers = len(targets)
	}
	// Clone the default transport so proxy environment variables and
	// dial defaults keep working; only tighten the TLS floor.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	client := &http.Client{
		Timeout:   timeout,
		Transport: transport,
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
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			kind, err := classify(target)
			switch {
			case err != nil:
				results[i] = Result{Target: target, Error: err.Error()}
			case kind == "http":
				results[i] = checkHTTP(ctx, client, target)
			default:
				results[i] = checkTCP(ctx, dialer, target)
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

// printText renders results as an aligned, human-readable table.
func printText(w io.Writer, results []Result) {
	width := 0
	for _, r := range results {
		if n := utf8.RuneCountInString(r.Target); n > width {
			width = n
		}
	}
	up := 0
	for _, r := range results {
		mark := "DOWN"
		if r.Up {
			mark = "UP  "
			up++
		}
		detail := r.Status
		if r.Error != "" {
			detail = r.Error
		}
		pad := strings.Repeat(" ", width-utf8.RuneCountInString(r.Target))
		line := fmt.Sprintf("[%s] %s%s %8.1fms  %s", mark, r.Target, pad, r.LatencyMS, detail)
		if r.TLSDays != nil {
			line += fmt.Sprintf("  (TLS expires %s, %dd left)", r.TLSExpiry, *r.TLSDays)
			if *r.TLSDays < 14 {
				line += "  <-- renew soon"
			}
		}
		fmt.Fprintln(w, line)
	}
	fmt.Fprintf(w, "\n%d/%d up\n", up, len(results))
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

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("upwatch", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("file", "", "read targets from file (one per line)")
	timeout := fs.Duration("timeout", 5*time.Second, "per-target timeout")
	workers := fs.Int("workers", 16, "max concurrent checks")
	format := fs.String("format", "text", "output format: text or json")
	watch := fs.Duration("watch", 0, "repeat checks at this interval (e.g. 30s)")
	count := fs.Int("count", 0, "with --watch: stop after N rounds (0 = forever)")
	slowest := fs.Bool("slowest", false, "sort results slowest first")
	showVersion := fs.Bool("version", false, "print version and exit")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: upwatch [flags] <target...>")
		fmt.Fprintln(stderr, "Targets: https://host/path  or  host:port")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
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
		if *format != "json" {
			if round > 0 {
				fmt.Fprintln(stdout)
			}
			if *watch > 0 {
				fmt.Fprintf(stdout, "--- %s ---\n", time.Now().Format("15:04:05"))
			}
		}
		results := checkAll(targets, *timeout, *workers)
		if *slowest {
			results = sortByLatency(results)
		}
		if *format == "json" {
			_ = printJSON(stdout, results)
		} else {
			printText(stdout, results)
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
