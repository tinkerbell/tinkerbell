package main

import (
	"context"
	"crypto/tls"
	"fmt"

	"github.com/go-logr/logr"
	bmcv1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	bmcv1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"github.com/tinkerbell/tinkerbell/cmd/tinkerbell/flag"
	"github.com/tinkerbell/tinkerbell/rufio"
	"github.com/tinkerbell/tinkerbell/tink/controller"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
)

const (
	// tinkControllerLease and rufioLease are the names of the Leases the Tink controller and Rufio
	// elect a leader with when each has a manager of its own. The one manager they share elects its
	// leader with one of the two, so a replica that has a manager for each, which holds both, keeps a
	// replica that shares one from leading until it is gone, and the other way around.
	tinkControllerLease = "tink-controller.tinkerbell.org"
	rufioLease          = "e74dec1a.bmc.tinkerbell.org"

	// The names of the managers: the one that is shared, and the ones there are instead of it.
	sharedManager         = "controller-manager"
	apiVersionsManager    = "api-versions"
	tinkControllerManager = "tink-controller"
	rufioManager          = "rufio"
)

// controllerManagerConfig says what is registered with a controller manager.
type controllerManagerConfig struct {
	// name is the name of the manager, in logs and errors.
	name string
	// namespaces are the namespaces the manager's cache holds. Empty means all of them.
	namespaces []string
	// webhook is the server of the webhooks of the API, the CRD conversion and the validations. They
	// are served when it names a certificate.
	webhook flag.WebhookConfig
	// tinkController is the Tink controller, nil when it is disabled.
	tinkController    *controller.Config
	tinkControllerLog logr.Logger
	// rufio is Rufio, nil when it is disabled.
	rufio    *rufio.Config
	rufioLog logr.Logger
	// skipNameValidation lets the controllers have names that are taken. controller-runtime gives a
	// name to one controller in a process, and a test makes these managers more than once.
	skipNameValidation bool
}

// managers returns what each controller manager of the process is given, leaving out a manager that
// would have nothing registered with it.
//
// When shared, that is all of c for one manager: one cache, one client and one leader election (see
// leaderElection) for all that controller-runtime runs.
//
// Otherwise it is a manager for the Tink controller and one for Rufio, each with the cache, the
// client, the rate limit and the Lease of its own that it has in upstream Tinkerbell, and a third,
// which elects no leader, for the webhooks of the API. The leader of one is then not the leader of
// the other, and a kind they both watch, like Hardware, is watched and held by each.
func (c controllerManagerConfig) managers(shared bool) []controllerManagerConfig {
	all := c
	all.name = sharedManager
	parts := []controllerManagerConfig{all}
	if !shared {
		apiVersions := controllerManagerConfig{name: apiVersionsManager, webhook: c.webhook}
		tink := controllerManagerConfig{name: tinkControllerManager, tinkController: c.tinkController, tinkControllerLog: c.tinkControllerLog}
		bmc := controllerManagerConfig{name: rufioManager, rufio: c.rufio, rufioLog: c.rufioLog}
		parts = []controllerManagerConfig{apiVersions, tink, bmc}
	}
	var needed []controllerManagerConfig
	for _, part := range parts {
		part.namespaces = c.namespaces
		part.skipNameValidation = c.skipNameValidation
		if part.needed() {
			needed = append(needed, part)
		}
	}
	return needed
}

// logger returns the logger of the manager: the logger of the controllers it is the manager of, or
// log with the name of the manager.
func (c controllerManagerConfig) logger(log logr.Logger) logr.Logger {
	switch c.name {
	case tinkControllerManager:
		return c.tinkControllerLog
	case rufioManager:
		return c.rufioLog
	}
	return log.WithName(c.name)
}

// needed reports whether c has anything to register with a manager.
func (c controllerManagerConfig) needed() bool {
	return c.tinkController != nil || c.rufio != nil || c.webhook.CertPath != ""
}

// leaderElection is the leader election of the controller manager.
type leaderElection struct {
	enabled   bool
	lease     string
	namespace string
}

// leaderElection returns the leader election of the manager. A manager elects one leader, with one
// Lease, for all that is registered with it, so:
//
//   - a leader is elected when the Tink controller or Rufio asks for one. Each of their controllers
//     is told whether to wait for it (controller.Options.NeedLeaderElection): the controllers of the
//     one that did not ask run in every replica, as they did with a manager of their own;
//   - the Lease is the Tink controller's, or Rufio's when only Rufio asks;
//   - when both ask, they have to name the same namespace for it.
//
// A manager that has only one of the two (see managers) elects its leader as that one asks.
func (c controllerManagerConfig) leaderElection() (leaderElection, error) {
	tink := c.tinkController != nil && c.tinkController.EnableLeaderElection
	bmc := c.rufio != nil && c.rufio.EnableLeaderElection
	switch {
	case tink && bmc:
		if c.tinkController.LeaderElectionNamespace != c.rufio.LeaderElectionNamespace {
			return leaderElection{}, fmt.Errorf("the Tink controller and Rufio elect one leader, with one Lease: --%s is %q and --%s is %q, and they must be the same, unless each has a manager of its own (--%s=false)",
				flag.TinkControllerLeaderElectionNamespace.Name, c.tinkController.LeaderElectionNamespace,
				flag.RufioControllerLeaderElectionNamespace.Name, c.rufio.LeaderElectionNamespace,
				flag.EnableSharedManager.Name)
		}
		return leaderElection{enabled: true, lease: tinkControllerLease, namespace: c.tinkController.LeaderElectionNamespace}, nil
	case tink:
		return leaderElection{enabled: true, lease: tinkControllerLease, namespace: c.tinkController.LeaderElectionNamespace}, nil
	case bmc:
		return leaderElection{enabled: true, lease: rufioLease, namespace: c.rufio.LeaderElectionNamespace}, nil
	}
	return leaderElection{}, nil
}

// newControllerManager returns a manager with all that c has for it registered. Of everything in
// Tinkerbell that controller-runtime runs, that is:
//
//   - the webhooks of the API (see setupWebhooks), when c names their certificate: the conversion,
//     which the API server calls to serve v1alpha1 Hardware, Workflows and Jobs, which are stored as
//     v1alpha2, and the validations. They are served in every replica, whoever leads;
//   - the controllers of the Tink controller and of Rufio, when they are enabled. Among them are the
//     ones that move the v1alpha1 kinds a conversion cannot: the Tasks of a Template, the Policy of a
//     WorkflowRuleSet, the bmc Tasks of a Job and the bmc Machine of a Hardware.
//
// What is registered with one manager shares its cache, so a kind several of them watch, like
// Hardware, is watched and held once, and its client, so they share one rate limit against the API
// server.
func newControllerManager(ctx context.Context, cfg *rest.Config, log logr.Logger, c controllerManagerConfig) (manager.Manager, error) {
	scheme, err := managerScheme()
	if err != nil {
		return nil, err
	}
	le, err := c.leaderElection()
	if err != nil {
		return nil, err
	}
	opts := ctrl.Options{
		Scheme:                  scheme,
		Logger:                  log,
		LeaderElection:          le.enabled,
		LeaderElectionID:        le.lease,
		LeaderElectionNamespace: le.namespace,
		Metrics:                 metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress:  "0",
		// Nothing reads the managed fields of an object from the cache, and they are a large part of one.
		Cache: cache.Options{DefaultTransform: cache.TransformStripManagedFields()},
	}
	if len(c.namespaces) > 0 {
		opts.Cache.DefaultNamespaces = make(map[string]cache.Config, len(c.namespaces))
		for _, ns := range c.namespaces {
			opts.Cache.DefaultNamespaces[ns] = cache.Config{}
		}
	}
	if c.webhook.CertPath != "" {
		opts.WebhookServer = webhook.NewServer(webhook.Options{
			Port:    c.webhook.Port,
			CertDir: c.webhook.CertPath,
			// HTTP/2 is off because of its stream cancellation and rapid reset vulnerabilities.
			TLSOpts: []func(*tls.Config){func(t *tls.Config) { t.NextProtos = []string{"http/1.1"} }},
		})
	}
	if c.rufio != nil {
		rufio.ConfigureManager(&opts)
	}
	if c.skipNameValidation {
		opts.Controller.SkipNameValidation = &c.skipNameValidation
	}

	mgr, err := ctrl.NewManager(cfg, opts)
	if err != nil {
		return nil, err
	}

	if c.webhook.CertPath != "" {
		if err := setupWebhooks(ctx, mgr); err != nil {
			return nil, err
		}
	}
	if c.tinkController != nil {
		if err := c.tinkController.SetupWithManager(mgr, c.tinkControllerLog); err != nil {
			return nil, fmt.Errorf("registering the Tink controller: %w", err)
		}
	}
	if c.rufio != nil {
		if err := c.rufio.SetupWithManager(ctx, mgr, c.rufioLog); err != nil {
			return nil, fmt.Errorf("registering Rufio: %w", err)
		}
	}

	return mgr, nil
}

// managerScheme returns the scheme of the controller manager: the types its controllers read and
// write, and both versions of the Tinkerbell API, which is what makes a kind convertible.
func managerScheme() (*runtime.Scheme, error) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		controller.AddToScheme, rufio.AddToScheme,
		v1alpha1.AddToScheme, bmcv1alpha1.AddToScheme, v1alpha2.AddToScheme, bmcv1alpha2.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			return nil, err
		}
	}
	return scheme, nil
}
