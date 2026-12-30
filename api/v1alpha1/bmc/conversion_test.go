package bmc

import (
	"bytes"
	"os"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/tinkerbell/tinkerbell/api/internal/convert"
	bmcv2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func v1Job(name string) *Job {
	return &Job{
		TypeMeta:   metav1.TypeMeta{APIVersion: "bmc.tinkerbell.org/v1alpha1", Kind: "Job"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "tink", Labels: map[string]string{"a": "b"}},
		Spec: JobSpec{
			MachineRef: MachineRef{Name: "m-" + name, Namespace: "tink"},
			Tasks: []Action{
				{PowerAction: convert.Ptr(PowerHardOff)},
				{OneTimeBootDeviceAction: &OneTimeBootDeviceAction{Devices: []BootDevice{"pxe"}, EFIBoot: true}},
				{PowerAction: convert.Ptr(PowerOn)},
			},
		},
		Status: JobStatus{Conditions: []JobCondition{{Type: JobRunning, Status: ConditionTrue, Message: "running"}}},
	}
}

// A list converts every Job as the Job itself converts: with what the other version cannot hold kept
// in the conversion annotation, and restored from it on the way back.
func TestJobListConversion(t *testing.T) {
	list := &JobList{
		TypeMeta: metav1.TypeMeta{APIVersion: "bmc.tinkerbell.org/v1alpha1", Kind: "JobList"},
		ListMeta: metav1.ListMeta{ResourceVersion: "42", Continue: "more"},
		Items:    []Job{*v1Job("j1"), *v1Job("j2")},
	}
	hub := &bmcv2.JobList{}
	if err := apiRoundTrip(t, list).ConvertTo(hub); err != nil {
		t.Fatal(err)
	}
	if hub.ListMeta != list.ListMeta || len(hub.Items) != len(list.Items) {
		t.Fatalf("v1alpha2 list: %+v, %d items", hub.ListMeta, len(hub.Items))
	}
	for i := range list.Items {
		want := &bmcv2.Job{}
		if err := apiRoundTrip(t, &list.Items[i]).ConvertTo(want); err != nil {
			t.Fatal(err)
		}
		if d := cmp.Diff(want, &hub.Items[i]); d != "" {
			t.Errorf("item %d is not the Job converted alone (-want +got):\n%s", i, d)
		}
	}

	back := &JobList{}
	if err := back.ConvertFrom(apiRoundTrip(t, hub)); err != nil {
		t.Fatal(err)
	}
	for i := range back.Items {
		delete(back.Items[i].Annotations, convert.AnnotationV1Alpha2)
	}
	back.TypeMeta = list.TypeMeta
	if d := cmp.Diff(apiRoundTrip(t, list), apiRoundTrip(t, back), cmpOpts...); d != "" {
		t.Errorf("v1alpha1 list round trip (-want +got):\n%s", d)
	}

	if err := list.ConvertTo(&bmcv2.Job{}); err == nil {
		t.Error("a JobList converted to a Job")
	}
	if err := back.ConvertFrom(&bmcv2.Job{}); err == nil {
		t.Error("a JobList converted from a Job")
	}
}

// ConvertTo and ConvertFrom convert from a copy: the generated conversions share memory with what they
// convert, and the object a client or a cache holds must not change with the converted one.
func TestJobConversionSharesNoMemory(t *testing.T) {
	v1 := v1Job("j1")
	hub := &bmcv2.Job{}
	if err := v1.ConvertTo(hub); err != nil {
		t.Fatal(err)
	}
	hub.Labels["a"] = "changed"
	hub.Status.Conditions[0].Message = "changed"
	if d := cmp.Diff(v1Job("j1"), v1); d != "" {
		t.Errorf("changing the v1alpha2 Job changed the v1alpha1 Job (-want +got):\n%s", d)
	}

	want := hub.DeepCopy()
	back := &Job{}
	if err := back.ConvertFrom(hub); err != nil {
		t.Fatal(err)
	}
	back.Labels["a"] = "changed again"
	back.Status.Conditions[0].Message = "changed again"
	if d := cmp.Diff(want, hub); d != "" {
		t.Errorf("changing the v1alpha1 Job changed the v1alpha2 Job (-want +got):\n%s", d)
	}
}

// The generated conversions register themselves with the SchemeBuilder of the package, so a scheme
// built with AddToScheme converts between the versions. A scheme converts the fields and nothing else:
// the conversion annotation is ConvertTo's and ConvertFrom's.
func TestConversionsAreRegistered(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	got := &bmcv2.Job{}
	if err := scheme.Convert(v1Job("j1"), got, nil); err != nil {
		t.Fatal(err)
	}
	want := &bmcv2.Job{}
	if err := Convert_v1alpha1_Job_To_v1alpha2_Job(v1Job("j1"), want, nil); err != nil {
		t.Fatal(err)
	}
	if d := cmp.Diff(want, got); d != "" {
		t.Errorf("v1alpha2 Job from the scheme (-want +got):\n%s", d)
	}
	if len(got.Spec.Operations) != 3 || got.Annotations != nil {
		t.Errorf("v1alpha2 Job: %d operations, annotations %v", len(got.Spec.Operations), got.Annotations)
	}

	// v1alpha2 refers to the Hardware by name. The scope of the Job's conversion holds its namespace,
	// which the v1alpha1 reference to the Machine names.
	v2 := &bmcv2.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "j2", Namespace: "tink"},
		Spec:       bmcv2.JobSpec{HardwareRef: &bmcv2.SimpleReference{Name: "hw2"}, Operations: []bmcv2.Operation{{Power: convert.Ptr(bmcv2.PowerOperationOn)}}},
	}
	back := &Job{}
	if err := scheme.Convert(v2, back, nil); err != nil {
		t.Fatal(err)
	}
	if want := (MachineRef{Name: "hw2", Namespace: "tink"}); back.Spec.MachineRef != want {
		t.Errorf("machineRef = %+v, want %+v", back.Spec.MachineRef, want)
	}
	if len(back.Spec.Tasks) != 1 || back.Spec.Tasks[0].PowerAction == nil || *back.Spec.Tasks[0].PowerAction != PowerOn {
		t.Errorf("tasks = %+v", back.Spec.Tasks)
	}
}

// make generate-conversions runs conversion-gen with --skip-unsafe: without it, a type with the same
// memory layout in both versions converts by a pointer cast that goes by the order of the fields, not
// by their names.
func TestGeneratedConversionsUseNoUnsafe(t *testing.T) {
	src, err := os.ReadFile("zz_generated.conversion.go")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(src, []byte("unsafe")) {
		t.Error("zz_generated.conversion.go uses unsafe: it was not generated with --skip-unsafe (make generate-conversions)")
	}
}
