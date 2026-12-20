package main

import (
	"bytes"
	"fmt"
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
