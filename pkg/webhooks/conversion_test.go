package webhooks_test

import (
	"context"
	"testing"

	"github.com/google/go-cmp/cmp"
	bmcv1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	bmcv1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"github.com/tinkerbell/tinkerbell/pkg/webhooks"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/conversion"
	crconversion "sigs.k8s.io/controller-runtime/pkg/webhook/conversion"
)

// typed sets the kind of obj, which the API server sends with an object and a converter reads.
func typed[T client.Object](t *testing.T, s *runtime.Scheme, obj T) T {
	t.Helper()
	gvk, err := apiutil.GVKForObject(obj, s)
	if err != nil {
		t.Fatal(err)
	}
	obj.GetObjectKind().SetGroupVersionKind(gvk)
	return obj
}

// The converter of a kind converts as the methods of its v1alpha1 type do, both ways.
func TestConverters(t *testing.T) {
	s := scheme(t)
	ctx := context.Background()
	meta := metav1.ObjectMeta{Namespace: "default", Name: "obj"}
	on := bmcv1alpha1.PowerOn

	t.Run("Hardware", func(t *testing.T) {
		c, err := webhooks.NewHardwareConverter()(s)
		if err != nil {
			t.Fatal(err)
		}
		old := typed(t, s, &v1alpha1.Hardware{ObjectMeta: meta, Spec: v1alpha1.HardwareSpec{
			Interfaces: []v1alpha1.Interface{{DHCP: &v1alpha1.DHCP{MAC: "aa:bb:cc:dd:ee:01", Hostname: "node"}}},
		}})
		want := &v1alpha2.Hardware{}
		if err := old.DeepCopy().ConvertTo(want); err != nil {
			t.Fatal(err)
		}
		got := typed(t, s, &v1alpha2.Hardware{})
		roundTrip(ctx, t, c, old, got, want, typed(t, s, &v1alpha1.Hardware{}), typed(t, s, &v1alpha1.Hardware{}))
	})

	t.Run("Workflow", func(t *testing.T) {
		c, err := webhooks.NewWorkflowConverter()(s)
		if err != nil {
			t.Fatal(err)
		}
		old := typed(t, s, &v1alpha1.Workflow{ObjectMeta: meta, Spec: v1alpha1.WorkflowSpec{
			TemplateRef: "tmpl", HardwareRef: "hw", HardwareMap: map[string]string{"device_1": "aa:bb:cc:dd:ee:01"},
		}})
		want := &v1alpha2.Workflow{}
		if err := old.DeepCopy().ConvertTo(want); err != nil {
			t.Fatal(err)
		}
		got := typed(t, s, &v1alpha2.Workflow{})
		roundTrip(ctx, t, c, old, got, want, typed(t, s, &v1alpha1.Workflow{}), typed(t, s, &v1alpha1.Workflow{}))
	})

	t.Run("Job", func(t *testing.T) {
		c, err := webhooks.NewJobConverter()(s)
		if err != nil {
			t.Fatal(err)
		}
		old := typed(t, s, &bmcv1alpha1.Job{ObjectMeta: meta, Spec: bmcv1alpha1.JobSpec{
			MachineRef: bmcv1alpha1.MachineRef{Namespace: "default", Name: "machine"},
			Tasks:      []bmcv1alpha1.Action{{PowerAction: &on}},
		}})
		want := &bmcv1alpha2.Job{}
		if err := old.DeepCopy().ConvertTo(want); err != nil {
			t.Fatal(err)
		}
		got := typed(t, s, &bmcv1alpha2.Job{})
		roundTrip(ctx, t, c, old, got, want, typed(t, s, &bmcv1alpha1.Job{}), typed(t, s, &bmcv1alpha1.Job{}))
	})
}

// spoke is a v1alpha1 object, hub the v1alpha2 object it converts to and from.
type (
	spoke interface {
		client.Object
		conversion.Convertible
	}
	hub interface {
		client.Object
		conversion.Hub
	}
)

// roundTrip converts old to got and got to back with the converter, and compares each with what the
// methods of the v1alpha1 type give: want, and wantBack, which is empty when it is called.
func roundTrip(ctx context.Context, t *testing.T, c crconversion.Converter, old spoke, got, want hub, back, wantBack spoke) {
	t.Helper()
	if err := c.ConvertObject(ctx, old.DeepCopyObject(), got); err != nil {
		t.Fatalf("to v1alpha2: %v", err)
	}
	want.GetObjectKind().SetGroupVersionKind(got.GetObjectKind().GroupVersionKind())
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("v1alpha2 (-methods +converter):\n%s", diff)
	}
	if err := wantBack.ConvertFrom(want); err != nil {
		t.Fatal(err)
	}
	if err := c.ConvertObject(ctx, got, back); err != nil {
		t.Fatalf("to v1alpha1: %v", err)
	}
	if diff := cmp.Diff(wantBack, back); diff != "" {
		t.Errorf("v1alpha1 (-methods +converter):\n%s", diff)
	}
	// What the object said comes back, whatever the conversion keeps beside it.
	if diff := cmp.Diff(specOf(t, old), specOf(t, back)); diff != "" {
		t.Errorf("the v1alpha1 spec after the round trip (-before +after):\n%s", diff)
	}
}

func specOf(t *testing.T, obj client.Object) any {
	t.Helper()
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		t.Fatal(err)
	}
	return u["spec"]
}

// A converter is refused when the scheme has a version of the kind that it does not convert, and when
// it converts one the scheme does not have: a version cannot be added, or dropped, without it.
func TestConvertersCoverTheVersionsOfTheScheme(t *testing.T) {
	hubOnly := runtime.NewScheme()
	if err := v1alpha2.AddToScheme(hubOnly); err != nil {
		t.Fatal(err)
	}
	if err := bmcv1alpha2.AddToScheme(hubOnly); err != nil {
		t.Fatal(err)
	}
	for name, construct := range map[string]func(*runtime.Scheme) (crconversion.Converter, error){
		"Hardware": webhooks.NewHardwareConverter(),
		"Workflow": webhooks.NewWorkflowConverter(),
		"Job":      webhooks.NewJobConverter(),
	} {
		if _, err := construct(scheme(t)); err != nil {
			t.Errorf("%s, with both versions: %v", name, err)
		}
		if _, err := construct(hubOnly); err == nil {
			t.Errorf("%s: a converter for a version the scheme does not have was accepted", name)
		}
	}
}
