package main

import (
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/google/go-cmp/cmp"
	"github.com/tinkerbell/tinkerbell/cmd/tinkerbell/flag"
	"github.com/tinkerbell/tinkerbell/secondstar"
	"github.com/tinkerbell/tinkerbell/smee"
	"github.com/tinkerbell/tinkerbell/tink/server"
)

func TestReadinessFlag(t *testing.T) {
	var f readinessFlag
	if err := f.Check(nil); err == nil {
		t.Fatal("Check() = nil before Ready, want an error")
	}

	f.Ready()
	if err := f.Check(nil); err != nil {
		t.Fatalf("Check() = %v after Ready, want nil", err)
	}

	f.Ready()
	if err := f.Check(nil); err != nil {
		t.Fatalf("Check() = %v after a second Ready, want nil", err)
	}
}

// Components call Ready from their own goroutines while the HTTP server runs
// Check, so the race detector must find nothing here.
func TestReadinessFlagConcurrentUse(t *testing.T) {
	var f readinessFlag
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { f.Ready() })
		wg.Go(func() { _ = f.Check(nil) })
	}
	wg.Wait()
	if err := f.Check(nil); err != nil {
		t.Fatalf("Check() = %v, want nil", err)
	}
}

// At the default log level this line is the only one that names a check, so
// each check must log it exactly once.
func TestReadinessFlagLogsItsNameOnce(t *testing.T) {
	var lines []string
	log := funcr.New(func(_, args string) { lines = append(lines, args) }, funcr.Options{})

	checks := newReadinessChecks(log)
	smeeReady := checks.add("smee")
	checks.add("backend")
	if len(lines) != 0 {
		t.Fatalf("logged %q before any check passed, want nothing", lines)
	}

	smeeReady.Ready()
	smeeReady.Ready()
	if len(lines) != 1 || !strings.Contains(lines[0], `"check"="smee"`) {
		t.Errorf("logged %q, want one line naming smee", lines)
	}
}

// A service wired to the wrong check, or enabled without one, would leave
// /readyz failing forever or passing too early.
func TestAddServices(t *testing.T) {
	tests := map[string]struct {
		globals flag.GlobalConfig
		want    []string
	}{
		"all services": {
			globals: flag.GlobalConfig{EnableSmee: true, EnableTinkServer: true, EnableSecondStar: true},
			want:    []string{"secondstar", "smee", "tink-server"},
		},
		"smee only":        {globals: flag.GlobalConfig{EnableSmee: true}, want: []string{"smee"}},
		"tink server only": {globals: flag.GlobalConfig{EnableTinkServer: true}, want: []string{"tink-server"}},
		"secondstar only":  {globals: flag.GlobalConfig{EnableSecondStar: true}, want: []string{"secondstar"}},
		"controllers have no check": {
			globals: flag.GlobalConfig{EnableTinkController: true, EnableRufio: true},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s := &flag.SmeeConfig{Config: &smee.Config{}}
			ts := &flag.TinkServerConfig{Config: &server.Config{}}
			ssc := &flag.SecondStarConfig{Config: &secondstar.Config{}}
			checks := newReadinessChecks(logr.Discard())
			checks.addServices(&tt.globals, s, ts, ssc)

			if diff := cmp.Diff(tt.want, slices.Sorted(maps.Keys(checks.checkers))); diff != "" {
				t.Fatalf("checks mismatch (-want +got):\n%s", diff)
			}

			// Each component's report must pass its own check and no other.
			reporters := map[string]interface{ Ready() }{}
			if s.Config.Readiness != nil {
				reporters["smee"] = s.Config.Readiness
			}
			if ts.Config.Readiness != nil {
				reporters["tink-server"] = ts.Config.Readiness
			}
			if ssc.Config.Readiness != nil {
				reporters["secondstar"] = ssc.Config.Readiness
			}
			if diff := cmp.Diff(tt.want, slices.Sorted(maps.Keys(reporters))); diff != "" {
				t.Fatalf("reporters mismatch (-want +got):\n%s", diff)
			}
			reported := map[string]bool{}
			for _, name := range tt.want {
				reporters[name].Ready()
				reported[name] = true
				for check, checker := range checks.checkers {
					if passes := checker(nil) == nil; passes != reported[check] {
						t.Errorf("after %s reported, check %s passes = %v, want %v", name, check, passes, reported[check])
					}
				}
			}
		})
	}
}
