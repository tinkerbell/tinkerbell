package crd

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	v1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	metadatafake "k8s.io/client-go/metadata/fake"
	ktesting "k8s.io/client-go/testing"
	k8syaml "sigs.k8s.io/yaml"
)

// cleanupCluster is a cluster with the CRDs of both API versions, as the Helm chart installs them, and
// the number of objects there are of each resource.
type cleanupCluster struct {
	crds    *fake.Clientset
	objects map[string]int
	// lists counts the lists of each resource.
	lists map[string]int
	// listErr is what a list of a resource fails with.
	listErr map[string]error
	now     time.Time
	*Cleanup
}

func newCleanupCluster(t *testing.T, change ...func(*v1.CustomResourceDefinition)) *cleanupCluster {
	t.Helper()
	merged, err := Merge(TinkerbellDefaults, TinkerbellV1Alpha2)
	if err != nil {
		t.Fatal(err)
	}
	var defs []runtime.Object
	for name, raw := range merged {
		def := &v1.CustomResourceDefinition{}
		if err := k8syaml.Unmarshal(raw, def); err != nil {
			t.Fatal(err)
		}
		def.UID = types.UID("uid-of-" + name)
		for _, c := range change {
			c(def)
		}
		defs = append(defs, def)
	}
	c := &cleanupCluster{
		crds:    fake.NewSimpleClientset(defs...),
		objects: map[string]int{},
		lists:   map[string]int{},
		listErr: map[string]error{},
		now:     time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC),
	}
	scheme := metadatafake.NewTestScheme()
	if err := metav1.AddMetaToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	objects := metadatafake.NewSimpleMetadataClient(scheme)
	objects.PrependReactor("list", "*", func(action ktesting.Action) (bool, runtime.Object, error) {
		resource := action.GetResource().Resource
		c.lists[resource]++
		if err := c.listErr[resource]; err != nil {
			return true, nil, err
		}
		return true, objectList(c.objects[resource]), nil
	})
	c.Cleanup = NewCleanupFor(c.crds, objects, logr.Discard())
	c.Now = func() time.Time { return c.now }
	return c
}

// objectList is a list of n objects as the fake metadata client takes it from a reactor.
func objectList(n int) *metav1.List {
	list := &metav1.List{}
	for range n {
		list.Items = append(list.Items, runtime.RawExtension{Object: &metav1.PartialObjectMetadata{}})
	}
	return list
}

func (c *cleanupCluster) step(t *testing.T) {
	t.Helper()
	if err := c.Step(context.Background()); err != nil {
		t.Fatalf("Step() error = %v", err)
	}
}

// installed returns the names of the CRDs of the cluster.
func (c *cleanupCluster) installed(t *testing.T) []string {
	t.Helper()
	list, err := c.crds.ApiextensionsV1().CustomResourceDefinitions().List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, def := range list.Items {
		names = append(names, def.Name)
	}
	slices.Sort(names)
	return names
}

// versions returns the versions of the CRD name as "name served stored".
func (c *cleanupCluster) versions(t *testing.T, name string) []string {
	t.Helper()
	def, err := c.crds.ApiextensionsV1().CustomResourceDefinitions().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, v := range def.Spec.Versions {
		out = append(out, v.Name+when(v.Served, " served")+when(v.Storage, " stored"))
	}
	return out
}

func when(cond bool, s string) string {
	if cond {
		return s
	}
	return ""
}

// writes returns the requests that changed a CRD, as "verb name".
func (c *cleanupCluster) writes() []string {
	var out []string
	for _, a := range c.crds.Actions() {
		switch action := a.(type) {
		case ktesting.DeleteAction:
			out = append(out, "delete "+action.GetName())
		case ktesting.UpdateAction:
			if def, ok := action.GetObject().(*v1.CustomResourceDefinition); ok {
				out = append(out, "update "+def.Name)
			}
		case ktesting.PatchAction:
			out = append(out, "patch "+action.GetName())
		}
	}
	return out
}

var (
	allCRDs     = []string{"hardware.tinkerbell.org", "jobs.bmc.tinkerbell.org", "machines.bmc.tinkerbell.org", "policies.tinkerbell.org", "tasks.bmc.tinkerbell.org", "tasks.tinkerbell.org", "templates.tinkerbell.org", "workflowrulesets.tinkerbell.org", "workflows.tinkerbell.org"}
	currentCRDs = []string{"hardware.tinkerbell.org", "jobs.bmc.tinkerbell.org", "policies.tinkerbell.org", "tasks.tinkerbell.org", "workflows.tinkerbell.org"}
	sharedCRDs  = []string{"hardware.tinkerbell.org", "jobs.bmc.tinkerbell.org", "workflows.tinkerbell.org"}
	bothServed  = []string{"v1alpha1 served", "v1alpha2 served stored"}
	oneServed   = []string{"v1alpha1", "v1alpha2 served stored"}
)

func TestDeprecatedCRDs(t *testing.T) {
	only, shared := DeprecatedCRDs()
	if diff := cmp.Diff([]string{"machines.bmc.tinkerbell.org", "tasks.bmc.tinkerbell.org", "templates.tinkerbell.org", "workflowrulesets.tinkerbell.org"}, only); diff != "" {
		t.Errorf("the CRDs of the kinds only v1alpha1 has (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(sharedCRDs, shared); diff != "" {
		t.Errorf("the CRDs of the kinds both versions have (-want +got):\n%s", diff)
	}
}

// TestCleanup: the upgrade of a cluster ends with the v1alpha2 API alone, once the objects of the
// kinds only v1alpha1 has are gone and have been for the grace period.
func TestCleanup(t *testing.T) {
	c := newCleanupCluster(t)
	c.objects["templates"], c.objects["machines"] = 2, 1

	// Objects that are not replaced yet, or cannot be, keep everything as it is.
	c.step(t)
	c.now = c.now.Add(time.Hour)
	c.step(t)
	if diff := cmp.Diff(allCRDs, c.installed(t)); diff != "" {
		t.Fatalf("CRDs while v1alpha1 objects remain (-want +got):\n%s", diff)
	}
	if got := c.writes(); len(got) != 0 {
		t.Fatalf("CRDs were written while v1alpha1 objects remain: %v", got)
	}

	// The last of them is gone: the grace period starts, however long there were objects before.
	c.objects["templates"], c.objects["machines"] = 0, 0
	c.step(t)
	c.now = c.now.Add(c.Grace - time.Second)
	c.step(t)
	if diff := cmp.Diff(allCRDs, c.installed(t)); diff != "" {
		t.Fatalf("CRDs within the grace period (-want +got):\n%s", diff)
	}
	for _, name := range sharedCRDs {
		if diff := cmp.Diff(bothServed, c.versions(t, name)); diff != "" {
			t.Errorf("versions of %s while the v1alpha1 CRDs are installed (-want +got):\n%s", name, diff)
		}
	}

	// The grace period is over: the CRDs of the kinds only v1alpha1 has are deleted, each as it was read.
	c.now = c.now.Add(time.Second)
	c.step(t)
	if diff := cmp.Diff(currentCRDs, c.installed(t)); diff != "" {
		t.Fatalf("CRDs after the grace period (-want +got):\n%s", diff)
	}
	deleted := 0
	for _, a := range c.crds.Actions() {
		if del, ok := a.(ktesting.DeleteActionImpl); ok {
			deleted++
			pre := del.DeleteOptions.Preconditions
			if pre == nil || pre.UID == nil || string(*pre.UID) != "uid-of-"+del.Name {
				t.Errorf("CRD %s was deleted with the preconditions %+v, want its UID", del.Name, pre)
			}
		}
	}
	if deleted != 4 {
		t.Errorf("%d CRDs were deleted, want 4", deleted)
	}
	for _, name := range sharedCRDs {
		if diff := cmp.Diff(bothServed, c.versions(t, name)); diff != "" {
			t.Errorf("versions of %s in the step that deletes the v1alpha1 CRDs (-want +got):\n%s", name, diff)
		}
	}

	// They are gone: v1alpha1 of the kinds both versions have is no longer served. It stays in the
	// CRD, and v1alpha2 is untouched.
	c.step(t)
	for _, name := range sharedCRDs {
		if diff := cmp.Diff(oneServed, c.versions(t, name)); diff != "" {
			t.Errorf("versions of %s once the v1alpha1 CRDs are gone (-want +got):\n%s", name, diff)
		}
	}
	for _, name := range []string{"tasks.tinkerbell.org", "policies.tinkerbell.org"} {
		if diff := cmp.Diff([]string{"v1alpha2 served stored"}, c.versions(t, name)); diff != "" {
			t.Errorf("versions of %s (-want +got):\n%s", name, diff)
		}
	}

	// Nothing is left to do, and nothing is done.
	c.crds.ClearActions()
	c.step(t)
	if got := c.writes(); len(got) != 0 {
		t.Errorf("a clean cluster was written to: %v", got)
	}
}

// TestCleanupGraceStartsAgain: an object within the grace period means the kinds are in use.
func TestCleanupGraceStartsAgain(t *testing.T) {
	c := newCleanupCluster(t)
	c.step(t)
	c.now = c.now.Add(c.Grace - time.Second)
	c.objects["tasks"] = 1
	c.step(t)
	c.objects["tasks"] = 0
	c.now = c.now.Add(time.Minute)
	c.step(t)
	if diff := cmp.Diff(allCRDs, c.installed(t)); diff != "" {
		t.Fatalf("CRDs a minute after the last object was gone (-want +got):\n%s", diff)
	}
	c.now = c.now.Add(c.Grace)
	c.step(t)
	if diff := cmp.Diff(currentCRDs, c.installed(t)); diff != "" {
		t.Errorf("CRDs a grace period after the last object was gone (-want +got):\n%s", diff)
	}
}

// TestCleanupLooksAgainBeforeItDeletes: deleting a CRD deletes its objects, so an object that was
// created since the CRDs were looked at keeps all of them.
func TestCleanupLooksAgainBeforeItDeletes(t *testing.T) {
	c := newCleanupCluster(t)
	c.step(t)
	c.now = c.now.Add(c.Grace)
	// The next list of Machines is the first of the step, and the one after it finds an object.
	seen := c.lists["machines"]
	c.objects["machines"] = 0
	objects := metadatafake.NewSimpleMetadataClient(metadatafake.NewTestScheme())
	objects.PrependReactor("list", "*", func(action ktesting.Action) (bool, runtime.Object, error) {
		resource := action.GetResource().Resource
		c.lists[resource]++
		n := 0
		if resource == "machines" && c.lists[resource] > seen+1 {
			n = 1
		}
		return true, objectList(n), nil
	})
	c.Cleanup.objects = objects

	c.step(t)
	if diff := cmp.Diff(allCRDs, c.installed(t)); diff != "" {
		t.Fatalf("CRDs when a Machine was created while they were being deleted (-want +got):\n%s", diff)
	}
	// And the grace period starts again.
	c.step(t)
	if diff := cmp.Diff(allCRDs, c.installed(t)); diff != "" {
		t.Errorf("CRDs in the step after (-want +got):\n%s", diff)
	}
}

// TestCleanupOfCRDsItDoesNotTouch: what is not as the chart installs it is left as it is.
func TestCleanupOfCRDsItDoesNotTouch(t *testing.T) {
	t.Run("a CRD of a kind only v1alpha1 has that is not served", func(t *testing.T) {
		c := newCleanupCluster(t, func(def *v1.CustomResourceDefinition) {
			if def.Name == "templates.tinkerbell.org" {
				def.Spec.Versions[0].Served = false
			}
		})
		// What it stores cannot be listed, so it is not deleted. Nothing can be written to it, so the
		// rest is not held back by it.
		c.objects["templates"] = 3
		c.step(t)
		c.now = c.now.Add(c.Grace)
		c.step(t)
		c.step(t)
		if diff := cmp.Diff(append(slices.Clone(currentCRDs), "templates.tinkerbell.org"), c.installed(t), cmpSorted); diff != "" {
			t.Errorf("CRDs (-want +got):\n%s", diff)
		}
		if c.lists["templates"] != 0 {
			t.Errorf("Templates were listed %d times through a version that is not served", c.lists["templates"])
		}
		if diff := cmp.Diff(oneServed, c.versions(t, "workflows.tinkerbell.org")); diff != "" {
			t.Errorf("versions of the Workflow CRD (-want +got):\n%s", diff)
		}
	})

	t.Run("a CRD the API server does not serve yet", func(t *testing.T) {
		// A CRD is there a moment before its resource is: it has no object, and is no error.
		c := newCleanupCluster(t)
		c.listErr["templates"] = apierrors.NewNotFound(schema.GroupResource{Group: "tinkerbell.org", Resource: "templates"}, "")
		c.step(t)
		if c.lists["templates"] == 0 {
			t.Fatal("Templates were not listed")
		}
		c.now = c.now.Add(c.Grace)
		c.step(t)
		if diff := cmp.Diff(currentCRDs, c.installed(t)); diff != "" {
			t.Errorf("CRDs (-want +got):\n%s", diff)
		}
	})

	t.Run("a kind that cannot be listed", func(t *testing.T) {
		// Not knowing whether a kind has objects is no reason to delete its CRD.
		c := newCleanupCluster(t)
		c.listErr["templates"] = apierrors.NewServiceUnavailable("the API server is busy")
		if err := c.Step(context.Background()); err == nil {
			t.Fatal("Step() = nil, want the error of the list")
		}
		c.now = c.now.Add(c.Grace)
		if err := c.Step(context.Background()); err == nil {
			t.Fatal("Step() = nil after the grace period, want the error of the list")
		}
		if diff := cmp.Diff(allCRDs, c.installed(t)); diff != "" {
			t.Errorf("CRDs (-want +got):\n%s", diff)
		}
	})

	t.Run("a CRD that is being deleted", func(t *testing.T) {
		deleting := metav1.NewTime(time.Date(2026, 12, 30, 11, 0, 0, 0, time.UTC))
		c := newCleanupCluster(t, func(def *v1.CustomResourceDefinition) {
			if def.Name == "tasks.bmc.tinkerbell.org" {
				def.DeletionTimestamp, def.Finalizers = &deleting, []string{"customresourcecleanup.apiextensions.k8s.io"}
			}
		})
		c.step(t)
		c.now = c.now.Add(c.Grace)
		c.step(t)
		c.step(t)
		// The other three are deleted, and v1alpha1 is served until the last of the four is gone.
		if diff := cmp.Diff(append(slices.Clone(currentCRDs), "tasks.bmc.tinkerbell.org"), c.installed(t), cmpSorted); diff != "" {
			t.Errorf("CRDs (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff(bothServed, c.versions(t, "jobs.bmc.tinkerbell.org")); diff != "" {
			t.Errorf("versions of the Job CRD while a v1alpha1 CRD is being deleted (-want +got):\n%s", diff)
		}
	})

	t.Run("a CRD that has v1alpha1 alone, or stores it", func(t *testing.T) {
		c := newCleanupCluster(t, func(def *v1.CustomResourceDefinition) {
			switch def.Name {
			case "hardware.tinkerbell.org":
				// An install of before v1alpha2.
				def.Spec.Versions = def.Spec.Versions[:1]
				def.Spec.Versions[0].Storage = true
			case "workflows.tinkerbell.org":
				def.Spec.Versions[0].Storage, def.Spec.Versions[1].Storage = true, false
			}
		})
		c.step(t)
		c.now = c.now.Add(c.Grace)
		c.step(t)
		c.step(t)
		if diff := cmp.Diff([]string{"v1alpha1 served stored"}, c.versions(t, "hardware.tinkerbell.org")); diff != "" {
			t.Errorf("versions of a CRD that has v1alpha1 alone (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff([]string{"v1alpha1 served stored", "v1alpha2 served"}, c.versions(t, "workflows.tinkerbell.org")); diff != "" {
			t.Errorf("versions of a CRD that stores v1alpha1 (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff(oneServed, c.versions(t, "jobs.bmc.tinkerbell.org")); diff != "" {
			t.Errorf("versions of the Job CRD (-want +got):\n%s", diff)
		}
	})

	t.Run("a cluster that has v1alpha2 alone", func(t *testing.T) {
		c := newCleanupCluster(t)
		ctx := context.Background()
		only, _ := DeprecatedCRDs()
		for _, name := range only {
			if err := c.crds.ApiextensionsV1().CustomResourceDefinitions().Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		// There is no grace period for what has nothing to delete.
		c.crds.ClearActions()
		c.step(t)
		if diff := cmp.Diff([]string{"update hardware.tinkerbell.org", "update jobs.bmc.tinkerbell.org", "update workflows.tinkerbell.org"}, c.writes()); diff != "" {
			t.Errorf("writes (-want +got):\n%s", diff)
		}
	})
}

var cmpSorted = cmp.Transformer("sorted", func(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	return out
})

// TestCleanupGivesUpWhatItWrote: the versions of a CRD belong to whoever installs it. The cleanup's
// write makes them its own, which has the installer's next server-side apply refused, so it gives
// them up.
func TestCleanupGivesUpWhatItWrote(t *testing.T) {
	c := newCleanupCluster(t, func(def *v1.CustomResourceDefinition) {
		def.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "helm", Operation: metav1.ManagedFieldsOperationApply}}
		if def.Name == "jobs.bmc.tinkerbell.org" {
			// Nobody else wrote this one.
			def.ManagedFields = nil
		}
	})
	only, _ := DeprecatedCRDs()
	for _, name := range only {
		if err := c.crds.ApiextensionsV1().CustomResourceDefinitions().Delete(context.Background(), name, metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	// As the API server does, record the field manager of an update, and give the CRD a new resource version.
	c.crds.PrependReactor("update", "customresourcedefinitions", func(action ktesting.Action) (bool, runtime.Object, error) {
		update, ok := action.(ktesting.UpdateActionImpl)
		if !ok {
			return false, nil, nil
		}
		def, ok := update.GetObject().(*v1.CustomResourceDefinition)
		if !ok || update.UpdateOptions.FieldManager == "" {
			return false, nil, errors.New("an update without a field manager")
		}
		def.ManagedFields = append(def.ManagedFields, metav1.ManagedFieldsEntry{Manager: update.UpdateOptions.FieldManager, Operation: metav1.ManagedFieldsOperationUpdate})
		def.ResourceVersion = "after-the-update"
		return false, nil, nil
	})
	c.crds.ClearActions()

	c.step(t)

	patches := map[string]string{}
	for _, a := range c.crds.Actions() {
		if patch, ok := a.(ktesting.PatchActionImpl); ok {
			if patch.GetPatchType() != types.MergePatchType {
				t.Errorf("patch of %s is a %s", patch.GetName(), patch.GetPatchType())
			}
			var body struct {
				Metadata struct {
					ResourceVersion string                      `json:"resourceVersion"`
					ManagedFields   []metav1.ManagedFieldsEntry `json:"managedFields"`
				} `json:"metadata"`
			}
			if err := json.Unmarshal(patch.GetPatch(), &body); err != nil {
				t.Fatal(err)
			}
			// The list replaces the one the CRD has: an entry written since must not be lost to it.
			if body.Metadata.ResourceVersion != "after-the-update" {
				t.Errorf("patch of %s is for resource version %q, want the one the CRD has since the cleanup wrote it", patch.GetName(), body.Metadata.ResourceVersion)
			}
			managers := ""
			for _, e := range body.Metadata.ManagedFields {
				managers += "[" + e.Manager + "]"
			}
			patches[patch.GetName()] = managers
		}
	}
	// One entry without a manager is how a list that is to be empty is written.
	want := map[string]string{"hardware.tinkerbell.org": "[helm]", "workflows.tinkerbell.org": "[helm]", "jobs.bmc.tinkerbell.org": "[]"}
	if diff := cmp.Diff(want, patches); diff != "" {
		t.Errorf("the managed fields the CRDs are left with (-want +got):\n%s", diff)
	}

	// A CRD that still has the entry, because giving it up failed, loses it in a later step.
	c.crds.ClearActions()
	c.step(t)
	if got := c.writes(); len(got) != 0 {
		t.Errorf("writes of a step with nothing to give up: %v", got)
	}
}

// TestCleanupTriesAgain: a CRD that changed while it was written is written in a later step.
func TestCleanupTriesAgain(t *testing.T) {
	c := newCleanupCluster(t)
	conflict := true
	c.crds.PrependReactor("update", "customresourcedefinitions", func(ktesting.Action) (bool, runtime.Object, error) {
		if conflict {
			return true, nil, apierrors.NewConflict(schema.GroupResource{Group: "apiextensions.k8s.io", Resource: "customresourcedefinitions"}, "any", errors.New("changed"))
		}
		return false, nil, nil
	})
	c.step(t)
	c.now = c.now.Add(c.Grace)
	c.step(t)
	c.step(t)
	if diff := cmp.Diff(bothServed, c.versions(t, "hardware.tinkerbell.org")); diff != "" {
		t.Fatalf("versions of a CRD that could not be written (-want +got):\n%s", diff)
	}
	conflict = false
	c.step(t)
	if diff := cmp.Diff(oneServed, c.versions(t, "hardware.tinkerbell.org")); diff != "" {
		t.Errorf("versions in the step after (-want +got):\n%s", diff)
	}
}

func TestCleanupRun(t *testing.T) {
	t.Run("stops when it is not permitted to read CRDs", func(t *testing.T) {
		c := newCleanupCluster(t)
		c.crds.PrependReactor("get", "customresourcedefinitions", func(ktesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "apiextensions.k8s.io", Resource: "customresourcedefinitions"}, "any", errors.New("a namespaced credential"))
		})
		done := make(chan error, 1)
		go func() { done <- c.Run(context.Background()) }()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run() error = %v, want none", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("Run() goes on although it is not permitted to read CRDs")
		}
	})

	t.Run("goes on after an error, until the context is done", func(t *testing.T) {
		c := newCleanupCluster(t)
		c.Interval, c.Grace = time.Millisecond, 0
		failures := 2
		c.crds.PrependReactor("get", "customresourcedefinitions", func(ktesting.Action) (bool, runtime.Object, error) {
			if failures > 0 {
				failures--
				return true, nil, apierrors.NewInternalError(errors.New("the API server is restarting"))
			}
			return false, nil, nil
		})
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- c.Run(ctx) }()
		deadline := time.Now().Add(10 * time.Second)
		for !slices.Equal(c.versionsOrNil("hardware.tinkerbell.org"), oneServed) {
			if time.Now().After(deadline) {
				t.Fatal("the cleanup did not happen")
			}
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run() error = %v, want none", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("Run() goes on after its context is done")
		}
	})
}

func (c *cleanupCluster) versionsOrNil(name string) []string {
	def, err := c.crds.ApiextensionsV1().CustomResourceDefinitions().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		return nil
	}
	var out []string
	for _, v := range def.Spec.Versions {
		out = append(out, v.Name+when(v.Served, " served")+when(v.Storage, " stored"))
	}
	return out
}

// TestCleanupSettle: what has no object when Tinkerbell starts, and was not installed a moment ago, is
// not in use, and is cleaned up at once, before Tinkerbell decides which kinds it has controllers for.
func TestCleanupSettle(t *testing.T) {
	ctx := context.Background()

	t.Run("a cluster with nothing of v1alpha1 left", func(t *testing.T) {
		c := newCleanupCluster(t)
		done, err := c.Settle(ctx, 10*time.Second)
		if err != nil || !done {
			t.Fatalf("Settle() = %t, %v; want done", done, err)
		}
		if diff := cmp.Diff(currentCRDs, c.installed(t)); diff != "" {
			t.Errorf("CRDs (-want +got):\n%s", diff)
		}
		for _, name := range sharedCRDs {
			if diff := cmp.Diff(oneServed, c.versions(t, name)); diff != "" {
				t.Errorf("versions of %s (-want +got):\n%s", name, diff)
			}
		}
	})

	t.Run("a cluster with v1alpha1 objects", func(t *testing.T) {
		c := newCleanupCluster(t)
		c.objects["workflowrulesets"] = 1
		done, err := c.Settle(ctx, 10*time.Second)
		if err != nil || done {
			t.Fatalf("Settle() = %t, %v; want not done", done, err)
		}
		if got := c.writes(); len(got) != 0 {
			t.Errorf("CRDs were written: %v", got)
		}
		// The grace period is for the cleanup while Tinkerbell runs, and is not used up by the start.
		c.objects["workflowrulesets"] = 0
		c.step(t)
		if diff := cmp.Diff(allCRDs, c.installed(t)); diff != "" {
			t.Errorf("CRDs in the first step after the last object is gone (-want +got):\n%s", diff)
		}
	})

	t.Run("CRDs that were installed a moment ago", func(t *testing.T) {
		// Whoever installed them may be about to create objects: one new CRD keeps all four.
		var c *cleanupCluster
		installed := time.Date(2026, 12, 30, 11, 58, 1, 0, time.UTC) // A second less than the grace period ago.
		c = newCleanupCluster(t, func(def *v1.CustomResourceDefinition) {
			if def.Name == "tasks.bmc.tinkerbell.org" {
				def.CreationTimestamp = metav1.NewTime(installed)
			}
		})
		done, err := c.Settle(ctx, 10*time.Second)
		if err != nil || done {
			t.Fatalf("Settle() = %t, %v; want not done", done, err)
		}
		if got := c.writes(); len(got) != 0 {
			t.Errorf("CRDs were written: %v", got)
		}
		// They are deleted when they have had no object for the grace period while Tinkerbell runs.
		c.now = c.now.Add(c.Grace - time.Second)
		c.step(t)
		if diff := cmp.Diff(allCRDs, c.installed(t)); diff != "" {
			t.Errorf("CRDs before the grace period is over (-want +got):\n%s", diff)
		}
		c.now = c.now.Add(time.Second)
		c.step(t)
		if diff := cmp.Diff(currentCRDs, c.installed(t)); diff != "" {
			t.Errorf("CRDs after the grace period (-want +got):\n%s", diff)
		}
	})

	t.Run("CRDs that were installed the grace period ago", func(t *testing.T) {
		c := newCleanupCluster(t, func(def *v1.CustomResourceDefinition) {
			def.CreationTimestamp = metav1.NewTime(time.Date(2026, 12, 30, 11, 58, 0, 0, time.UTC))
		})
		done, err := c.Settle(ctx, 10*time.Second)
		if err != nil || !done {
			t.Fatalf("Settle() = %t, %v; want done", done, err)
		}
		if diff := cmp.Diff(currentCRDs, c.installed(t)); diff != "" {
			t.Errorf("CRDs (-want +got):\n%s", diff)
		}
	})

	t.Run("CRDs that take their time to be gone", func(t *testing.T) {
		c := newCleanupCluster(t)
		// The API server deletes a CRD once the objects of it are: until then it is being deleted.
		deletes := 0
		c.crds.PrependReactor("delete", "customresourcedefinitions", func(action ktesting.Action) (bool, runtime.Object, error) {
			del, ok := action.(ktesting.DeleteAction)
			if !ok {
				return false, nil, nil
			}
			deletes++
			defs := c.crds.Tracker()
			obj, err := defs.Get(v1.SchemeGroupVersion.WithResource("customresourcedefinitions"), "", del.GetName())
			if err != nil {
				return true, nil, err
			}
			def, ok := obj.(*v1.CustomResourceDefinition)
			if !ok {
				return true, nil, errors.New("not a CRD")
			}
			now := metav1.Now()
			def.DeletionTimestamp = &now
			return true, nil, defs.Update(v1.SchemeGroupVersion.WithResource("customresourcedefinitions"), def, "")
		})
		done, err := c.Settle(ctx, 600*time.Millisecond)
		if err != nil || done {
			t.Fatalf("Settle() = %t, %v; want not done: the CRDs are still there", done, err)
		}
		if deletes != 4 {
			t.Errorf("%d CRDs were deleted, want each of the 4 once", deletes)
		}
		if diff := cmp.Diff(bothServed, c.versions(t, "hardware.tinkerbell.org")); diff != "" {
			t.Errorf("versions of the Hardware CRD while the v1alpha1 CRDs are being deleted (-want +got):\n%s", diff)
		}
	})

	t.Run("a credential that may not read CRDs", func(t *testing.T) {
		c := newCleanupCluster(t)
		c.crds.PrependReactor("get", "customresourcedefinitions", func(ktesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "apiextensions.k8s.io", Resource: "customresourcedefinitions"}, "any", errors.New("a namespaced credential"))
		})
		if done, err := c.Settle(ctx, 10*time.Second); !apierrors.IsForbidden(err) || done {
			t.Errorf("Settle() = %t, %v; want the error that says it is not permitted", done, err)
		}
	})
}

// TestMigrateWithCleanup: Tinkerbell does not install again what its cleanup deleted.
func TestMigrateWithCleanup(t *testing.T) {
	ctx := context.Background()
	merged, err := Merge(TinkerbellDefaults, TinkerbellV1Alpha2)
	if err != nil {
		t.Fatal(err)
	}
	only, _ := DeprecatedCRDs()

	for name, tt := range map[string]struct {
		installed []string
		cleanup   bool
		want      []string
	}{
		"a new cluster":                    {cleanup: true, want: currentCRDs},
		"a new cluster, without a cleanup": {want: allCRDs},
		"a cluster that has two of them":   {cleanup: true, installed: only[:2], want: append(slices.Clone(currentCRDs), only[:2]...)},
	} {
		t.Run(name, func(t *testing.T) {
			client := fake.NewSimpleClientset()
			for _, crdName := range tt.installed {
				def := &v1.CustomResourceDefinition{}
				if err := k8syaml.Unmarshal(merged[crdName], def); err != nil {
					t.Fatal(err)
				}
				if _, err := client.ApiextensionsV1().CustomResourceDefinitions().Create(ctx, def, metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			tb := Tinkerbell{CRDs: merged, Client: client, cleanup: tt.cleanup}
			crds := tb.CRDs
			if tt.cleanup {
				if crds, err = tb.withoutRemoved(ctx); err != nil {
					t.Fatal(err)
				}
			}
			var got []string
			for crdName := range crds {
				got = append(got, crdName)
			}
			if diff := cmp.Diff(tt.want, got, cmpSorted); diff != "" {
				t.Errorf("the CRDs Tinkerbell installs (-want +got):\n%s", diff)
			}
			if len(tb.CRDs) != len(allCRDs) {
				t.Errorf("the CRDs it was given were changed: %d are left", len(tb.CRDs))
			}
		})
	}

	// The whole of it, in a new cluster: what MigrateAndReady creates.
	for name, tt := range map[string]struct {
		opts []ConfigOption
		want []string
	}{
		"with the option":    {opts: []ConfigOption{WithCleanup()}, want: currentCRDs},
		"without the option": {want: allCRDs},
	} {
		t.Run("MigrateAndReady "+name, func(t *testing.T) {
			client := fake.NewSimpleClientset()
			// The fake API server does not establish a CRD.
			client.PrependReactor("create", "customresourcedefinitions", func(action ktesting.Action) (bool, runtime.Object, error) {
				create, ok := action.(ktesting.CreateAction)
				if !ok {
					return false, nil, nil
				}
				def, ok := create.GetObject().(*v1.CustomResourceDefinition)
				if !ok {
					return false, nil, nil
				}
				def.Status.Conditions = []v1.CustomResourceDefinitionCondition{
					{Type: v1.Established, Status: v1.ConditionTrue},
					{Type: v1.NamesAccepted, Status: v1.ConditionTrue},
				}
				return false, nil, nil
			})
			tb, err := NewTinkerbell(append(tt.opts, func(t *Tinkerbell) { t.Client = client })...)
			if err != nil {
				t.Fatal(err)
			}
			if err := tb.MigrateAndReady(ctx); err != nil {
				t.Fatalf("MigrateAndReady() error = %v", err)
			}
			list, err := client.ApiextensionsV1().CustomResourceDefinitions().List(ctx, metav1.ListOptions{})
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, def := range list.Items {
				got = append(got, def.Name)
			}
			if diff := cmp.Diff(tt.want, got, cmpSorted); diff != "" {
				t.Errorf("the CRDs Tinkerbell installed (-want +got):\n%s", diff)
			}
		})
	}
}
