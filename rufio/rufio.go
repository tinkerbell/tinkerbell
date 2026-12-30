/*
Copyright 2022 Tinkerbell.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package rufio

import (
	"context"
	"time"

	"github.com/go-logr/logr"
	"github.com/tinkerbell/tinkerbell/rufio/internal/controller"
	"k8s.io/apimachinery/pkg/runtime"
	controllerruntime "sigs.k8s.io/controller-runtime"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
)

type Config struct {
	// EnableLeaderElection makes the Rufio controllers wait until the manager they are registered
	// with is elected leader.
	EnableLeaderElection bool
	// LeaderElectionNamespace is the namespace of the manager's leader election Lease.
	LeaderElectionNamespace   string
	BMCConnectTimeout         time.Duration
	PowerCheckInterval        time.Duration
	InventoryRefreshInterval  time.Duration
	EnableInventoryCollection bool
	MaxConcurrentReconciles   int
}

type Option func(*Config)

func WithEnableLeaderElection(enableLeaderElection bool) Option {
	return func(c *Config) {
		c.EnableLeaderElection = enableLeaderElection
	}
}

func WithBmcConnectTimeout(timeout time.Duration) Option {
	return func(c *Config) {
		c.BMCConnectTimeout = timeout
	}
}

func WithPowerCheckInterval(interval time.Duration) Option {
	return func(c *Config) {
		c.PowerCheckInterval = interval
	}
}

func WithInventoryRefreshInterval(interval time.Duration) Option {
	return func(c *Config) {
		c.InventoryRefreshInterval = interval
	}
}

// WithEnableInventoryCollection is a fleet-wide kill switch for BMC (out-of-band)
// inventory collection. Individual Hardware objects can additionally opt out via
// the tinkerbell.org/disable-outofband-inventory annotation.
func WithEnableInventoryCollection(enable bool) Option {
	return func(c *Config) {
		c.EnableInventoryCollection = enable
	}
}

func WithLeaderElectionNamespace(namespace string) Option {
	return func(c *Config) {
		c.LeaderElectionNamespace = namespace
	}
}

func NewConfig(opts ...Option) *Config {
	defaults := &Config{
		EnableLeaderElection:      true,
		EnableInventoryCollection: true,
		MaxConcurrentReconciles:   1,
	}

	for _, opt := range opts {
		opt(defaults)
	}

	return defaults
}

// AddToScheme adds the types the Rufio controllers read and write to s.
func AddToScheme(s *runtime.Scheme) error {
	return controller.AddToScheme(s)
}

// ConfigureManager changes the options of a manager to what the Rufio controllers need of it, before
// the manager is created: its client reads ConfigMaps from the API server, not from a cache.
func ConfigureManager(opts *controllerruntime.Options) {
	controller.DisableConfigMapCache(opts)
}

// SetupWithManager registers the Rufio controllers with mgr, a manager whose scheme went through
// AddToScheme and whose options through ConfigureManager. The manager is the one the other controllers
// of Tinkerbell are registered with: it is the caller's to start, and its cache and its leader election
// are shared.
//
// Rufio therefore does not decide whether a leader is elected. It decides whether its controllers wait
// for one: with EnableLeaderElection they run in the replica that leads, and without it in every
// replica. log is the logger of the controllers.
func (c *Config) SetupWithManager(ctx context.Context, mgr controllerruntime.Manager, log logr.Logger) error {
	opts := ctrlcontroller.Options{
		MaxConcurrentReconciles: c.MaxConcurrentReconciles,
		NeedLeaderElection:      &c.EnableLeaderElection,
		Logger:                  log,
	}

	return controller.SetupWithManager(ctx, mgr, c.BMCConnectTimeout, c.PowerCheckInterval, c.InventoryRefreshInterval, c.EnableInventoryCollection, opts)
}
