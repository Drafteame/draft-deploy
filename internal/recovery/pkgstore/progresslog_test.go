package pkgstore

import (
	"strings"
	"testing"
)

func TestLogProgressWritesTheStartAndEveryTenZips(t *testing.T) {
	var lines []string
	listener, status := LogProgress(func(l string) { lines = append(lines, l) })
	if status() != "" {
		t.Fatalf("status before anything: %q", status())
	}
	listener(Progress{Op: "upload", Total: 25, TotalBytes: 250 << 20})
	for i := 1; i <= 25; i++ {
		listener(Progress{Op: "upload", Done: i, Total: 25, Bytes: int64(i) * 10 << 20, TotalBytes: 250 << 20})
	}
	want := []string{"upload: 25 zips, 250 MB", "upload: 10/25 zips, 100/250 MB", "upload: 20/25 zips, 200/250 MB"}
	if strings.Join(lines, "|") != strings.Join(want, "|") {
		t.Fatalf("lines %q, want %q", lines, want)
	}
	if got := status(); got != "upload: 25/25 zips, 250/250 MB" {
		t.Errorf("status %q", got)
	}
	lines = nil
	for i := 1; i <= 70; i++ {
		listener(Progress{Op: "verify", Done: i, Total: 70, Bytes: int64(i) << 20})
	}
	if len(lines) != 6 || lines[0] != "verify: 10/70 zips, 10 MB" {
		t.Errorf("verify lines %q", lines)
	}
}
