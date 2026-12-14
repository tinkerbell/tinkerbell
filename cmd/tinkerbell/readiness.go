package main

import (
	"errors"
	"net/http"
	"sync/atomic"

	"github.com/go-logr/logr"
	"github.com/tinkerbell/tinkerbell/cmd/tinkerbell/flag"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
)

// readinessChecks holds the checks /readyz runs: one for each enabled service
// with its own listeners, and one for the backend cache the services read. The
// backend check covers the indexed types, not rendering, which finishes after
// the cache syncs. Tootles and the UI have no check, because the HTTP server
// that answers the probe serves them. Controllers take no traffic, and with
// leader election a standby replica never starts them, so they have none
// either.
type readinessChecks struct {
	log      logr.Logger
	checkers map[string]healthz.Checker
}

func newReadinessChecks(log logr.Logger) *readinessChecks {
	return &readinessChecks{log: log, checkers: map[string]healthz.Checker{}}
}

// add registers a check that fails until the returned flag is ready.
func (r *readinessChecks) add(name string) *readinessFlag {
	f := &readinessFlag{name: name, log: r.log}
	r.checkers[name] = f.Check
	return f
}

// addServices registers a check for each enabled service with its own
// listeners, and has the service report to it.
func (r *readinessChecks) addServices(globals *flag.GlobalConfig, s *flag.SmeeConfig, ts *flag.TinkServerConfig, ssc *flag.SecondStarConfig) {
	if globals.EnableSmee {
		s.Config.Readiness = r.add("smee")
	}
	if globals.EnableTinkServer {
		ts.Config.Readiness = r.add("tink-server")
	}
	if globals.EnableSecondStar {
		ssc.Config.Readiness = r.add("secondstar")
	}
}

// readinessFlag is a readiness check that starts failing and passes once
// Ready is called. It never fails again, by design: it reports that a service
// started, not that it still works. A component that can't bind ends the
// process instead. The backend stays ready through an API server outage: its
// cache keeps serving reads, and failing readiness then would take every
// replica out of the Service at once. The zero value is ready to use.
type readinessFlag struct {
	name  string
	log   logr.Logger
	ready atomic.Bool
}

// Ready marks the flag ready and logs its name. Calling it again does nothing.
//
// The log line is how an operator finds the check a pod is stuck on: it is the
// one with no line. Neither kubelet's probe events nor healthz.Handler's Info
// line name the failing check.
func (f *readinessFlag) Ready() {
	if f.ready.CompareAndSwap(false, true) {
		f.log.Info("readiness check passed", "check", f.name)
	}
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
