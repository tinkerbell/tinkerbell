package main

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	discoveryfake "k8s.io/client-go/discovery/fake"
	ktesting "k8s.io/client-go/testing"
)

const allDeprecatedKinds = "machines.bmc.tinkerbell.org,tasks.bmc.tinkerbell.org,templates.tinkerbell.org,workflowrulesets.tinkerbell.org"

// served returns the discovery of a cluster that serves the resources of each group and version.
func served(resources map[string][]string) *discoveryfake.FakeDiscovery {
	disc := &discoveryfake.FakeDiscovery{Fake: &ktesting.Fake{}}
	setServed(disc, resources)
	return disc
}

func setServed(disc *discoveryfake.FakeDiscovery, resources map[string][]string) {
	disc.Resources = nil
	for gv, names := range resources {
		list := &metav1.APIResourceList{GroupVersion: gv}
		for _, name := range names {
			list.APIResources = append(list.APIResources, metav1.APIResource{Name: name})
		}
		disc.Resources = append(disc.Resources, list)
	}
}

func bothVersions() map[string][]string {
	return map[string][]string{
		"tinkerbell.org/v1alpha1":     {"hardware", "templates", "workflows", "workflowrulesets"},
		"tinkerbell.org/v1alpha2":     {"hardware", "workflows", "tasks", "policies"},
		"bmc.tinkerbell.org/v1alpha1": {"jobs", "machines", "tasks"},
		"bmc.tinkerbell.org/v1alpha2": {"jobs"},
	}
}

func TestDeprecatedKinds(t *testing.T) {
	tests := map[string]struct {
		served map[string][]string
		want   string
	}{
		"both versions": {served: bothVersions(), want: allDeprecatedKinds},
		"v1alpha1 of the kinds both versions have, and one kind only v1alpha1 has": {
			served: map[string][]string{
				"tinkerbell.org/v1alpha1":     {"hardware", "workflows", "templates"},
				"tinkerbell.org/v1alpha2":     {"hardware", "workflows", "tasks", "policies"},
				"bmc.tinkerbell.org/v1alpha1": {"jobs"},
			},
			want: "templates.tinkerbell.org",
		},
		// v1alpha2 has a kind of the name too, in the other group.
		"the Tasks of v1alpha2 are not the bmc Tasks of v1alpha1": {
			served: map[string][]string{"tinkerbell.org/v1alpha2": {"tasks"}, "bmc.tinkerbell.org/v1alpha2": {"jobs"}},
		},
		"nothing of v1alpha1": {
			served: map[string][]string{"tinkerbell.org/v1alpha2": {"hardware"}, "bmc.tinkerbell.org/v1alpha2": {"jobs"}},
		},
		"no Tinkerbell API at all": {},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := deprecatedKinds(served(tt.served))
			if err != nil || got != tt.want {
				t.Errorf("deprecatedKinds() = %q, %v; want %q", got, err, tt.want)
			}
		})
	}

	t.Run("a cluster that does not answer", func(t *testing.T) {
		disc := served(bothVersions())
		disc.PrependReactor("get", "resource", func(ktesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("connection refused")
		})
		if got, err := deprecatedKinds(disc); err == nil {
			t.Errorf("deprecatedKinds() = %q, want the error: not knowing is not the same as none", got)
		}
	})
}

func TestSettledDeprecatedKinds(t *testing.T) {
	ctx := context.Background()

	t.Run("waits for the cluster to stop serving what was deleted", func(t *testing.T) {
		disc := served(bothVersions())
		reads := 0
		disc.PrependReactor("get", "resource", func(ktesting.Action) (bool, runtime.Object, error) {
			// The API server lists a kind for a moment after its CRD is gone.
			if reads++; reads == 3 {
				setServed(disc, map[string][]string{"tinkerbell.org/v1alpha2": {"hardware"}})
			}
			return false, nil, nil
		})
		got, err := settledDeprecatedKinds(ctx, disc, "", 10*time.Second)
		if err != nil || got != "" {
			t.Errorf("settledDeprecatedKinds() = %q, %v; want none", got, err)
		}
	})

	t.Run("returns what is served when the time is up", func(t *testing.T) {
		got, err := settledDeprecatedKinds(ctx, served(bothVersions()), "", 300*time.Millisecond)
		if err != nil || got != allDeprecatedKinds {
			t.Errorf("settledDeprecatedKinds() = %q, %v; want the kinds that are still served", got, err)
		}
	})
}

// TestWatchDeprecatedKinds: Tinkerbell starts again when the kinds it has controllers for are no
// longer the kinds the cluster serves.
func TestWatchDeprecatedKinds(t *testing.T) {
	tests := map[string]struct {
		started string
		then    map[string][]string
	}{
		"the CRDs of the kinds only v1alpha1 has are deleted": {
			started: allDeprecatedKinds,
			then:    map[string][]string{"tinkerbell.org/v1alpha2": {"hardware"}, "bmc.tinkerbell.org/v1alpha2": {"jobs"}},
		},
		"one of them is deleted": {
			started: allDeprecatedKinds,
			then: map[string][]string{
				"tinkerbell.org/v1alpha1":     {"hardware", "templates", "workflows", "workflowrulesets"},
				"bmc.tinkerbell.org/v1alpha1": {"jobs", "machines"},
			},
		},
		"they are installed again": {started: "", then: bothVersions()},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			disc := served(tt.then)
			err := watchDeprecatedKinds(context.Background(), logr.Discard(), disc, tt.started, time.Millisecond)
			if !errors.Is(err, errRestart) {
				t.Errorf("watchDeprecatedKinds() = %v, want a restart", err)
			}
		})
	}

	t.Run("goes on while they are the same, and while the cluster does not answer", func(t *testing.T) {
		disc := served(bothVersions())
		var reads atomic.Int32
		disc.PrependReactor("get", "resource", func(ktesting.Action) (bool, runtime.Object, error) {
			if n := reads.Add(1); n > 4 && n < 12 {
				return true, nil, errors.New("connection refused")
			}
			return false, nil, nil
		})
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- watchDeprecatedKinds(ctx, logr.Discard(), disc, allDeprecatedKinds, time.Millisecond) }()
		deadline := time.Now().Add(10 * time.Second)
		for reads.Load() < 20 {
			if time.Now().After(deadline) {
				t.Fatal("the kinds are no longer looked at")
			}
			select {
			case err := <-done:
				t.Fatalf("watchDeprecatedKinds() = %v, want it to go on", err)
			case <-time.After(time.Millisecond):
			}
		}
		cancel()
		if err := <-done; err != nil {
			t.Errorf("watchDeprecatedKinds() = %v when its context is done, want nil", err)
		}
	})
}

func TestDeprecatedKindsWatch(t *testing.T) {
	t.Run("restarts regardless when Tinkerbell does not shut down in time", func(t *testing.T) {
		restarted := make(chan struct{})
		started := ""
		w := &deprecatedKindsWatch{
			log: logr.Discard(), disc: served(bothVersions()), started: &started,
			restart:  func() error { close(restarted); return nil },
			interval: time.Millisecond, timeout: 20 * time.Millisecond,
		}
		if err := w.watch(context.Background())(); !errors.Is(err, errRestart) {
			t.Fatalf("watch() = %v, want a restart", err)
		}
		// The process is still there: nothing stopped it.
		select {
		case <-restarted:
		case <-time.After(10 * time.Second):
			t.Fatal("Tinkerbell was not restarted")
		}
	})

	t.Run("ends Tinkerbell when it cannot be restarted", func(t *testing.T) {
		exited := make(chan int, 1)
		started := ""
		w := &deprecatedKindsWatch{
			log: logr.Discard(), disc: served(bothVersions()), started: &started,
			restart:  func() error { return errors.New("no such program") },
			exit:     func(code int) { exited <- code },
			interval: time.Millisecond, timeout: 20 * time.Millisecond,
		}
		if err := w.watch(context.Background())(); !errors.Is(err, errRestart) {
			t.Fatalf("watch() = %v, want a restart", err)
		}
		select {
		case code := <-exited:
			if code != 1 {
				t.Errorf("exit code = %d, want 1", code)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("Tinkerbell was not ended")
		}
	})

	t.Run("takes the kinds it could not find out at the start from the first answer", func(t *testing.T) {
		disc := served(bothVersions())
		w := &deprecatedKindsWatch{
			log: logr.Discard(), disc: disc,
			restart:  func() error { return nil },
			interval: time.Millisecond, timeout: time.Hour,
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- w.watch(ctx)() }()
		// Nothing changed since the first answer: it goes on.
		select {
		case err := <-done:
			t.Fatalf("watch() = %v, want it to go on", err)
		case <-time.After(100 * time.Millisecond):
		}
		cancel()
		if err := <-done; err != nil {
			t.Errorf("watch() = %v when its context is done, want nil", err)
		}
	})

	t.Run("runs no cleanup when there is none", func(t *testing.T) {
		w := &deprecatedKindsWatch{log: logr.Discard()}
		if err := w.clean(context.Background())(); err != nil {
			t.Errorf("clean() = %v, want nil", err)
		}
	})
}
