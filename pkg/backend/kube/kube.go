// Package kube is a backend implementation that uses the Tinkerbell CRDs to get DHCP data.
package kube

import (
	"context"
	"fmt"
	"slices"

	"github.com/go-logr/logr"
	"github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	"github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	bmcv1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"golang.org/x/sync/errgroup"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
)

// TODO(jacobweinstock): think about whether all methods should return the v1alpha1 objects and then
// let the consumers of this package convert them to the data objects.

const tracerName = "github.com/tinkerbell/tinkerbell"

// Backend is a backend implementation that uses the Tinkerbell CRDs to get DHCP data.
type Backend struct {
	cluster cluster.Cluster
	// ConfigFilePath is the path to a kubernetes config file (kubeconfig).
	ConfigFilePath string
	// APIURL is the Kubernetes API URL.
	APIURL string
	// Namespaces are the namespaces the kubernetes client watches, one watch per
	// namespace and type. Empty means all namespaces.
	// Only the cache enforces them, so reads that bypass the cache must check them
	// themselves, with Watches.
	Namespaces []string
	// ClientConfig is a Kubernetes client config. If specified, it will be used instead of
	// constructing a client using the other configuration in this object. Optional.
	ClientConfig *rest.Config
	// Indexes to register
	Indexes       map[IndexType]Index
	dynamicClient dynamic.Interface
	// HardwareReferenceAllowListRules and HardwareReferenceDenyListRules are the Quamina rules
	// ResolveReferences applies. An empty deny list denies every reference.
	HardwareReferenceAllowListRules []string
	HardwareReferenceDenyListRules  []string
	// Rendering serves Hardware with the templates in its spec rendered.
	Rendering bool
	// Logger receives background rendering errors. Optional.
	Logger logr.Logger
	store  *renderStore
	// QPS is the maximum queries per second to the Kubernetes API server.
	// If set to 0, defaults to 5. Negative values disable rate limiting.
	QPS float32
	// Burst is the maximum burst for throttle in the Kubernetes client.
	// If set to 0, defaults to 10. Negative values disable burst limiting.
	Burst int
}

type Index struct {
	Obj          client.Object
	Field        string
	ExtractValue client.IndexerFunc
}

// NewBackend returns a controller-runtime cluster.Cluster with the Tinkerbell runtime
// scheme registered, and indexers for:
// * Hardware by MAC address
// * Hardware by IP address
//
// Callers must instantiate the client-side cache by calling Start() before use.
func NewBackend(cfg Backend, opts ...cluster.Option) (*Backend, error) {
	if cfg.ClientConfig == nil {
		b, err := loadConfig(cfg)
		if err != nil {
			return nil, err
		}
		cfg = b
	}
	rs := runtime.NewScheme()

	if err := scheme.AddToScheme(rs); err != nil {
		return nil, err
	}

	if err := tinkerbell.AddToScheme(rs); err != nil {
		return nil, err
	}

	if err := bmc.AddToScheme(rs); err != nil {
		return nil, err
	}

	if err := v1alpha2.AddToScheme(rs); err != nil {
		return nil, err
	}

	if err := bmcv1alpha2.AddToScheme(rs); err != nil {
		return nil, err
	}

	conf := func(o *cluster.Options) {
		o.Scheme = rs
		if len(cfg.Namespaces) > 0 {
			o.Cache.DefaultNamespaces = make(map[string]cache.Config, len(cfg.Namespaces))
			for _, ns := range cfg.Namespaces {
				o.Cache.DefaultNamespaces[ns] = cache.Config{}
			}
		}
	}
	opts = append(opts, conf)
	// remove nils from opts
	sanitizedOpts := make([]cluster.Option, 0, len(opts))
	for _, opt := range opts {
		if opt != nil {
			sanitizedOpts = append(sanitizedOpts, opt)
		}
	}
	c, err := cluster.New(cfg.ClientConfig, sanitizedOpts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create new cluster config: %w", err)
	}

	for _, i := range cfg.Indexes {
		err := c.GetFieldIndexer().IndexField(context.Background(), i.Obj, i.Field, i.ExtractValue)
		// The index of a deprecated kind that is not installed, its CRD removed once nothing of the kind
		// was left: there is nothing to look up, and what looks it up gets that answer (see
		// BMCConnection). Any other kind that is missing is an error.
		if _, deprecated := i.Obj.(*bmc.Machine); deprecated && meta.IsNoMatchError(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("failed to setup indexer(%s): %w", i.Field, err)
		}
	}

	dc, err := dynamic.NewForConfig(cfg.ClientConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create dynamic client: %w", err)
	}

	b := &Backend{
		cluster:                         c,
		ConfigFilePath:                  cfg.ConfigFilePath,
		APIURL:                          cfg.APIURL,
		Namespaces:                      slices.Clone(cfg.Namespaces),
		ClientConfig:                    cfg.ClientConfig,
		dynamicClient:                   dc,
		HardwareReferenceAllowListRules: cfg.HardwareReferenceAllowListRules,
		HardwareReferenceDenyListRules:  cfg.HardwareReferenceDenyListRules,
		Rendering:                       cfg.Rendering,
		Logger:                          cfg.Logger,
	}
	if b.Rendering {
		if b.store, err = b.newRenderStore(); err != nil {
			return nil, err
		}
	}

	return b, nil
}

// ClientConfig returns the Kubernetes client config that a Backend made of cfg uses.
func ClientConfig(cfg Backend) (*rest.Config, error) {
	if cfg.ClientConfig != nil {
		return cfg.ClientConfig, nil
	}
	loaded, err := loadConfig(cfg)
	if err != nil {
		return nil, err
	}
	return loaded.ClientConfig, nil
}

func loadConfig(cfg Backend) (Backend, error) {
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	loadingRules.ExplicitPath = cfg.ConfigFilePath

	overrides := &clientcmd.ConfigOverrides{
		ClusterInfo: clientcmdapi.Cluster{
			Server: cfg.APIURL,
		},
	}
	// With several namespaces there is no single default namespace for the client.
	if len(cfg.Namespaces) == 1 {
		overrides.Context.Namespace = cfg.Namespaces[0]
	}

	loader := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, overrides)
	config, err := loader.ClientConfig()
	if err != nil {
		return Backend{}, fmt.Errorf("failed to load client config: %w", err)
	}
	config.QPS = cfg.QPS
	config.Burst = cfg.Burst
	cfg.ClientConfig = config

	return cfg, nil
}

// Start starts the client-side cache and, with rendering, background rendering.
func (b *Backend) Start(ctx context.Context) error {
	if b.store == nil {
		return b.cluster.Start(ctx)
	}
	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { return b.cluster.Start(ctx) })
	g.Go(func() error { return b.store.Start(ctx, renderWorkers) })
	return g.Wait()
}

// WaitForCacheSync blocks until Start has started the client-side cache and
// every informer the cache holds has synced, or until ctx is done. It reports
// whether they synced. Reads fail before the cache starts and wait while
// their informer syncs, so a caller can hold back traffic until this returns
// true.
//
// The cache holds an informer for each indexed type from NewBackend on. A
// type read without an index, such as a Secret, gets its informer on first
// read, so that read waits for it to sync. Rendered Hardware is not covered:
// rendering finishes after the cache syncs.
func (b *Backend) WaitForCacheSync(ctx context.Context) bool {
	return b.cluster.GetCache().WaitForCacheSync(ctx)
}

func NewFileRestConfig(kubeconfigPath, namespace string) (*rest.Config, error) {
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	loadingRules.ExplicitPath = kubeconfigPath

	overrides := &clientcmd.ConfigOverrides{
		ClusterInfo: clientcmdapi.Cluster{
			Server: "",
		},
		Context: clientcmdapi.Context{
			Namespace: namespace,
		},
	}
	loader := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, overrides)

	return loader.ClientConfig()
}

// Watches reports whether namespace is one the backend watches.
func (b *Backend) Watches(namespace string) bool {
	return len(b.Namespaces) == 0 || slices.Contains(b.Namespaces, namespace)
}

func ternary[T any](condition bool, valueIfTrue, valueIfFalse T) T {
	if condition {
		return valueIfTrue
	}
	return valueIfFalse
}
