package crd

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	v1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// TestCleanupAgainstAnAPIServer runs the cleanup against a real API server, which decides what the
// fake clients of the other tests cannot: whether a version that is listed and not served breaks the
// objects written through it, and who may write a CRD after the cleanup did. Set KUBEBUILDER_ASSETS to
// the directory with the etcd and kube-apiserver binaries; without it the test is skipped.
func TestCleanupAgainstAnAPIServer(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set")
	}
	env := &envtest.Environment{}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("failed to start the API server: %v", err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Errorf("failed to stop the API server: %v", err)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	crds, err := clientset.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defs := crds.ApiextensionsV1().CustomResourceDefinitions()
	objects, err := client.New(cfg, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	merged, err := Merge(TinkerbellDefaults, TinkerbellV1Alpha2)
	if err != nil {
		t.Fatal(err)
	}
	// install applies the CRDs of both versions as the Helm chart does: server-side, without forcing.
	// The versions of this test need no webhook, which converts what the test does not look at.
	const installer = "installer"
	install := func(names ...string) error {
		for _, name := range names {
			if _, err := defs.Patch(ctx, name, types.ApplyPatchType, merged[name], metav1.PatchOptions{FieldManager: installer}); err != nil {
				return err
			}
		}
		return nil
	}
	established := func(names ...string) {
		t.Helper()
		if err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, time.Minute, true, func(ctx context.Context) (bool, error) {
			for _, name := range names {
				def, err := defs.Get(ctx, name, metav1.GetOptions{})
				if err != nil {
					return false, client.IgnoreNotFound(err)
				}
				if !slices.ContainsFunc(def.Status.Conditions, func(c v1.CustomResourceDefinitionCondition) bool {
					return c.Type == v1.Established && c.Status == v1.ConditionTrue
				}) {
					return false, nil
				}
			}
			return true, nil
		}); err != nil {
			t.Fatalf("the CRDs were not established: %v", err)
		}
	}
	installedCRDs := func() []string {
		t.Helper()
		list, err := defs.List(ctx, metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, def := range list.Items {
			if def.DeletionTimestamp.IsZero() {
				out = append(out, def.Name)
			}
		}
		slices.Sort(out)
		return out
	}
	versions := func(name string) []string {
		t.Helper()
		def, err := defs.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, v := range def.Spec.Versions {
			out = append(out, v.Name+when(v.Served, " served")+when(v.Storage, " stored"))
		}
		return out
	}

	if err := install(allCRDs...); err != nil {
		t.Fatalf("failed to install the CRDs: %v", err)
	}
	established(allCRDs...)

	// A Hardware that a client applied as v1alpha1, and a Template that was not replaced.
	hardware := func(version string, labels map[string]any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "tinkerbell.org/" + version,
			"kind":       "Hardware",
			"metadata":   map[string]any{"name": "machine", "namespace": "default", "labels": labels},
		}}
	}
	getHardware := func(version string) (*unstructured.Unstructured, error) {
		got := hardware(version, nil)
		return got, objects.Get(ctx, client.ObjectKeyFromObject(got), got)
	}
	const applier = client.FieldOwner("client")
	// The API server serves a CRD a moment after it says so.
	if err := wait.PollUntilContextTimeout(ctx, 200*time.Millisecond, time.Minute, true, func(ctx context.Context) (bool, error) {
		err = objects.Apply(ctx, client.ApplyConfigurationFromUnstructured(hardware("v1alpha1", map[string]any{"rack": "a"})), applier)
		return err == nil, nil
	}); err != nil {
		t.Fatalf("failed to apply a v1alpha1 Hardware: %v", err)
	}
	template := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "tinkerbell.org/v1alpha1",
		"kind":       "Template",
		"metadata":   map[string]any{"name": "not-replaced", "namespace": "default"},
		"spec":       map[string]any{"data": "version: \"0.1\""},
	}}
	if err := objects.Create(ctx, template); err != nil {
		t.Fatalf("failed to create a Template: %v", err)
	}

	cleanup, err := NewCleanup(cfg, logr.Discard())
	if err != nil {
		t.Fatal(err)
	}
	// The CRDs of this test are seconds old.
	cleanup.Grace = 0

	done, err := cleanup.Settle(ctx, time.Minute)
	if err != nil || done {
		t.Fatalf("Settle() with a Template = %t, %v; want not done", done, err)
	}
	if diff := cmp.Diff(allCRDs, installedCRDs()); diff != "" {
		t.Fatalf("CRDs while a Template is left (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(bothServed, versions("hardware.tinkerbell.org")); diff != "" {
		t.Errorf("versions of the Hardware CRD while a Template is left (-want +got):\n%s", diff)
	}

	if err := objects.Delete(ctx, template); err != nil {
		t.Fatal(err)
	}
	done, err = cleanup.Settle(ctx, time.Minute)
	if err != nil || !done {
		t.Fatalf("Settle() with nothing of v1alpha1 left = %t, %v; want done", done, err)
	}
	if diff := cmp.Diff(currentCRDs, installedCRDs()); diff != "" {
		t.Errorf("CRDs after the cleanup (-want +got):\n%s", diff)
	}
	for _, name := range sharedCRDs {
		if diff := cmp.Diff(oneServed, versions(name)); diff != "" {
			t.Errorf("versions of %s after the cleanup (-want +got):\n%s", name, diff)
		}
		def, err := defs.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range def.ManagedFields {
			if entry.Manager == cleanupFieldManager {
				t.Errorf("%s has fields that belong to the cleanup: %s", name, entry.FieldsV1)
			}
		}
	}

	// v1alpha1 is no longer served, and what was written through it is still there.
	if _, err := getHardware("v1alpha1"); !apimeta.IsNoMatchError(err) && !apierrors.IsNotFound(err) {
		t.Errorf("getting the Hardware as v1alpha1 = %v, want it not to be served", err)
	}
	got, err := getHardware("v1alpha2")
	if err != nil {
		t.Fatalf("failed to get the Hardware as v1alpha2: %v", err)
	}
	if !slices.ContainsFunc(got.GetManagedFields(), func(e metav1.ManagedFieldsEntry) bool {
		return e.Manager == string(applier) && e.APIVersion == "tinkerbell.org/v1alpha1"
	}) {
		t.Fatalf("managed fields of the Hardware = %v, want an entry the client wrote as v1alpha1", got.GetManagedFields())
	}
	// The client that applied it as v1alpha1 applies it as v1alpha2, and gives up the label it set.
	if err := objects.Apply(ctx, client.ApplyConfigurationFromUnstructured(hardware("v1alpha2", map[string]any{"row": "1"})), applier); err != nil {
		t.Fatalf("a server-side apply to a Hardware that was applied as v1alpha1 failed: %v", err)
	}
	if got, err = getHardware("v1alpha2"); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(map[string]string{"row": "1"}, got.GetLabels()); diff != "" {
		t.Errorf("labels after the apply as v1alpha2 (-want +got):\n%s", diff)
	}

	// The installer applies its CRDs again, without forcing, and they are cleaned up again.
	if err := install(allCRDs...); err != nil {
		t.Fatalf("the installer could not apply its CRDs after the cleanup: %v", err)
	}
	if diff := cmp.Diff(bothServed, versions("hardware.tinkerbell.org")); diff != "" {
		t.Errorf("versions of the Hardware CRD the installer applied again (-want +got):\n%s", diff)
	}
	established(allCRDs...)
	done, err = cleanup.Settle(ctx, time.Minute)
	if err != nil || !done {
		t.Fatalf("Settle() after the CRDs were installed again = %t, %v; want done", done, err)
	}
	if diff := cmp.Diff(currentCRDs, installedCRDs()); diff != "" {
		t.Errorf("CRDs after the second cleanup (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(oneServed, versions("hardware.tinkerbell.org")); diff != "" {
		t.Errorf("versions of the Hardware CRD after the second cleanup (-want +got):\n%s", diff)
	}
}
