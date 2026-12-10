package main

import (
	"errors"
	"net/http"
	"sync/atomic"
)

// readinessFlag is a readiness check that starts failing and passes once
// Ready is called. It never fails again, by design. A component whose
// listener fails ends the process. The backend stays ready through an API
// server outage: its cache keeps serving reads, and failing readiness then
// would take every replica out of the Service at once. The zero value is
// ready to use.
type readinessFlag struct {
	ready atomic.Bool
}

// Ready marks the flag ready. Calling it again does nothing.
func (f *readinessFlag) Ready() {
	f.ready.Store(true)
}

// Check returns an error until Ready is called. Its signature matches the
// checkers that controller-runtime's healthz.Handler runs. The error is a
// fixed string so the unauthenticated probe endpoints reveal nothing beyond
// which checks exist.
func (f *readinessFlag) Check(_ *http.Request) error {
	if !f.ready.Load() {
		return errors.New("not ready")
	}
	return nil
}
