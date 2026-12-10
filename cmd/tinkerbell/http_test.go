package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	httpserver "github.com/tinkerbell/tinkerbell/pkg/http/server"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
)

func TestRegisterProbes(t *testing.T) {
	var backend, tinkServer readinessFlag
	routeList := &httpserver.Routes{}
	registerProbes(routeList, map[string]healthz.Checker{
		"backend":     backend.Check,
		"tink-server": tinkServer.Check,
	})
	mux, _ := routeList.Muxes(logr.Discard(), 0, false)

	get := func(t *testing.T, target string) (int, string) {
		t.Helper()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		body, err := io.ReadAll(rec.Result().Body)
		if err != nil {
			t.Fatal(err)
		}
		return rec.Code, string(body)
	}

	backend.Ready()

	tests := []struct {
		target   string
		wantCode int
		// wantBody lists substrings the body must contain.
		wantBody []string
	}{
		{"/livez", http.StatusOK, []string{"ok"}},
		{"/livez/ping", http.StatusOK, []string{"ok"}},
		{"/healthz", http.StatusOK, []string{"ok"}},
		// Failures always list every check, so a request by hand says what is missing.
		{"/readyz", http.StatusInternalServerError, []string{"[+]backend ok", "[-]tink-server failed"}},
		{"/readyz/backend", http.StatusOK, []string{"ok"}},
		{"/readyz/tink-server", http.StatusInternalServerError, []string{"not ready"}},
		{"/readyz/unknown", http.StatusNotFound, nil},
		{"/readyz?exclude=tink-server", http.StatusOK, nil},
	}
	for _, tt := range tests {
		t.Run(tt.target, func(t *testing.T) {
			code, body := get(t, tt.target)
			if code != tt.wantCode {
				t.Errorf("GET %s = %d, want %d; body:\n%s", tt.target, code, tt.wantCode, body)
			}
			for _, want := range tt.wantBody {
				if !strings.Contains(body, want) {
					t.Errorf("GET %s body = %q, want it to contain %q", tt.target, body, want)
				}
			}
		})
	}

	tinkServer.Ready()
	if code, body := get(t, "/readyz"); code != http.StatusOK {
		t.Errorf("GET /readyz = %d once every check passes, want %d; body:\n%s", code, http.StatusOK, body)
	}
	if code, body := get(t, "/readyz?verbose"); code != http.StatusOK || !strings.Contains(body, "[+]tink-server ok") {
		t.Errorf("GET /readyz?verbose = %d %q, want %d listing tink-server", code, body, http.StatusOK)
	}
}

// With no enabled service there is nothing to wait for, so the pod is ready
// as soon as the server answers.
func TestRegisterProbesWithoutChecks(t *testing.T) {
	routeList := &httpserver.Routes{}
	registerProbes(routeList, map[string]healthz.Checker{})
	mux, _ := routeList.Muxes(logr.Discard(), 0, false)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("GET /readyz = %d, want %d", rec.Code, http.StatusOK)
	}
}
