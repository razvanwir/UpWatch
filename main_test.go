package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestClassify(t *testing.T) {
	cases := []struct {
		target  string
		kind    string
		wantErr bool
	}{
		{"https://example.com", "http", false},
		{"http://localhost:8080/health", "http", false},
		{"db.internal:5432", "tcp", false},
		{"127.0.0.1:22", "tcp", false},
		{"just-a-hostname", "", true},
		{"ftp://example.com", "", true},
		// Regression cases:
		{"HTTP://127.0.0.1:8080/", "http", false}, // scheme is case-insensitive
		{"Http://127.0.0.1/", "http", false},
		{"http://", "", true},       // missing host
		{"http:///path", "", true},  // missing host
		{"http://:8080/", "", true}, // missing host, would dial localhost
		{":8080", "", true},         // missing host, would dial localhost
		{"127.0.0.1:", "", true},    // missing port
		{"127.0.0.1:0", "", true},   // port out of range
		{"127.0.0.1:65536", "", true},
		{"127.0.0.1:99999", "", true},
		{"127.0.0.1:abc", "", true}, // service names not accepted
		{"[::1]:8080", "tcp", false},
		{"", "", true},
	}
	for _, c := range cases {
		kind, err := classify(c.target)
		if c.wantErr && err == nil {
			t.Errorf("classify(%q): expected error, got kind %q", c.target, kind)
		}
		if !c.wantErr && (err != nil || kind != c.kind) {
			t.Errorf("classify(%q) = %q, %v; want %q", c.target, kind, err, c.kind)
		}
	}
}

func TestCheckHTTPUp(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprintln(w, "ok")
	}))
	defer srv.Close()

	results := checkAll([]string{srv.URL}, 2*time.Second, 4)
	if len(results) != 1 || !results[0].Up {
		t.Fatalf("expected target up, got %+v", results)
	}
	if !strings.Contains(results[0].Status, "200") {
		t.Errorf("status = %q, want 200", results[0].Status)
	}
}

func TestCheckHTTPServerErrorIsDown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	results := checkAll([]string{srv.URL}, 2*time.Second, 4)
	if results[0].Up {
		t.Errorf("500 response should be down, got %+v", results[0])
	}
}

func TestCheckTCPUpAndDown(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()

	results := checkAll([]string{ln.Addr().String(), "127.0.0.1:1"}, 2*time.Second, 4)
	if !results[0].Up {
		t.Errorf("listening port should be up: %+v", results[0])
	}
	if results[1].Up || results[1].Error == "" {
		t.Errorf("closed port should be down with error: %+v", results[1])
	}
}

func TestCheckAllKeepsOrder(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	targets := []string{"127.0.0.1:1", srv.URL, "bad-target"}
	results := checkAll(targets, 2*time.Second, 8)
	for i, target := range targets {
		if results[i].Target != target {
			t.Errorf("results[%d].Target = %q, want %q", i, results[i].Target, target)
		}
	}
	if results[2].Error == "" {
		t.Errorf("unparseable target should carry an error: %+v", results[2])
	}
}

func TestReadTargetsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "targets.txt")
	content := "# comment\nhttps://example.com\n\n  db.internal:5432  \n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	targets, err := readTargetsFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"https://example.com", "db.internal:5432"}
	if len(targets) != len(want) || targets[0] != want[0] || targets[1] != want[1] {
		t.Errorf("targets = %v, want %v", targets, want)
	}
}

func TestRunExitCodes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	var out, errBuf bytes.Buffer
	if code := run([]string{srv.URL}, &out, &errBuf); code != 0 {
		t.Errorf("all up: exit %d, want 0 (stderr: %s)", code, errBuf.String())
	}
	out.Reset()
	if code := run([]string{"127.0.0.1:1"}, &out, &errBuf); code != 1 {
		t.Errorf("one down: exit %d, want 1", code)
	}
	if code := run(nil, &out, &errBuf); code != 2 {
		t.Errorf("no targets: exit %d, want 2", code)
	}
	if code := run([]string{"--format", "yaml", srv.URL}, &out, &errBuf); code != 2 {
		t.Errorf("bad format: exit %d, want 2", code)
	}
}

func TestRunJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	var out, errBuf bytes.Buffer
	if code := run([]string{"--format", "json", srv.URL}, &out, &errBuf); code != 0 {
		t.Fatalf("exit %d, stderr %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), `"up": 1`) {
		t.Errorf("JSON output missing up count:\n%s", out.String())
	}
}

func TestSortByLatency(t *testing.T) {
	results := []Result{
		{Target: "fast", LatencyMS: 5},
		{Target: "slow", LatencyMS: 900},
		{Target: "mid", LatencyMS: 50},
	}
	sorted := sortByLatency(results)
	if sorted[0].Target != "slow" || sorted[2].Target != "fast" {
		t.Errorf("sorted order wrong: %+v", sorted)
	}
	if results[0].Target != "fast" {
		t.Errorf("sortByLatency mutated its input")
	}
}

func TestRunFlagValidation(t *testing.T) {
	// Each of these used to be silently accepted with wrong behavior
	// (e.g. --count -1 --watch exited 0 without checking anything,
	// --timeout 0 reported every target DOWN).
	cases := [][]string{
		{"--timeout", "0", "127.0.0.1:1"},
		{"--timeout", "-1s", "127.0.0.1:1"},
		{"--workers", "0", "127.0.0.1:1"},
		{"--workers", "-5", "127.0.0.1:1"},
		{"--watch", "-1s", "127.0.0.1:1"},
		{"--count", "-1", "--watch", "10ms", "127.0.0.1:1"},
		{"--count", "-1", "127.0.0.1:1"},
		{"--count", "3", "127.0.0.1:1"}, // count without watch
		{"--slowest=-1", "127.0.0.1:1"},
		{"--retries", "-1", "127.0.0.1:1"},
		{"--retries", "11", "127.0.0.1:1"}, // above maxRetries (10)
		{"--retries", "abc", "127.0.0.1:1"},
	}
	for _, args := range cases {
		var out, errBuf bytes.Buffer
		if code := run(args, &out, &errBuf); code != 2 {
			t.Errorf("run(%v) = %d, want usage error 2 (stdout: %q)", args, code, out.String())
		}
	}
}

func TestRunHelpExitsZero(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := run([]string{"--help"}, &out, &errBuf); code != 0 {
		t.Errorf("--help exit = %d, want 0", code)
	}
}

func TestRunUppercaseScheme(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	var out, errBuf bytes.Buffer
	target := strings.Replace(srv.URL, "http://", "HTTP://", 1)
	if code := run([]string{target}, &out, &errBuf); code != 0 {
		t.Errorf("uppercase scheme: exit %d, want 0 (stdout: %s)", code, out.String())
	}
}

func TestRunJSONWatchIsCleanJSONStream(t *testing.T) {
	var out, errBuf bytes.Buffer
	code := run([]string{"--format", "json", "--watch", "1ms", "--count", "2", "127.0.0.1:1"}, &out, &errBuf)
	if code != 1 {
		t.Fatalf("exit %d, want 1 (target down); stderr %s", code, errBuf.String())
	}
	dec := json.NewDecoder(&out)
	for round := 0; round < 2; round++ {
		var payload map[string]any
		if err := dec.Decode(&payload); err != nil {
			t.Fatalf("round %d: stdout is not clean JSON: %v", round, err)
		}
		if payload["total"] != float64(1) {
			t.Errorf("round %d: total = %v, want 1", round, payload["total"])
		}
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		t.Errorf("expected EOF after 2 JSON objects, got %v", err)
	}
}

func TestReadTargetsFileBOMAndInlineComments(t *testing.T) {
	path := filepath.Join(t.TempDir(), "targets.txt")
	content := "\ufeff127.0.0.1:18099\r\n127.0.0.1:1 # the db\r\nhttp://127.0.0.1/#frag\n# full comment\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	targets, err := readTargetsFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"127.0.0.1:18099", "127.0.0.1:1", "http://127.0.0.1/#frag"}
	if len(targets) != len(want) {
		t.Fatalf("targets = %q, want %q", targets, want)
	}
	for i := range want {
		if targets[i] != want[i] {
			t.Errorf("targets[%d] = %q, want %q", i, targets[i], want[i])
		}
	}
}

func TestCheckAllHugeWorkersAndFriendlyError(t *testing.T) {
	results := checkAll([]string{"127.0.0.1:1"}, 2*time.Second, 100_000_000)
	if len(results) != 1 || results[0].Up {
		t.Fatalf("expected one down result, got %+v", results)
	}
	if !strings.Contains(results[0].Error, "connection refused") ||
		strings.Contains(results[0].Error, "dial tcp") {
		t.Errorf("error = %q, want trimmed %q", results[0].Error, "connection refused")
	}
}

// flakyServer fails the first failFirst requests with 500, then
// answers 200. hits counts every request it received.
func flakyServer(t *testing.T, failFirst int32) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) <= failFirst {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func TestRetriesFlakyTargetRecovers(t *testing.T) {
	// Down on the first attempt, up on the retry: verdict is UP.
	srv, hits := flakyServer(t, 1)
	results := checkAllWithRetries([]string{srv.URL}, 2*time.Second, 4, 1, time.Millisecond, false)
	if len(results) != 1 || !results[0].Up {
		t.Fatalf("flaky target with --retries 1 should be up, got %+v", results)
	}
	if got := hits.Load(); got != 2 {
		t.Errorf("server hits = %d, want 2 (initial + 1 retry)", got)
	}

	// Same flakiness without retries stays DOWN after one attempt.
	srv2, hits2 := flakyServer(t, 1)
	results = checkAllWithRetries([]string{srv2.URL}, 2*time.Second, 4, 0, time.Millisecond, false)
	if results[0].Up {
		t.Errorf("flaky target without retries should be down, got %+v", results[0])
	}
	if got := hits2.Load(); got != 1 {
		t.Errorf("server hits = %d, want 1 (no retries)", got)
	}
}

func TestRetriesExhaustedStaysDown(t *testing.T) {
	srv, hits := flakyServer(t, 100) // never recovers
	results := checkAllWithRetries([]string{srv.URL}, 2*time.Second, 4, 2, time.Millisecond, false)
	if results[0].Up {
		t.Errorf("always-down target should stay down, got %+v", results[0])
	}
	if got := hits.Load(); got != 3 {
		t.Errorf("server hits = %d, want 3 (initial + 2 retries)", got)
	}
}

func TestRetriesNotSpentOnUpTarget(t *testing.T) {
	srv, hits := flakyServer(t, 0) // up from the start
	results := checkAllWithRetries([]string{srv.URL}, 2*time.Second, 4, 3, time.Millisecond, false)
	if !results[0].Up {
		t.Fatalf("healthy target should be up, got %+v", results[0])
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("server hits = %d, want 1 (no retry needed)", got)
	}
}

func TestRunRetriesFlagRecoversFlakyTarget(t *testing.T) {
	srv, hits := flakyServer(t, 1)
	var out, errBuf bytes.Buffer
	if code := run([]string{"--retries", "2", srv.URL}, &out, &errBuf); code != 0 {
		t.Errorf("flaky target with --retries 2: exit %d, want 0 (stdout: %s, stderr: %s)",
			code, out.String(), errBuf.String())
	}
	if got := hits.Load(); got != 2 {
		t.Errorf("server hits = %d, want 2 (initial + 1 retry)", got)
	}
}

func TestPrintTextQuietOnlyDownRows(t *testing.T) {
	results := []Result{
		{Target: "https://a.example", Kind: "http", Up: true, Status: "200 OK", LatencyMS: 10},
		{Target: "https://b.example", Kind: "http", Up: false, LatencyMS: 5000, Error: "connection refused"},
	}
	var buf bytes.Buffer
	printTextQuiet(&buf, results, uiStyle{})
	out := buf.String()
	if strings.Contains(out, "a.example") {
		t.Errorf("quiet output shows an UP target:\n%s", out)
	}
	if !strings.Contains(out, "b.example") || !strings.Contains(out, "1/2 up") {
		t.Errorf("quiet output missing DOWN row or summary:\n%s", out)
	}
}

func TestPrintTextQuietAllUpIsOneLine(t *testing.T) {
	results := []Result{
		{Target: "https://a.example", Kind: "http", Up: true, Status: "200 OK", LatencyMS: 10},
		{Target: "db.example:5432", Kind: "tcp", Up: true, Status: "connected", LatencyMS: 3},
	}
	var buf bytes.Buffer
	printTextQuiet(&buf, results, uiStyle{})
	if got := buf.String(); got != "2/2 up\n" {
		t.Errorf("quiet all-up output = %q, want %q", got, "2/2 up\n")
	}
}

func TestRunQuietFlag(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	var out, errBuf bytes.Buffer
	code := run([]string{"--quiet", srv.URL, "127.0.0.1:1"}, &out, &errBuf)
	if code != 1 {
		t.Errorf("exit = %d, want 1 (one target down)", code)
	}
	if strings.Contains(out.String(), srv.URL) {
		t.Errorf("quiet run shows the UP target:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "127.0.0.1:1") ||
		!strings.Contains(out.String(), "1/2 up") {
		t.Errorf("quiet run missing DOWN row or summary:\n%s", out.String())
	}
}

func TestHTTPTransportIsShared(t *testing.T) {
	// One transport for every round, so watch mode reuses the
	// keep-alive pool instead of re-handshaking every target.
	if httpTransport() != httpTransport() {
		t.Error("httpTransport() returned different transports")
	}
	if got := httpTransport().MaxIdleConnsPerHost; got != 32 {
		t.Errorf("MaxIdleConnsPerHost = %d, want 32", got)
	}
	if httpTransport().TLSClientConfig == nil ||
		httpTransport().TLSClientConfig.MinVersion == 0 {
		t.Error("shared transport lost its TLS floor")
	}
}

func TestReorderArgs(t *testing.T) {
	cases := []struct {
		in   []string
		want []string
	}{
		{[]string{"https://example.com", "--format", "json"},
			[]string{"--format", "json", "--", "https://example.com"}},
		{[]string{"--format=json", "https://example.com", "--quiet"},
			[]string{"--format=json", "--quiet", "--", "https://example.com"}},
		{[]string{"--", "--format"},
			[]string{"--", "--format"}},
		{[]string{"--timeout", "-1s", "https://example.com"},
			[]string{"--timeout", "-1s", "--", "https://example.com"}},
		{[]string{"--quiet"},
			[]string{"--quiet"}},
	}
	for _, c := range cases {
		got := reorderArgs(c.in)
		if len(got) != len(c.want) {
			t.Fatalf("reorderArgs(%v) = %v, want %v", c.in, got, c.want)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("reorderArgs(%v) = %v, want %v", c.in, got, c.want)
			}
		}
	}
}

func TestRunFlagsAfterTarget(t *testing.T) {
	var stdout, stderr strings.Builder
	// 127.0.0.1:1 refuses instantly; the point is --format applies
	// instead of becoming a DOWN target.
	code := run([]string{"127.0.0.1:1", "--format", "json"},
		&stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit = %d, want 1 (stderr: %s)", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), `"total": 1`) {
		t.Fatalf("expected one JSON result, got: %s", stdout.String())
	}
}

// methodServer records the HTTP methods it receives and answers by
// method: HEAD gets headStatus, GET gets getStatus. The delay makes
// the reported latency measurably non-zero.
func methodServer(t *testing.T, headStatus, getStatus int, delay time.Duration) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		methods = append(methods, r.Method)
		mu.Unlock()
		if delay > 0 {
			time.Sleep(delay)
		}
		if r.Method == http.MethodHead {
			w.WriteHeader(headStatus)
			return
		}
		w.WriteHeader(getStatus)
		fmt.Fprintln(w, "body")
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), methods...)
	}
}

func TestHeadFlagSendsHeadAndReportsUp(t *testing.T) {
	// The service this flag exists for: 401 on GET, fine on HEAD.
	srv, methods := methodServer(t, http.StatusOK, http.StatusUnauthorized, 20*time.Millisecond)

	// Default is still GET, and the 401 counts as DOWN.
	results := checkAll([]string{srv.URL}, 2*time.Second, 4)
	if results[0].Up || !strings.Contains(results[0].Status, "401") {
		t.Fatalf("GET against 401 service should be down, got %+v", results[0])
	}
	if got := methods(); len(got) != 1 || got[0] != http.MethodGet {
		t.Fatalf("default check sent %v, want [GET]", got)
	}

	// With head set the server sees HEAD, and status/latency are
	// reported exactly as for GET.
	results = checkAllWithRetries([]string{srv.URL}, 2*time.Second, 4, 0, time.Millisecond, true)
	if !results[0].Up || !strings.Contains(results[0].Status, "200") {
		t.Fatalf("HEAD check should be up with 200, got %+v", results[0])
	}
	if results[0].LatencyMS < 10 {
		t.Errorf("latency = %.1fms, want >= 10ms (server delays 20ms)", results[0].LatencyMS)
	}
	if got := methods(); len(got) != 2 || got[1] != http.MethodHead {
		t.Fatalf("head check sent %v, want second request HEAD", got)
	}
}

func TestHeadDownStatusStillDown(t *testing.T) {
	// Same verdict rules as GET: a 405 answer to HEAD is DOWN.
	srv, methods := methodServer(t, http.StatusMethodNotAllowed, http.StatusOK, 0)
	results := checkAllWithRetries([]string{srv.URL}, 2*time.Second, 4, 0, time.Millisecond, true)
	if results[0].Up || !strings.Contains(results[0].Status, "405") {
		t.Errorf("405 on HEAD should be down, got %+v", results[0])
	}
	if got := methods(); len(got) != 1 || got[0] != http.MethodHead {
		t.Errorf("server saw %v, want [HEAD]", got)
	}
}

func TestRunHeadFlag(t *testing.T) {
	srv, methods := methodServer(t, http.StatusOK, http.StatusUnauthorized, 0)

	// Flag before the target, after the target (reorderArgs), and
	// explicit =true all send HEAD and exit 0.
	for _, args := range [][]string{
		{"--head", srv.URL},
		{srv.URL, "--head"},
		{"--head=true", srv.URL},
	} {
		var out, errBuf bytes.Buffer
		if code := run(args, &out, &errBuf); code != 0 {
			t.Errorf("run(%v) = %d, want 0 (stdout: %s, stderr: %s)",
				args, code, out.String(), errBuf.String())
		}
	}
	for _, m := range methods() {
		if m != http.MethodHead {
			t.Errorf("server saw %s, want only HEAD requests", m)
		}
	}

	// --head=false is the plain GET default: 401, exit 1.
	var out, errBuf bytes.Buffer
	if code := run([]string{"--head=false", srv.URL}, &out, &errBuf); code != 1 {
		t.Errorf("--head=false exit = %d, want 1 (GET 401 is down)", code)
	}
	if got := methods(); got[len(got)-1] != http.MethodGet {
		t.Errorf("--head=false sent %s, want GET", got[len(got)-1])
	}

	// A non-boolean value is a clean usage error, like other flags.
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--head=banana", srv.URL}, &out, &errBuf); code != 2 {
		t.Errorf("--head=banana exit = %d, want usage error 2", code)
	}
}

func TestRunHeadFlagJSONAndTCPUnaffected(t *testing.T) {
	srv, _ := methodServer(t, http.StatusOK, http.StatusUnauthorized, 0)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()

	// JSON reporting is unchanged, and the TCP target in the same
	// run is checked as TCP, not affected by --head.
	var out, errBuf bytes.Buffer
	code := run([]string{"--head", "--format", "json", srv.URL, ln.Addr().String()}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("exit = %d, want 0 (stderr: %s, stdout: %s)", code, errBuf.String(), out.String())
	}
	var payload struct {
		Up      int `json:"up"`
		Total   int `json:"total"`
		Results []struct {
			Kind      string  `json:"kind"`
			Up        bool    `json:"up"`
			Status    string  `json:"status"`
			LatencyMS float64 `json:"latency_ms"`
		} `json:"results"`
	}
	if err := json.Unmarshal(out.Bytes(), &payload); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, out.String())
	}
	if payload.Up != 2 || payload.Total != 2 {
		t.Errorf("up/total = %d/%d, want 2/2", payload.Up, payload.Total)
	}
	if payload.Results[0].Kind != "http" || !payload.Results[0].Up ||
		!strings.Contains(payload.Results[0].Status, "200") {
		t.Errorf("HTTP result wrong: %+v", payload.Results[0])
	}
	if payload.Results[1].Kind != "tcp" || !payload.Results[1].Up ||
		payload.Results[1].Status != "connected" {
		t.Errorf("TCP result wrong: %+v", payload.Results[1])
	}
}

func TestRunHelpDocumentsHeadFlag(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := run([]string{"--help"}, &out, &errBuf); code != 0 {
		t.Fatalf("--help exit = %d, want 0", code)
	}
	if !strings.Contains(errBuf.String(), "-head") ||
		!strings.Contains(errBuf.String(), "HEAD instead of GET") {
		t.Errorf("--help does not document --head:\n%s", errBuf.String())
	}
}
