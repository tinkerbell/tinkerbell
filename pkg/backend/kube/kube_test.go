package kube

import (
	"context"
	"net/http"
	"testing"
	"time"

	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
)

func TestNewBackend(t *testing.T) {
	tests := map[string]struct {
		conf      *rest.Config
		opt       cluster.Option
		idxs      map[IndexType]Index
		shouldErr bool
	}{
		"no config": {
			shouldErr: false,
			opt: func(o *cluster.Options) {
				o.NewClient = func(*rest.Config, client.Options) (client.Client, error) {
					return newWorkingClient(t), nil
				}
				o.MapperProvider = func(*rest.Config, *http.Client) (meta.RESTMapper, error) {
					return newWorkingClient(t).RESTMapper(), nil
				}
				o.NewCache = func(*rest.Config, cache.Options) (cache.Cache, error) {
					return &informertest.FakeInformers{Scheme: newWorkingClient(t).Scheme()}, nil
				}
			},
		},
		"failed index field": {
			shouldErr: true,
			conf:      new(rest.Config),
			opt: func(o *cluster.Options) {
				cl := fake.NewClientBuilder().Build()
				o.NewClient = func(*rest.Config, client.Options) (client.Client, error) {
					return cl, nil
				}
				o.MapperProvider = func(*rest.Config, *http.Client) (meta.RESTMapper, error) {
					return cl.RESTMapper(), nil
				}
			},
			idxs: map[IndexType]Index{
				IndexType("one"):              {Obj: &v1alpha1.Hardware{}, Field: MACAddrIndex, ExtractValue: MACAddrs},
				IndexType("duplicate of one"): {Obj: &v1alpha1.Hardware{}, Field: MACAddrIndex, ExtractValue: MACAddrs},
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			b, err := NewBackend(Backend{ClientConfig: tt.conf, APIURL: "localhost", Indexes: tt.idxs}, tt.opt)
			if tt.shouldErr && err == nil {
				t.Fatal("expected error")
			}
			if !tt.shouldErr && err != nil {
				t.Fatal(err)
			}
			if !tt.shouldErr && b == nil {
				t.Fatal("expected backend")
			}
		})
	}
}

func TestWaitForCacheSync(t *testing.T) {
	for name, synced := range map[string]bool{"synced": true, "not synced": false} {
		t.Run(name, func(t *testing.T) {
			b, err := NewBackend(Backend{ClientConfig: new(rest.Config)}, func(o *cluster.Options) {
				cl := newWorkingClient(t)
				o.NewClient = func(*rest.Config, client.Options) (client.Client, error) {
					return cl, nil
				}
				o.MapperProvider = func(*rest.Config, *http.Client) (meta.RESTMapper, error) {
					return cl.RESTMapper(), nil
				}
				o.NewCache = func(*rest.Config, cache.Options) (cache.Cache, error) {
					return &informertest.FakeInformers{Scheme: cl.Scheme(), Synced: &synced}, nil
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := b.WaitForCacheSync(context.Background()); got != synced {
				t.Errorf("WaitForCacheSync() = %v, want %v", got, synced)
			}
		})
	}
}

// With a real cache, the wait must end only when Start runs or ctx is done.
func TestWaitForCacheSyncWaitsForStart(t *testing.T) {
	newBackend := func(t *testing.T) *Backend {
		t.Helper()
		cl := newWorkingClient(t)
		// No index means no informer, so the cache syncs without an API server.
		b, err := NewBackend(Backend{ClientConfig: new(rest.Config)}, func(o *cluster.Options) {
			o.NewClient = func(*rest.Config, client.Options) (client.Client, error) {
				return cl, nil
			}
			o.MapperProvider = func(*rest.Config, *http.Client) (meta.RESTMapper, error) {
				return cl.RESTMapper(), nil
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	t.Run("started", func(t *testing.T) {
		b := newBackend(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		synced := make(chan bool, 1)
		go func() { synced <- b.WaitForCacheSync(ctx) }()
		select {
		case got := <-synced:
			t.Fatalf("WaitForCacheSync() = %v before Start, want it to wait", got)
		case <-time.After(50 * time.Millisecond):
		}

		stopped := make(chan error, 1)
		go func() { stopped <- b.Start(ctx) }()
		select {
		case got := <-synced:
			if !got {
				t.Error("WaitForCacheSync() = false after Start, want true")
			}
		case <-time.After(10 * time.Second):
			t.Error("WaitForCacheSync did not return after Start")
		}
		cancel()
		if err := <-stopped; err != nil {
			t.Errorf("Start() = %v, want nil", err)
		}
	})

	t.Run("cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if newBackend(t).WaitForCacheSync(ctx) {
			t.Error("WaitForCacheSync() = true without Start, want false")
		}
	})
}

func newWorkingClient(t *testing.T) client.WithWatch {
	t.Helper()
	ct := fake.NewClientBuilder()

	rs := runtime.NewScheme()
	if err := scheme.AddToScheme(rs); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(rs); err != nil {
		t.Fatal(err)
	}

	ct = ct.WithScheme(rs)
	ct = ct.WithRuntimeObjects(&v1alpha1.HardwareList{})
	ct = ct.WithIndex(&v1alpha1.Hardware{}, IPAddrIndex, func(client.Object) []string {
		var list []string
		return list
	})

	return ct.Build()
}
