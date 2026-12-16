package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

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

func TestHostGuardRefusesNonLoopbackHosts(t *testing.T) {
	t.Parallel()
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	h := hostGuard("8088", ok)
	for host, want := range map[string]int{
		"127.0.0.1:8088":        http.StatusOK,
		"localhost:8088":        http.StatusOK,
		"[::1]:8088":            http.StatusOK,
		"attacker.example:8088": http.StatusMisdirectedRequest, // DNS rebinding to 127.0.0.1
		"127.0.0.1:9999":        http.StatusMisdirectedRequest,
		"":                      http.StatusMisdirectedRequest,
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/healthz", nil)
		req.Host = host
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != want {
			t.Errorf("Host %q: status %d, want %d", host, rr.Code, want)
		}
	}
}
