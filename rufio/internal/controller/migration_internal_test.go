package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"
	bmcv1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	"github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// mapperOf returns a REST mapper of an API server that serves kinds.
func mapperOf(kinds ...schema.GroupVersionKind) meta.RESTMapper {
	m := meta.NewDefaultRESTMapper(nil)
	for _, k := range kinds {
		m.Add(k, meta.RESTScopeNamespace)
	}
	return m
}

// failingMapper is the REST mapper of an API server that cannot be asked.
type failingMapper struct {
	meta.RESTMapper
	err error
}

func (f failingMapper) RESTMapping(schema.GroupKind, ...string) (*meta.RESTMapping, error) {
	return nil, f.err
}

func TestInstalledLegacyKinds(t *testing.T) {
	machine, task := bmcv1.GroupVersion.WithKind("Machine"), bmcv1.GroupVersion.WithKind("Task")
	job := bmc.GroupVersion.WithKind("Job")
	// A Task of another group, the v1alpha2 one, is not the bmc Task.
	otherTask := schema.GroupVersionKind{Group: "tinkerbell.org", Version: "v1alpha2", Kind: "Task"}

	tests := map[string]struct {
		mapper meta.RESTMapper
		want   legacyKinds
	}{
		"both":    {mapperOf(job, machine, task), legacyKinds{machines: true, tasks: true}},
		"Machine": {mapperOf(job, machine, otherTask), legacyKinds{machines: true}},
		"Task":    {mapperOf(job, task), legacyKinds{tasks: true}},
		"neither": {mapperOf(job, otherTask), legacyKinds{}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := installedLegacyKinds(tt.mapper)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("installed = %+v, want %+v", got, tt.want)
			}
		})
	}

	// Only the API server saying that a kind is not there leaves it out.
	t.Run("the API server cannot be asked", func(t *testing.T) {
		unreachable := errors.New("connection refused")
		if _, err := installedLegacyKinds(failingMapper{err: unreachable}); !errors.Is(err, unreachable) {
			t.Errorf("error = %v, want the mapper's", err)
		}
	})
}

func TestJobOfTask(t *testing.T) {
	controller := true
	owner := func(apiVersion, kind string, controller *bool) []metav1.OwnerReference {
		return []metav1.OwnerReference{{APIVersion: apiVersion, Kind: kind, Name: "job", UID: "uid", Controller: controller}}
	}
	want := []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "job"}}}

	tests := map[string]struct {
		owners []metav1.OwnerReference
		want   []reconcile.Request
	}{
		"a v1alpha1 Job controller's":          {owner(bmcv1.GroupVersion.String(), "Job", &controller), want},
		"whatever the version of the Job":      {owner(bmc.GroupVersion.String(), "Job", &controller), want},
		"no owner":                             {nil, nil},
		"owned and not controlled":             {owner(bmcv1.GroupVersion.String(), "Job", nil), nil},
		"controlled by a Job of another group": {owner(batchv1.SchemeGroupVersion.String(), "Job", &controller), nil},
		"controlled by another kind":           {owner(bmcv1.GroupVersion.String(), "Machine", &controller), nil},
		"a version that does not parse":        {owner("a/b/c", "Job", &controller), nil},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			task := &bmcv1.Task{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "job-task-0", OwnerReferences: tt.owners}}
			if diff := cmp.Diff(tt.want, jobOfTask(context.Background(), task)); diff != "" {
				t.Errorf("requests (-want +got):\n%s", diff)
			}
			var wantIndex []string
			if tt.want != nil {
				wantIndex = []string{"job"}
			}
			if diff := cmp.Diff(wantIndex, taskJobIndexFunc(task)); diff != "" {
				t.Errorf("index (-want +got):\n%s", diff)
			}
		})
	}
}

func TestOnlyDeletions(t *testing.T) {
	p := onlyDeletions()
	if !p.Delete(event.DeleteEvent{}) {
		t.Error("a deletion is not let through")
	}
	if p.Create(event.CreateEvent{}) || p.Update(event.UpdateEvent{}) || p.Generic(event.GenericEvent{}) {
		t.Error("something other than a deletion is let through")
	}
}
