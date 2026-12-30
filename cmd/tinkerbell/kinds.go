package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	"github.com/tinkerbell/tinkerbell/cmd/tinkerbell/flag"
	"github.com/tinkerbell/tinkerbell/crd"
	"github.com/tinkerbell/tinkerbell/pkg/backend/kube"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/discovery"
)

const (
	// kindsPollInterval is how often the kinds the cluster serves are looked at.
	kindsPollInterval = 15 * time.Second
	// kindsSettleTimeout is how long the start of Tinkerbell waits for the cluster to stop serving
	// the kinds whose CRDs it deleted.
	kindsSettleTimeout = 15 * time.Second
	// cleanupSettleTimeout is how long the start of Tinkerbell waits for the CRDs it deleted to be gone.
	cleanupSettleTimeout = 30 * time.Second
	// restartTimeout is how long Tinkerbell has to shut down before it is restarted regardless.
	restartTimeout = 30 * time.Second
)

// errRestart ends Tinkerbell for it to be started again (see watchDeprecatedKinds).
var errRestart = errors.New("restarting: the v1alpha1 kinds the cluster serves changed")

// deprecatedKinds returns which of the kinds only v1alpha1 has the cluster serves, as their resources
// ("templates.tinkerbell.org"), in order and joined by commas.
//
// These are the kinds the controllers that replace them with their v1alpha2 form are for. Tinkerbell
// registers those controllers, and the watches and indexes they need, for the kinds that are served
// when it starts, and none of it for a kind that is not: a watch of a kind that is not served only
// fails.
func deprecatedKinds(disc discovery.ServerResourcesInterface) (string, error) {
	only, _ := crd.DeprecatedCRDs()
	served := map[string][]string{}
	var kinds []string
	for _, name := range only {
		resource, group, _ := strings.Cut(name, ".")
		gv := group + "/" + crd.DeprecatedVersion
		if _, ok := served[gv]; !ok {
			list, err := disc.ServerResourcesForGroupVersion(gv)
			switch {
			case apierrors.IsNotFound(err):
				// The cluster serves nothing of the version.
				served[gv] = nil
			case err != nil:
				return "", fmt.Errorf("failed to discover the resources of %s: %w", gv, err)
			default:
				for _, r := range list.APIResources {
					served[gv] = append(served[gv], r.Name)
				}
			}
		}
		if slices.Contains(served[gv], resource) {
			kinds = append(kinds, name)
		}
	}
	return strings.Join(kinds, ","), nil
}

// settledDeprecatedKinds returns the kinds only v1alpha1 has that the cluster serves, once that is
// want, or what they are when timeout has passed. The API server stops listing a kind a moment after
// its CRD is gone, and what is read in that moment is what Tinkerbell would start with.
func settledDeprecatedKinds(ctx context.Context, disc discovery.ServerResourcesInterface, want string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for {
		kinds, err := deprecatedKinds(disc)
		if err != nil || kinds == want || !time.Now().Before(deadline) {
			return kinds, err
		}
		select {
		case <-ctx.Done():
			return kinds, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// watchDeprecatedKinds returns errRestart when the kinds only v1alpha1 has that the cluster serves
// are no longer the ones Tinkerbell started with, and nil when ctx is done.
//
// A CRD that is deleted, as the cleanup of v1alpha1 does once nothing of its kind is left, leaves
// controllers whose watches fail, and one that is installed has no controller. Tinkerbell has no way
// to take a controller out of a running manager, so it starts again, as it would after a change of
// its flags.
func watchDeprecatedKinds(ctx context.Context, log logr.Logger, disc discovery.ServerResourcesInterface, started string, interval time.Duration) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		kinds, err := deprecatedKinds(disc)
		if err != nil {
			// Not knowing is no reason to restart.
			log.V(1).Info("could not look at the v1alpha1 kinds the cluster serves", "error", err.Error())
			continue
		}
		if kinds != started {
			log.Info("the v1alpha1 kinds the cluster serves changed: restarting, to run the controllers of the kinds there are now", "started with", started, "now", kinds)
			return errRestart
		}
	}
}

// deprecatedKindsWatch is what Tinkerbell does about the kinds only v1alpha1 has while it runs.
type deprecatedKindsWatch struct {
	log  logr.Logger
	disc discovery.ServerResourcesInterface
	// cleanup takes v1alpha1 out of the cluster, nil when it is disabled or not permitted.
	cleanup *crd.Cleanup
	// started is the kinds that were served when Tinkerbell started, nil when that could not be found out.
	started *string
	// restart starts Tinkerbell again without waiting for it to shut down, and exit ends it when
	// that fails.
	restart func() error
	exit    func(code int)
	// interval is how often the kinds are looked at, and timeout how long Tinkerbell has to shut down
	// before it is restarted regardless.
	interval, timeout time.Duration
}

// newDeprecatedKinds does the part of the cleanup of v1alpha1 that needs no waiting, when the cleanup
// is enabled, and returns what goes on while Tinkerbell runs. It is called before anything is made
// that depends on the kinds the cluster serves.
func newDeprecatedKinds(ctx context.Context, log logr.Logger, globals *flag.GlobalConfig) (*deprecatedKindsWatch, error) {
	cfg, err := kube.ClientConfig(kube.Backend{
		ConfigFilePath: globals.BackendKubeConfig,
		Namespaces:     globals.BackendKubeNamespaces,
		QPS:            defaultQPS,
		Burst:          defaultBurst,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to load the client config for the v1alpha1 kinds: %w", err)
	}
	disc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create the discovery client: %w", err)
	}
	w := &deprecatedKindsWatch{log: log, disc: disc, restart: restart, exit: os.Exit, interval: kindsPollInterval, timeout: restartTimeout}

	done := false
	if globals.EnableV1alpha1Cleanup {
		cleanup, err := crd.NewCleanup(cfg, log.WithName("v1alpha1-cleanup"))
		if err != nil {
			return nil, err
		}
		switch done, err = cleanup.Settle(ctx, cleanupSettleTimeout); {
		case apierrors.IsForbidden(err):
			log.Info("not cleaning up the v1alpha1 CRDs: not permitted to", "error", err.Error())
		case err != nil:
			// It goes on while Tinkerbell runs.
			log.Error(err, "cleaning up the v1alpha1 CRDs failed, trying again")
			w.cleanup = cleanup
		default:
			w.cleanup = cleanup
		}
	}

	var kinds string
	if done {
		kinds, err = settledDeprecatedKinds(ctx, disc, "", kindsSettleTimeout)
	} else {
		kinds, err = deprecatedKinds(disc)
	}
	if err != nil {
		// What they are now is found out when the cluster answers.
		log.Error(err, "could not look at the v1alpha1 kinds the cluster serves")
		return w, nil
	}
	w.started = &kinds
	log.Info("the kinds only v1alpha1 has that the cluster serves", "kinds", kinds)

	return w, nil
}

// clean runs the cleanup of v1alpha1 until ctx is done.
func (w *deprecatedKindsWatch) clean(ctx context.Context) func() error {
	return func() error {
		if w.cleanup == nil {
			return nil
		}
		return w.cleanup.Run(ctx)
	}
}

// watch ends Tinkerbell, for it to start again, when the kinds the cluster serves change.
func (w *deprecatedKindsWatch) watch(ctx context.Context) func() error {
	return func() error {
		for w.started == nil {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(w.interval):
			}
			if kinds, err := deprecatedKinds(w.disc); err == nil {
				w.started = &kinds
			}
		}
		err := watchDeprecatedKinds(ctx, w.log, w.disc, *w.started, w.interval)
		if errors.Is(err, errRestart) {
			// A shutdown that hangs must not leave Tinkerbell down.
			time.AfterFunc(w.timeout, func() {
				w.log.Info("Tinkerbell did not shut down in time: restarting regardless", "timeout", w.timeout.String())
				if err := w.restart(); err != nil {
					// Whatever supervises Tinkerbell starts it again.
					w.log.Error(err, "failed to restart")
					w.exit(1)
				}
			})
		}
		return err
	}
}

// restart replaces the process with a new one of the same program, arguments and environment: Tinkerbell
// starts again without its supervisor, where it has one, counting a failure.
func restart() error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("failed to find the program to restart: %w", err)
	}
	if err := syscall.Exec(exe, os.Args, os.Environ()); err != nil { //nolint:gosec // Tinkerbell starts itself again, with the arguments it was started with.
		return fmt.Errorf("failed to restart %s: %w", exe, err)
	}
	return nil
}
