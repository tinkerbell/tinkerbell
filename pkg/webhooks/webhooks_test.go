package webhooks_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	bmcv1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	bmcv1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"github.com/tinkerbell/tinkerbell/pkg/backend/kube"
	"github.com/tinkerbell/tinkerbell/pkg/webhooks"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func scheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		v1alpha1.AddToScheme, bmcv1alpha1.AddToScheme, v1alpha2.AddToScheme, bmcv1alpha2.AddToScheme,
	} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// rejected checks that err rejects the object for each of the fields, and for nothing else.
func rejected(t *testing.T, err error, fields ...string) {
	t.Helper()
	if len(fields) == 0 {
		if err != nil {
			t.Errorf("error = %v, want none", err)
		}
		return
	}
	if !apierrors.IsInvalid(err) {
		t.Fatalf("error = %v, want the object to be invalid", err)
	}
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		t.Fatalf("error %v has no status", err)
	}
	var got []string
	for _, cause := range status.Status().Details.Causes {
		got = append(got, cause.Field)
	}
	if strings.Join(got, ",") != strings.Join(fields, ",") {
		t.Errorf("rejected for %v, want for %v: %v", got, fields, err)
	}
}

func hardware(namespace, name string, macs ...v1alpha2.MAC) *v1alpha2.Hardware {
	hw := &v1alpha2.Hardware{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
	if len(macs) > 0 {
		hw.Spec.NetworkInterfaces = v1alpha2.NetworkInterfaces{}
	}
	for _, mac := range macs {
		hw.Spec.NetworkInterfaces[mac] = v1alpha2.NetworkInterface{}
	}
	return hw
}

func TestHardware(t *testing.T) {
	const one, two, three = "aa:bb:cc:dd:ee:01", "aa:bb:cc:dd:ee:02", "aa:bb:cc:dd:ee:03"
	there := []client.Object{
		hardware("default", "first", one),
		hardware("other", "second", two),
		// Two that shared a MAC address before anything checked.
		hardware("default", "twin-a", three),
		hardware("default", "twin-b", three),
	}
	tests := map[string]struct {
		old, hw *v1alpha2.Hardware
		want    []string
	}{
		"a MAC address nothing has":   {hw: hardware("default", "new", "aa:bb:cc:dd:ee:10")},
		"no network interface":        {hw: hardware("default", "new")},
		"the MAC address of another":  {hw: hardware("default", "new", one), want: []string{"spec.networkInterfaces[" + one + "]"}},
		"of another, in a namespace":  {hw: hardware("default", "new", two), want: []string{"spec.networkInterfaces[" + two + "]"}},
		"of two others":               {hw: hardware("default", "new", three), want: []string{"spec.networkInterfaces[" + three + "]", "spec.networkInterfaces[" + three + "]"}},
		"one of its two":              {hw: hardware("default", "new", "aa:bb:cc:dd:ee:10", one), want: []string{"spec.networkInterfaces[" + one + "]"}},
		"its own, written again":      {hw: hardware("default", "first", one)},
		"an update that adds nothing": {old: hardware("default", "first", one), hw: hardware("default", "first", one)},
		"an update that adds a free MAC address": {
			old: hardware("default", "first", one), hw: hardware("default", "first", one, "aa:bb:cc:dd:ee:10"),
		},
		"an update that adds the MAC address of another": {
			old: hardware("default", "first", one), hw: hardware("default", "first", one, two),
			want: []string{"spec.networkInterfaces[" + two + "]"},
		},
		// It can still be written: to fix it, for one.
		"an update of one that shares a MAC address": {old: hardware("default", "twin-a", three), hw: hardware("default", "twin-a", three)},
		"an update that drops the shared MAC address": {
			old: hardware("default", "twin-a", three), hw: hardware("default", "twin-a", "aa:bb:cc:dd:ee:10"),
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			reader := fake.NewClientBuilder().WithScheme(scheme(t)).WithObjects(there...).
				WithIndex(&v1alpha2.Hardware{}, webhooks.HardwareMACIndex, kube.MACAddrs).Build()
			w := &webhooks.Hardware{Reader: reader}
			var err error
			if tt.old != nil {
				_, err = w.ValidateUpdate(context.Background(), tt.old, tt.hw)
			} else {
				_, err = w.ValidateCreate(context.Background(), tt.hw)
			}
			rejected(t, err, tt.want...)
		})
	}
}

func TestHardwareThatCannotBeRead(t *testing.T) {
	failing := fake.NewClientBuilder().WithScheme(scheme(t)).WithInterceptorFuncs(interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("the cache has not synced")
		},
	}).Build()
	w := &webhooks.Hardware{Reader: failing}
	// Not admitted unchecked, and not reported as invalid either: nothing is known about it.
	_, err := w.ValidateCreate(context.Background(), hardware("default", "new", "aa:bb:cc:dd:ee:10"))
	if err == nil || apierrors.IsInvalid(err) {
		t.Errorf("error = %v, want the failure to list", err)
	}
	if _, err := w.ValidateCreate(context.Background(), hardware("default", "new")); err != nil {
		t.Errorf("a Hardware without a MAC address: %v", err)
	}
	if _, err := w.ValidateDelete(context.Background(), hardware("default", "new", "aa:bb:cc:dd:ee:10")); err != nil {
		t.Errorf("a delete: %v", err)
	}
}

func TestIndexHardware(t *testing.T) {
	indexer := &recordingIndexer{}
	if err := webhooks.IndexHardware(context.Background(), indexer); err != nil {
		t.Fatal(err)
	}
	if indexer.field != webhooks.HardwareMACIndex {
		t.Fatalf("indexed %q, want %q", indexer.field, webhooks.HardwareMACIndex)
	}
	// Lower case, whatever the object says: what the validation looks up.
	got := indexer.extract(hardware("default", "hw", "AA:BB:CC:DD:EE:01"))
	if len(got) != 1 || got[0] != "aa:bb:cc:dd:ee:01" {
		t.Errorf("index values = %v", got)
	}
	indexer.err = errors.New("no")
	if err := webhooks.IndexHardware(context.Background(), indexer); err == nil {
		t.Error("the failure to index was not returned")
	}
}

type recordingIndexer struct {
	field   string
	extract client.IndexerFunc
	err     error
}

func (r *recordingIndexer) IndexField(_ context.Context, _ client.Object, field string, extract client.IndexerFunc) error {
	r.field, r.extract = field, extract
	return r.err
}

func workflow(vars map[string]string) *v1alpha2.Workflow {
	return &v1alpha2.Workflow{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "wf"},
		Spec: v1alpha2.WorkflowSpec{
			TaskInputs: v1alpha2.TaskInputs{Vars: vars},
			Tasks:      []v1alpha2.WorkflowTask{{Name: "a", TaskRef: &v1alpha2.SimpleReference{Name: "task"}}},
		},
	}
}

func TestWorkflow(t *testing.T) {
	good := map[string]string{"k": "{{ .hardware.spec.agent.id }}"}
	bad := map[string]string{"k": "{{ .hardware.spec.agent.id "}
	cycle := map[string]string{"a": "{{ .workflow.spec.vars.b }}", "b": "{{ .workflow.spec.vars.a }}"}
	w := &webhooks.Workflow{}
	ctx := context.Background()

	_, err := w.ValidateCreate(ctx, workflow(good))
	rejected(t, err)
	_, err = w.ValidateCreate(ctx, workflow(bad))
	rejected(t, err, "spec.vars.k")
	_, err = w.ValidateCreate(ctx, workflow(cycle))
	rejected(t, err, "spec")

	_, err = w.ValidateUpdate(ctx, workflow(good), workflow(bad))
	rejected(t, err, "spec.vars.k")
	// One that was written before it was validated: its metadata can still be written.
	labelled := workflow(bad)
	labelled.Labels = map[string]string{"a": "b"}
	_, err = w.ValidateUpdate(ctx, workflow(bad), labelled)
	rejected(t, err)
	_, err = w.ValidateDelete(ctx, workflow(bad))
	rejected(t, err)
}

func task(arg string) *v1alpha2.Task {
	return &v1alpha2.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "task"},
		Spec:       v1alpha2.TaskSpec{Actions: []v1alpha2.Action{{Name: "a", Image: "alpine", Args: []string{arg}}}},
	}
}

func TestTask(t *testing.T) {
	const good, bad = "{{ .workflow.spec.vars.k }}", "{{ .workflow.spec.vars.k "
	w := &webhooks.Task{}
	ctx := context.Background()

	_, err := w.ValidateCreate(ctx, task(good))
	rejected(t, err)
	_, err = w.ValidateCreate(ctx, task(bad))
	rejected(t, err, "spec.actions[0].args[0]")

	_, err = w.ValidateUpdate(ctx, task(good), task(bad))
	rejected(t, err, "spec.actions[0].args[0]")
	labelled := task(bad)
	labelled.Labels = map[string]string{"a": "b"}
	_, err = w.ValidateUpdate(ctx, task(bad), labelled)
	rejected(t, err)
	_, err = w.ValidateDelete(ctx, task(bad))
	rejected(t, err)
}

func pattern(raw string) v1alpha2.AttributesPattern {
	return v1alpha2.AttributesPattern(apiextensionsv1.JSON{Raw: []byte(raw)})
}

func names(raw ...string) v1alpha2.FieldPattern {
	var p v1alpha2.FieldPattern
	for _, r := range raw {
		p = append(p, v1alpha2.PatternValue(apiextensionsv1.JSON{Raw: []byte(r)}))
	}
	return p
}

func policy(attributes string, source, reference v1alpha2.Matcher) *v1alpha2.Policy {
	return &v1alpha2.Policy{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "policy"},
		Spec: v1alpha2.PolicySpec{
			WorkflowAutoCreation: &v1alpha2.WorkflowAutoCreationRules{Rules: []v1alpha2.WorkflowRule{
				{Name: "any", AttributesPattern: pattern(`{"chassis": {"serial": [{"exists": true}]}}`)},
				{Name: "rule", AttributesPattern: pattern(attributes)},
			}},
			ReferenceAccess: &v1alpha2.ReferenceAccessRules{
				Rules: []v1alpha2.ReferenceAccessRule{{
					Name: "access", Effect: v1alpha2.EffectAllow,
					Source:    v1alpha2.ReferenceSource{Kind: v1alpha2.SourceKindHardware, Match: source},
					Reference: v1alpha2.ReferenceMatcher{Version: "v1", Resource: "secrets", Match: reference},
				}},
			},
		},
	}
}

func TestPolicy(t *testing.T) {
	const anyMAC = `{"networkInterfaces": {"ports": {"mac": [{"wildcard": "*"}]}}}`
	byName := v1alpha2.Matcher{NamePattern: names(`"exact"`, `{"prefix": "node-"}`)}
	byLabel := v1alpha2.Matcher{LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"a": "b"}}}
	tests := map[string]struct {
		policy *v1alpha2.Policy
		want   []string
	}{
		"patterns that compile": {policy: policy(anyMAC, byName, byLabel)},
		"a selector of everything": {
			policy: policy(anyMAC, v1alpha2.Matcher{LabelSelector: &metav1.LabelSelector{}}, byName),
		},
		"no rules": {policy: &v1alpha2.Policy{}},
		"a value that is not a list of alternatives": {
			policy: policy(`{"chassis": {"serial": "abc"}}`, byName, byLabel),
			want:   []string{"spec.workflowAutoCreation.rules[1].attributesPattern"},
		},
		"an operator Quamina does not have": {
			policy: policy(`{"chassis": {"serial": [{"startswith": "a"}]}}`, byName, byLabel),
			want:   []string{"spec.workflowAutoCreation.rules[1].attributesPattern"},
		},
		"a pattern that is not an object": {
			policy: policy(`["a"]`, byName, byLabel),
			want:   []string{"spec.workflowAutoCreation.rules[1].attributesPattern"},
		},
		"a name alternative that does not compile": {
			policy: policy(anyMAC, v1alpha2.Matcher{NamePattern: names(`{"startswith": "a"}`)}, byLabel),
			want:   []string{"spec.referenceAccess.rules[0].source.match.namePattern"},
		},
		"a label selector with an operator that is not one": {
			policy: policy(anyMAC, byName, v1alpha2.Matcher{LabelSelector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "a", Operator: "Near", Values: []string{"b"}}},
			}}),
			want: []string{"spec.referenceAccess.rules[0].reference.match.labelSelector"},
		},
		"everything at once": {
			policy: policy(`{"a": 1}`, v1alpha2.Matcher{NamePattern: names(`{"prefix": 1}`)}, v1alpha2.Matcher{LabelSelector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "a", Operator: metav1.LabelSelectorOpIn}},
			}}),
			want: []string{
				"spec.workflowAutoCreation.rules[1].attributesPattern",
				"spec.referenceAccess.rules[0].source.match.namePattern",
				"spec.referenceAccess.rules[0].reference.match.labelSelector",
			},
		},
	}
	w := &webhooks.Policy{}
	ctx := context.Background()
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := w.ValidateCreate(ctx, tt.policy)
			rejected(t, err, tt.want...)
			_, err = w.ValidateUpdate(ctx, policy(anyMAC, byName, byLabel), tt.policy)
			rejected(t, err, tt.want...)
			// Written before it was validated: its metadata can still be written.
			labelled := tt.policy.DeepCopy()
			labelled.Labels = map[string]string{"a": "b"}
			_, err = w.ValidateUpdate(ctx, tt.policy, labelled)
			rejected(t, err)
			_, err = w.ValidateDelete(ctx, tt.policy)
			rejected(t, err)
		})
	}
}
