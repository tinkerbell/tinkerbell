package tinkerbell

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/tinkerbell/tinkerbell/api/internal/convert"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/randfill"
)

// jsonCopy decodes into out what in encodes to, and fails on a field out does not have: it is the
// conversion of a type that is the same in both versions.
func jsonCopy(t *testing.T, in, out any) {
	t.Helper()
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		t.Fatal(err)
	}
}

// The attributes are the largest part of what conversion-gen generates. The two versions differ in the
// names of three types (NetworkInterface, BMC and TPM are Attribute... in v1alpha2), whose conversions
// are hand-written, and in whether the counts are signed. The conversion pairs the fields by their Go
// names, and the API by their JSON names: converting must give what encoding one version and decoding
// the other gives.
func TestAttributesConversionMatchesJSON(t *testing.T) {
	f := randfill.New().NilChance(0.3).NumElements(0, 3).Funcs(
		func(tm *metav1.Time, c randfill.Continue) { *tm = metav1.Unix(c.Int63n(1<<31), 0) },
		// The counts both versions can hold: v1alpha1's are unsigned, v1alpha2's are signed.
		func(n *uint32, c randfill.Continue) { *n = uint32(c.Int31()) },
		func(n *int32, c randfill.Continue) { *n = c.Int31() },
	)
	for range 300 {
		v1 := &HardwareAttributes{}
		f.Fill(v1)
		v1 = apiRoundTrip(t, v1)
		gotV2 := &v1alpha2.HardwareAttributes{}
		if err := Convert_v1alpha1_HardwareAttributes_To_v1alpha2_HardwareAttributes(v1, gotV2, nil); err != nil {
			t.Fatal(err)
		}
		wantV2 := &v1alpha2.HardwareAttributes{}
		jsonCopy(t, v1, wantV2)
		if d := cmp.Diff(wantV2, gotV2, cmpOpts...); d != "" {
			t.Fatalf("v1alpha1 attributes converted to v1alpha2 (-want +got):\n%s", d)
		}

		v2 := &v1alpha2.HardwareAttributes{}
		f.Fill(v2)
		v2 = apiRoundTrip(t, v2)
		gotV1 := &HardwareAttributes{}
		if err := Convert_v1alpha2_HardwareAttributes_To_v1alpha1_HardwareAttributes(v2, gotV1, nil); err != nil {
			t.Fatal(err)
		}
		wantV1 := &HardwareAttributes{}
		jsonCopy(t, v2, wantV1)
		if d := cmp.Diff(wantV1, gotV1, cmpOpts...); d != "" {
			t.Fatalf("v1alpha2 attributes converted to v1alpha1 (-want +got):\n%s", d)
		}
	}
}

// conversion-gen converts a type by casting a pointer to it when the two versions have the same memory
// layout, and it compares the layouts by the types of the fields in their order, not by their names:
// the three strings of v1alpha1's ipxe (url, contents, binary) would land in v1alpha2's (binary,
// script, url) in the wrong fields. make generate-conversions runs it with --skip-unsafe, which
// converts every field by its name.
func TestGeneratedConversionsUseNoUnsafe(t *testing.T) {
	src, err := os.ReadFile("zz_generated.conversion.go")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(src, []byte("unsafe")) {
		t.Error("zz_generated.conversion.go uses unsafe: it was not generated with --skip-unsafe (make generate-conversions)")
	}

	got := &IPXE{}
	in := &v1alpha2.IPXE{Binary: "ipxe.efi", Script: "#!ipxe\nboot", URL: "http://boot.example.com/auto.ipxe"}
	if err := Convert_v1alpha2_IPXE_To_v1alpha1_IPXE(in, got, nil); err != nil {
		t.Fatal(err)
	}
	if want := (&IPXE{URL: "http://boot.example.com/auto.ipxe", Contents: "#!ipxe\nboot", Binary: "ipxe.efi"}); *got != *want {
		t.Errorf("v1alpha1 ipxe = %+v, want %+v", got, want)
	}
}

// The generated conversions register themselves with the SchemeBuilder of the package, so a scheme
// built with AddToScheme converts between the versions, and the hand-written conversions conversion-gen
// found by their names are registered with them. A scheme converts the fields and nothing else: the
// conversion annotation is ConvertTo's and ConvertFrom's.
func TestConversionsAreRegistered(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	v1 := v1Hardware()
	v1.Spec.References["far"] = Reference{Name: "c", Namespace: "other", Resource: "configmaps", Version: "v1"}
	hub := &v1alpha2.Hardware{}
	if err := scheme.Convert(v1, hub, nil); err != nil {
		t.Fatal(err)
	}
	wantHub := &v1alpha2.Hardware{}
	if err := Convert_v1alpha1_Hardware_To_v1alpha2_Hardware(v1, wantHub, nil); err != nil {
		t.Fatal(err)
	}
	if d := cmp.Diff(wantHub, hub); d != "" {
		t.Errorf("v1alpha2 Hardware from the scheme (-want +got):\n%s", d)
	}
	if hub.Spec.Agent == nil || hub.Spec.Agent.ID != v1.Spec.AgentID || len(hub.Spec.NetworkInterfaces) != 2 || hub.Annotations != nil {
		t.Errorf("v1alpha2 Hardware: %+v, annotations %v", hub.Spec, hub.Annotations)
	}
	// The scope of the Hardware's conversion holds its namespace, also over the scheme's own scope: the
	// reference to another namespace, which v1alpha2 cannot name, is left out.
	if _, kept := hub.Spec.References["cfg"]; !kept || len(hub.Spec.References) != 1 {
		t.Errorf("references = %+v, want cfg alone", hub.Spec.References)
	}

	spoke := &Hardware{}
	if err := scheme.Convert(v2Hardware(), spoke, nil); err != nil {
		t.Fatal(err)
	}
	wantSpoke := &Hardware{}
	if err := Convert_v1alpha2_Hardware_To_v1alpha1_Hardware(v2Hardware(), wantSpoke, nil); err != nil {
		t.Fatal(err)
	}
	if d := cmp.Diff(wantSpoke, spoke); d != "" {
		t.Errorf("v1alpha1 Hardware from the scheme (-want +got):\n%s", d)
	}
	if spoke.Spec.AgentID != "52:54:00:00:00:10" || len(spoke.Spec.Interfaces) != 1 {
		t.Errorf("v1alpha1 Hardware: %+v", spoke.Spec)
	}

	wf := &v1alpha2.Workflow{}
	if err := scheme.Convert(v1Workflow(), wf, nil); err != nil {
		t.Fatal(err)
	}
	wantWf := &v1alpha2.Workflow{}
	if err := Convert_v1alpha1_Workflow_To_v1alpha2_Workflow(v1Workflow(), wantWf, nil); err != nil {
		t.Fatal(err)
	}
	if d := cmp.Diff(wantWf, wf); d != "" {
		t.Errorf("v1alpha2 Workflow from the scheme (-want +got):\n%s", d)
	}
	if len(wf.Spec.Tasks) != 1 || len(wf.Status.Tasks) != 1 {
		t.Errorf("v1alpha2 Workflow: %d tasks, %d in the status", len(wf.Spec.Tasks), len(wf.Status.Tasks))
	}

	// A part converts alone as well.
	ipxe := &IPXE{}
	if err := scheme.Convert(&v1alpha2.IPXE{Script: "#!ipxe\nboot"}, ipxe, nil); err != nil {
		t.Fatal(err)
	}
	if ipxe.Contents != "#!ipxe\nboot" {
		t.Errorf("v1alpha1 ipxe from the scheme = %+v", ipxe)
	}
}

// A list converts every object as the object itself converts: with what the other version cannot hold
// kept in the conversion annotation, and restored from it on the way back.
func TestHardwareListConversion(t *testing.T) {
	second := v1Hardware()
	second.Name = "hw2"
	list := &HardwareList{
		TypeMeta: metav1.TypeMeta{APIVersion: "tinkerbell.org/v1alpha1", Kind: "HardwareList"},
		ListMeta: metav1.ListMeta{ResourceVersion: "42", Continue: "more"},
		Items:    []Hardware{*v1Hardware(), *second},
	}
	hub := &v1alpha2.HardwareList{}
	if err := apiRoundTrip(t, list).ConvertTo(hub); err != nil {
		t.Fatal(err)
	}
	if hub.ListMeta != list.ListMeta || len(hub.Items) != len(list.Items) {
		t.Fatalf("v1alpha2 list: %+v, %d items", hub.ListMeta, len(hub.Items))
	}
	for i := range list.Items {
		if d := cmp.Diff(toV2(t, &list.Items[i]), apiRoundTrip(t, &hub.Items[i]), cmpOpts...); d != "" {
			t.Errorf("item %d is not the Hardware converted alone (-want +got):\n%s", i, d)
		}
	}

	back := &HardwareList{}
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

	if err := list.ConvertTo(&v1alpha2.Hardware{}); err == nil {
		t.Error("a HardwareList converted to a Hardware")
	}
	if err := back.ConvertFrom(&v1alpha2.Hardware{}); err == nil {
		t.Error("a HardwareList converted from a Hardware")
	}
}

func TestWorkflowListConversion(t *testing.T) {
	second := v1Workflow()
	second.Name = "wf2"
	list := &WorkflowList{
		TypeMeta: metav1.TypeMeta{APIVersion: "tinkerbell.org/v1alpha1", Kind: "WorkflowList"},
		ListMeta: metav1.ListMeta{ResourceVersion: "42"},
		Items:    []Workflow{*v1Workflow(), *second},
	}
	hub := &v1alpha2.WorkflowList{}
	if err := apiRoundTrip(t, list).ConvertTo(hub); err != nil {
		t.Fatal(err)
	}
	if hub.ListMeta != list.ListMeta || len(hub.Items) != len(list.Items) {
		t.Fatalf("v1alpha2 list: %+v, %d items", hub.ListMeta, len(hub.Items))
	}
	for i := range list.Items {
		if d := cmp.Diff(wfToV2(t, &list.Items[i]), apiRoundTrip(t, &hub.Items[i]), cmpOpts...); d != "" {
			t.Errorf("item %d is not the Workflow converted alone (-want +got):\n%s", i, d)
		}
	}

	back := &WorkflowList{}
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

	if err := list.ConvertTo(&v1alpha2.Workflow{}); err == nil {
		t.Error("a WorkflowList converted to a Workflow")
	}
	if err := back.ConvertFrom(&v1alpha2.Workflow{}); err == nil {
		t.Error("a WorkflowList converted from a Workflow")
	}
}

// ConvertTo and ConvertFrom convert from a copy: the generated conversions share memory with what they
// convert, and the object a client or a cache holds must not change with the converted one.
func TestConversionSharesNoMemory(t *testing.T) {
	v1 := v1Hardware()
	hub := &v1alpha2.Hardware{}
	if err := v1.ConvertTo(hub); err != nil {
		t.Fatal(err)
	}
	hub.Labels["a"] = "changed"
	hub.Spec.References["cfg"] = v1alpha2.Reference{Name: "changed"}
	hub.Status.Attributes.InBand.BlockDevices[0].Name = "changed"
	if d := cmp.Diff(v1Hardware(), v1); d != "" {
		t.Errorf("changing the v1alpha2 Hardware changed the v1alpha1 Hardware (-want +got):\n%s", d)
	}

	want := hub.DeepCopy()
	back := &Hardware{}
	if err := back.ConvertFrom(hub); err != nil {
		t.Fatal(err)
	}
	back.Labels["a"] = "changed again"
	back.Spec.References["cfg"] = Reference{Name: "changed again"}
	back.Status.Attributes.InBand.BlockDevices[0].Name = "changed again"
	if d := cmp.Diff(want, hub); d != "" {
		t.Errorf("changing the v1alpha1 Hardware changed the v1alpha2 Hardware (-want +got):\n%s", d)
	}

	wf := v1Workflow()
	wf.Labels = map[string]string{"a": "b"}
	wfHub := &v1alpha2.Workflow{}
	if err := wf.ConvertTo(wfHub); err != nil {
		t.Fatal(err)
	}
	wfHub.Labels["a"] = "changed"
	wfHub.Spec.Vars["device_1"] = "changed"
	wantWf := v1Workflow()
	wantWf.Labels = map[string]string{"a": "b"}
	if d := cmp.Diff(wantWf, wf); d != "" {
		t.Errorf("changing the v1alpha2 Workflow changed the v1alpha1 Workflow (-want +got):\n%s", d)
	}
}
