//go:build !windows

package main

import "io"

// enableANSI is a no-op outside Windows: Unix terminals interpret
// ANSI escape sequences natively.
func enableANSI(io.Writer) bool { return true }
