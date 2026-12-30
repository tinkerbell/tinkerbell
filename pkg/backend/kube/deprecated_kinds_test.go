package kube

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	tinkerbell "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/pkg/data"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
)

// noKind is what the API server's kinds say of one that is not installed.
func noKind(gvk schema.GroupVersionKind) error {
	return &meta.NoKindMatchError{GroupKind: gvk.GroupKind(), SearchedVersions: []string{gvk.Version}}
}

// withoutKinds is a cache of a cluster where some kinds are not installed: they cannot be indexed.
type withoutKinds struct {
	*informertest.FakeInformers
	missing func(client.Object) error
}

func (w *withoutKinds) IndexField(ctx context.Context, obj client.Object, field string, extract client.IndexerFunc) error {
	if err := w.missing(obj); err != nil {
		return err
	}
	return w.FakeInformers.IndexField(ctx, obj, field, extract)
}

// backendWithout returns a Backend with all its indexes over a cluster where missing says which kinds
// are not installed, or the error of making it.
func backendWithout(t *testing.T, missing func(any) error) (*Backend, error) {
	t.Helper()
	scheme := testScheme(t)
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := missing(list); err != nil {
				return err
			}
			return c.List(ctx, list, opts...)
		},
	}).Build()
	options := func(o *cluster.Options) {
		o.NewClient = func(*rest.Config, client.Options) (client.Client, error) { return kubeClient, nil }
		o.MapperProvider = func(*rest.Config, *http.Client) (meta.RESTMapper, error) { return kubeClient.RESTMapper(), nil }
		o.NewCache = func(*rest.Config, cache.Options) (cache.Cache, error) {
			return &withoutKinds{FakeInformers: &informertest.FakeInformers{Scheme: scheme}, missing: func(obj client.Object) error { return missing(obj) }}, nil
		}
	}
	return NewBackend(Backend{ClientConfig: &rest.Config{Host: "http://127.0.0.1"}, Indexes: Indexes}, options)
}

// TestBackendWithoutTheDeprecatedKinds: the CRDs of the kinds only v1alpha1 has are removed once
// nothing of those kinds is left. The backend starts without them, and answers that there are none.
func TestBackendWithoutTheDeprecatedKinds(t *testing.T) {
	ctx := context.Background()
	b, err := backendWithout(t, func(obj any) error {
		switch obj.(type) {
		case *bmc.Machine, *bmc.MachineList:
			return noKind(bmc.GroupVersion.WithKind("Machine"))
		case *tinkerbell.WorkflowRuleSetList:
			return noKind(tinkerbell.GroupVersion.WithKind("WorkflowRuleSet"))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("NewBackend() error = %v, want a backend: the Machine index is of a kind that is gone", err)
	}

	ruleSets, err := b.ListWorkflowRuleSets(ctx, data.WorkflowFilter{})
	if err != nil || len(ruleSets) != 0 {
		t.Errorf("ListWorkflowRuleSets() = %v, %v; want none and no error", ruleSets, err)
	}
	// A Hardware that still names a Machine and holds no connection has none.
	_, err = b.BMCConnection(ctx, createdAsV1Alpha1(t, hardwareWithBMCRef("bmc1")))
	if err == nil || !strings.Contains(err.Error(), "bmc Machines are no longer served") {
		t.Errorf("BMCConnection() error = %v, want it to say that Machines are gone", err)
	}
}

// TestBackendNeedsTheKindsItIndexes: only a deprecated kind may be missing.
func TestBackendNeedsTheKindsItIndexes(t *testing.T) {
	_, err := backendWithout(t, func(obj any) error {
		if _, ok := obj.(*v1alpha2.Hardware); ok {
			return noKind(v1alpha2.GroupVersion.WithKind("Hardware"))
		}
		return nil
	})
	if err == nil || !meta.IsNoMatchError(err) {
		t.Errorf("NewBackend() error = %v, want the Hardware kind that is not installed", err)
	}
}

// TestListWorkflowRuleSetsFails: any other failure to list is an error, not an empty list.
func TestListWorkflowRuleSetsFails(t *testing.T) {
	b, err := backendWithout(t, func(obj any) error {
		if _, ok := obj.(*tinkerbell.WorkflowRuleSetList); ok {
			return context.DeadlineExceeded
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.ListWorkflowRuleSets(context.Background(), data.WorkflowFilter{}); err == nil {
		t.Error("ListWorkflowRuleSets() error = nil, want the failure")
	}
}
