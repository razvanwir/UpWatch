package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestShouldShowBanner(t *testing.T) {
	cases := []struct {
		name                    string
		isTTY                   bool
		format                  string
		noBanner, noColor, want bool
	}{
		{"interactive text", true, "text", false, false, true},
		{"piped", false, "text", false, false, false},
		{"json", true, "json", false, false, false},
		{"no-banner flag", true, "text", true, false, false},
		{"NO_COLOR set", true, "text", false, true, false},
		{"everything suppressing", false, "json", true, true, false},
	}
	for _, c := range cases {
		if got := shouldShowBanner(c.isTTY, c.format, c.noBanner, c.noColor); got != c.want {
			t.Errorf("%s: shouldShowBanner(%v, %q, %v, %v) = %v, want %v",
				c.name, c.isTTY, c.format, c.noBanner, c.noColor, got, c.want)
		}
	}
}

func TestShouldUseColorAndUnicode(t *testing.T) {
	if !shouldUseColor(true, "text", false, "xterm-256color") {
		t.Error("TTY without NO_COLOR should use colour")
	}
	for name, got := range map[string]bool{
		"piped":    shouldUseColor(false, "text", false, "xterm"),
		"json":     shouldUseColor(true, "json", false, "xterm"),
		"NO_COLOR": shouldUseColor(true, "text", true, "xterm"),
		"dumb":     shouldUseColor(true, "text", false, "dumb"),
	} {
		if got {
			t.Errorf("colour should be off when %s", name)
		}
	}
	if !shouldUseUnicode(true, "xterm-256color") {
		t.Error("TTY should use unicode symbols")
	}
	if shouldUseUnicode(false, "xterm") || shouldUseUnicode(true, "dumb") {
		t.Error("unicode should fall back to ASCII when piped or TERM=dumb")
	}
}

func TestNoColorSet(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	if !noColorSet() {
		t.Error("NO_COLOR=1 should count as set")
	}
	// Set-but-empty also counts (https://no-color.org).
	t.Setenv("NO_COLOR", "")
	if !noColorSet() {
		t.Error("NO_COLOR set to empty should still count as set")
	}
}

func TestIsTerminal(t *testing.T) {
	if isTerminal(&bytes.Buffer{}) {
		t.Error("bytes.Buffer is not a terminal")
	}
	f, err := os.Create(filepath.Join(t.TempDir(), "out.txt"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if isTerminal(f) {
		t.Error("regular file is not a terminal")
	}
}

func TestBannerShape(t *testing.T) {
	if len(bannerLines) < 4 || len(bannerLines) > 6 {
		t.Errorf("banner has %d lines, want 4-6", len(bannerLines))
	}
	banner := strings.Join(bannerLines, "\n")
	for _, r := range banner {
		if r > 127 {
			t.Errorf("banner must be pure ASCII, found %q", r)
		}
	}
	if strings.Contains(banner, "\x1b") {
		t.Error("banner must not embed ANSI escapes")
	}
	if !strings.Contains(banner, "uptime checker v"+version) {
		t.Errorf("banner tagline missing version:\n%s", banner)
	}
	var buf bytes.Buffer
	printBanner(&buf, uiStyle{})
	if !strings.HasSuffix(buf.String(), "\n\n") {
		t.Errorf("banner should end with a blank line, got %q", buf.String())
	}
}

func sampleResults() []Result {
	days := 5
	return []Result{
		{Target: "https://example.com", Kind: "http", Up: true, Status: "200 OK",
			LatencyMS: 84.2, TLSExpiry: "2026-03-14", TLSDays: &days},
		{Target: "db.internal:5432", Kind: "tcp", Up: false, LatencyMS: 5000,
			Error: "connection refused"},
	}
}

func TestPrintTextUnicode(t *testing.T) {
	var buf bytes.Buffer
	printText(&buf, sampleResults(), uiStyle{unicode: true})
	out := buf.String()
	for _, want := range []string{
		"STATUS", "TARGET", "LATENCY", "DETAIL",
		"✓ UP", "✗ DOWN", "─",
		"https://example.com", "84.2ms", "200 OK",
		"(TLS expires 2026-03-14, 5d left)", "<-- renew soon",
		"connection refused", "1/2 up",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("unicode table missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "\x1b") {
		t.Errorf("no colour expected with colour off:\n%q", out)
	}
}

func TestPrintTextASCIIFallback(t *testing.T) {
	var buf bytes.Buffer
	printText(&buf, sampleResults(), uiStyle{})
	out := buf.String()
	for _, want := range []string{"+ UP", "x DOWN", "------", "1/2 up"} {
		if !strings.Contains(out, want) {
			t.Errorf("ASCII table missing %q:\n%s", want, out)
		}
	}
	for _, banned := range []string{"✓", "✗", "─", "\x1b"} {
		if strings.Contains(out, banned) {
			t.Errorf("ASCII table must not contain %q:\n%s", banned, out)
		}
	}
}

func TestPrintTextAlignment(t *testing.T) {
	var buf bytes.Buffer
	printText(&buf, sampleResults(), uiStyle{})
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	// Header, separator, two result rows, blank line, summary.
	if len(lines) != 6 {
		t.Fatalf("got %d lines, want 6:\n%s", len(lines), buf.String())
	}
	// The latency column (ending in "ms") must line up across rows
	// even though target lengths differ.
	if a, b := strings.Index(lines[2], "ms"), strings.Index(lines[3], "ms"); a != b {
		t.Errorf("latency column misaligned: row1 ms at %d, row2 at %d\n%s", a, b, buf.String())
	}
	if lines[5] != "1/2 up" {
		t.Errorf("summary = %q, want %q", lines[5], "1/2 up")
	}
}

func TestPrintTextColor(t *testing.T) {
	var buf bytes.Buffer
	printText(&buf, sampleResults(), uiStyle{color: true, unicode: true})
	out := buf.String()
	for _, want := range []string{"\x1b[32m✓ UP\x1b[0m", "\x1b[31m✗ DOWN\x1b[0m"} {
		if !strings.Contains(out, want) {
			t.Errorf("coloured table missing %q:\n%q", want, out)
		}
	}
}

// Piped output (here a bytes.Buffer, so not a TTY) must never carry
// the banner or ANSI codes, with or without --no-banner / NO_COLOR,
// and exit codes must be unchanged.
func TestRunPipedHasNoBannerOrColor(t *testing.T) {
	for _, args := range [][]string{
		{"127.0.0.1:1"},
		{"--no-banner", "127.0.0.1:1"},
		{"--format", "json", "127.0.0.1:1"},
	} {
		var out, errBuf bytes.Buffer
		if code := run(args, &out, &errBuf); code != 1 {
			t.Errorf("run(%v) = %d, want 1 (target down)", args, code)
		}
		if strings.Contains(out.String(), "uptime checker") {
			t.Errorf("run(%v): banner leaked into piped output:\n%s", args, out.String())
		}
		if strings.Contains(out.String(), "\x1b") {
			t.Errorf("run(%v): ANSI codes leaked into piped output:\n%q", args, out.String())
		}
	}

	t.Setenv("NO_COLOR", "1")
	var out, errBuf bytes.Buffer
	if code := run([]string{"127.0.0.1:1"}, &out, &errBuf); code != 1 {
		t.Errorf("NO_COLOR run = %d, want 1", code)
	}
	if strings.Contains(out.String(), "uptime checker") || strings.Contains(out.String(), "\x1b") {
		t.Errorf("NO_COLOR output must be plain:\n%q", out.String())
	}
	if !strings.Contains(out.String(), "x DOWN") {
		t.Errorf("piped output should use ASCII fallback:\n%s", out.String())
	}
}
