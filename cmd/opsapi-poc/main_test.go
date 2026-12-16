package main

import "testing"

func TestRequireLoopback(t *testing.T) {
	t.Parallel()
	for addr, ok := range map[string]bool{
		"127.0.0.1:8088": true,
		"[::1]:8088":     true,
		"0.0.0.0:8088":   false,
		":8088":          false,
		"localhost:8088": false, // a name can resolve anywhere
		"10.0.0.5:8088":  false,
	} {
		if err := requireLoopback(addr); (err == nil) != ok {
			t.Errorf("requireLoopback(%q) = %v, want ok=%v", addr, err, ok)
		}
	}
}
