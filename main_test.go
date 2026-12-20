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
