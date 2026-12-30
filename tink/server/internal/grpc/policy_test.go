package grpc

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	"github.com/tinkerbell/tinkerbell/api/conversion"
	"github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/pkg/constant"
	"github.com/tinkerbell/tinkerbell/pkg/data"
	"github.com/tinkerbell/tinkerbell/pkg/proto"
	"github.com/tinkerbell/tinkerbell/pkg/template/funcmap"
	"github.com/tinkerbell/tinkerbell/tink/internal/engine"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// Quamina patterns of a Policy rule address the Attributes record, which the server builds from
// what the Agent reports (inBandAttributesFromAgent). WorkflowRuleSets keep the legacy pkg/data shape.
const (
	serialPattern = `{"chassis":{"serialNumber":["12345"]}}`
	prefixPattern = `{"chassis":{"serialNumber":[{"prefix":"123"}]}}`
	anyMACPattern = `{"networkInterfaces":{"ports":{"mac":[{"wildcard":"*"}]}}}`
)

// policyRule is a workflowAutoCreation rule whose Workflow has two tasks, the first named after the rule.
func policyRule(name string, priority int32, pattern string) v1alpha2.WorkflowRule {
	return v1alpha2.WorkflowRule{
		Name:              name,
		Priority:          priority,
		AttributesPattern: v1alpha2.AttributesPattern(apiextensionsv1.JSON{Raw: []byte(pattern)}),
		Config: v1alpha2.WorkflowConfig{
			AddAttributes:  true,
			TaskInputs:     v1alpha2.TaskInputs{Vars: map[string]string{"site": "lab"}},
			References:     map[string]v1alpha2.Reference{"cfg": {Name: "cfg", Resource: "configmaps", Version: "v1"}},
			TimeoutSeconds: toPtr(int64(1800)),
			Tasks: []v1alpha2.WorkflowTaskConfig{
				{Name: "inventory", TaskRef: v1alpha2.SimpleReference{Name: name}, TimeoutSeconds: toPtr(int64(300)), TaskInputs: v1alpha2.TaskInputs{Env: map[string]string{"A": "b"}}},
				{Name: "provision", TaskRef: v1alpha2.SimpleReference{Name: "provision"}},
			},
		},
	}
}

func policyOf(name, namespace string, rules ...v1alpha2.WorkflowRule) v1alpha2.Policy {
	return v1alpha2.Policy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: types.UID("uid-" + name)},
		Spec:       v1alpha2.PolicySpec{WorkflowAutoCreation: &v1alpha2.WorkflowAutoCreationRules{Rules: rules}},
	}
}

// serialPolicy is a Policy with one rule at priority 0 for each pattern.
func serialPolicy(name, namespace string, patterns ...string) v1alpha2.Policy {
	var rules []v1alpha2.WorkflowRule
	for i, p := range patterns {
		rules = append(rules, policyRule(name+"-"+string(rune('a'+i)), 0, p))
	}
	return policyOf(name, namespace, rules...)
}

type enrollmentSources struct {
	policies []v1alpha2.Policy
	ruleSets []tinkerbell.WorkflowRuleSet
	created  *v1alpha2.Workflow
}

func (e *enrollmentSources) ListPolicies(context.Context, data.WorkflowFilter) ([]v1alpha2.Policy, error) {
	return e.policies, nil
}

func (e *enrollmentSources) ListWorkflowRuleSets(context.Context, data.WorkflowFilter) ([]tinkerbell.WorkflowRuleSet, error) {
	return e.ruleSets, nil
}

func (e *enrollmentSources) CreateWorkflow(_ context.Context, wf *v1alpha2.Workflow) error {
	e.created = wf.DeepCopy()
	return nil
}

func (e *enrollmentSources) handler() *Handler {
	return &Handler{
		Logger:  logr.Discard(),
		Backend: &mockBackendReadWriter{},
		AutoCapabilities: AutoCapabilities{Enrollment: AutoEnrollment{
			Enabled: true, PolicyLister: e, WorkflowRuleSetLister: e, WorkflowCreator: e,
		}},
	}
}

var serialAttributes = &proto.AgentAttributes{Chassis: &proto.Chassis{Serial: toPtr("12345")}}

func enrollmentHardware(enabled bool) *v1alpha2.Hardware {
	return &v1alpha2.Hardware{
		ObjectMeta: metav1.ObjectMeta{Name: "hw", Namespace: "tink"},
		Spec: v1alpha2.HardwareSpec{
			Agent:     &v1alpha2.Agent{ID: "agent-1"},
			Workflows: &v1alpha2.HardwareWorkflows{EnrollmentEnabled: toPtr(enabled)},
		},
	}
}

func TestEnrollPolicy(t *testing.T) {
	src := &enrollmentSources{policies: []v1alpha2.Policy{serialPolicy("enroll", "tink", serialPattern)}}
	err := src.handler().enroll(context.Background(), "agent-1", convert(serialAttributes), enrollmentHardware(true))
	if status.Code(err) != codes.NotFound {
		t.Fatalf("err = %v, want NotFound until the Workflow renders", err)
	}
	if src.created == nil {
		t.Fatal("no Workflow created")
	}
	hw := v1alpha2.WorkflowTaskTarget{HardwareRef: &v1alpha2.SimpleReference{Name: "hw"}}
	want := v1alpha2.WorkflowSpec{
		References:     map[string]v1alpha2.Reference{"cfg": {Name: "cfg", Resource: "configmaps", Version: "v1"}},
		TimeoutSeconds: toPtr(int64(1800)),
		TaskInputs:     v1alpha2.TaskInputs{Vars: map[string]string{"site": "lab"}},
		Tasks: []v1alpha2.WorkflowTask{
			{Name: "inventory", Target: hw, TaskRef: &v1alpha2.SimpleReference{Name: "enroll-a"}, TimeoutSeconds: toPtr(int64(300)), TaskInputs: v1alpha2.TaskInputs{Env: map[string]string{"A": "b"}}},
			{Name: "provision", Target: hw, TaskRef: &v1alpha2.SimpleReference{Name: "provision"}},
		},
	}
	if d := cmp.Diff(want, src.created.Spec); d != "" {
		t.Errorf("spec (-want +got):\n%s", d)
	}
	m := src.created.ObjectMeta
	if m.Name != "enrollment-agent-1" || m.Namespace != "tink" || m.Labels["tinkerbell.org/auto-enrollment"] != "true" || m.Annotations[constant.AttributesAnnotation] == "" {
		t.Errorf("metadata = %+v", m)
	}
	if _, ok := m.Annotations[engine.AnnotationDisabled]; ok {
		t.Error("a rule that does not disable its Workflow sets no disabled annotation")
	}
	if d := cmp.Diff([]metav1.OwnerReference{{APIVersion: "tinkerbell.org/v1alpha2", Kind: "Policy", Name: "enroll", UID: "uid-enroll"}}, m.OwnerReferences); d != "" {
		t.Errorf("owner (-want +got):\n%s", d)
	}
	if _, ok := m.Annotations[conversion.AnnotationTemplate]; ok {
		t.Error("a Policy's Workflow is native")
	}
}

// TestEnrollHardwarelessAgent verifies a Policy only enrolls an Agent that has Hardware: the Workflow's
// Tasks run on the Agent of a Hardware, so for an Agent without one no Workflow is created.
func TestEnrollHardwarelessAgent(t *testing.T) {
	disabled := policyRule("serial", 0, serialPattern)
	disabled.Config.Disabled = toPtr(true)
	tests := map[string]struct {
		policy      v1alpha2.Policy
		hardware    *v1alpha2.Hardware
		wantCreated bool
		wantHeld    bool
	}{
		"no Hardware": {
			policy: serialPolicy("p", "tink", serialPattern),
		},
		"Hardware": {
			policy:      serialPolicy("p", "tink", serialPattern),
			hardware:    enrollmentHardware(true),
			wantCreated: true,
		},
		"disabled rule without Hardware": {
			policy: policyOf("p", "tink", disabled),
		},
		"disabled rule holds the Workflow with the annotation": {
			policy:      policyOf("p", "tink", disabled),
			hardware:    enrollmentHardware(true),
			wantCreated: true,
			wantHeld:    true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			src := &enrollmentSources{policies: []v1alpha2.Policy{tt.policy}}
			err := src.handler().enroll(context.Background(), "agent-1", convert(serialAttributes), tt.hardware)
			if !tt.wantCreated {
				if src.created != nil {
					t.Fatalf("created = %v, want no Workflow for an Agent without Hardware", src.created)
				}
				return
			}
			if status.Code(err) != codes.NotFound || src.created == nil {
				t.Fatalf("err = %v, created = %v; want a Workflow and NotFound", err, src.created)
			}
			if len(src.created.Spec.Agents) != 0 {
				t.Errorf("spec.agents = %+v, want none", src.created.Spec.Agents)
			}
			want := v1alpha2.WorkflowTaskTarget{HardwareRef: &v1alpha2.SimpleReference{Name: "hw"}}
			for _, task := range src.created.Spec.Tasks {
				if d := cmp.Diff(want, task.Target); d != "" {
					t.Errorf("task %s target (-want +got):\n%s", task.Name, d)
				}
			}
			reason, held := src.created.Annotations[engine.AnnotationDisabled]
			if held != tt.wantHeld || (held && reason == "") {
				t.Errorf("disabled annotation = %q (set %v), want set %v with a reason", reason, held, tt.wantHeld)
			}
		})
	}
}

// TestEnrollTranslatedRuleSet verifies a rule set the Tink controller translated enrolls only through its
// Policy, whose Workflow runs the Template's Tasks.
func TestEnrollTranslatedRuleSet(t *testing.T) {
	tpl := `version: "0.1"
name: enroll
global_timeout: 1800
tasks:
  - name: inventory
    worker: "{{.device_id}}"
    actions:
      - name: report
        image: quay.io/x/report
        environment:
          SITE: "{{ .site }}"
          AGENT: "{{ .device_id }}"
`
	conv, err := conversion.ConvertTemplate(tpl, funcmap.New())
	if err != nil {
		t.Fatal(err)
	}
	rs := tinkerbell.WorkflowRuleSet{
		ObjectMeta: metav1.ObjectMeta{Name: "rs", Namespace: "tink", UID: "rs-uid"},
		Spec: tinkerbell.WorkflowRuleSetSpec{
			Rules: []string{`{"chassis":{"serial":["12345"]}}`},
			Workflow: tinkerbell.WorkflowRuleSetWorkflow{
				Template: tinkerbell.TemplateConfig{Ref: "enroll", AgentValue: "device_id", KVs: map[string]string{"site": "lab"}},
			},
		},
	}
	policy, err := conversion.WorkflowRuleSetToPolicy(&rs, conv)
	if err != nil {
		t.Fatal(err)
	}
	policy.UID = "policy-uid"
	if len(policy.OwnerReferences) != 0 || policy.Annotations[conversion.AnnotationWorkflowRuleSet] != "rs" {
		t.Fatalf("policy owners = %+v, annotations = %v; want no owner and the rule set it follows", policy.OwnerReferences, policy.Annotations)
	}

	src := &enrollmentSources{policies: []v1alpha2.Policy{*policy}, ruleSets: []tinkerbell.WorkflowRuleSet{rs}}
	_ = src.handler().enroll(context.Background(), "agent-1", convert(serialAttributes), enrollmentHardware(true))
	if src.created == nil {
		t.Fatal("no Workflow created")
	}
	if ref := metav1.GetControllerOf(src.created); ref != nil || src.created.OwnerReferences[0].Kind != "Policy" {
		t.Errorf("owners = %+v, want the Policy", src.created.OwnerReferences)
	}
	if len(src.created.Spec.Tasks) != 1 || src.created.Spec.Tasks[0].TaskRef == nil || src.created.Spec.Tasks[0].TaskRef.Name != "enroll-inventory" ||
		src.created.Spec.Tasks[0].Target.HardwareRef == nil || src.created.Spec.Tasks[0].Target.HardwareRef.Name != "hw" {
		t.Errorf("tasks = %+v, want enroll-inventory on Hardware hw", src.created.Spec.Tasks)
	}
	if src.created.Spec.Vars["site"] != "lab" || *src.created.Spec.TimeoutSeconds != 1800 {
		t.Errorf("spec = %+v", src.created.Spec)
	}

	// So does a Policy translated when a rule set owned its Policy.
	owned := policy.DeepCopy()
	owned.Annotations = nil
	owned.OwnerReferences = []metav1.OwnerReference{{APIVersion: "tinkerbell.org/v1alpha1", Kind: "WorkflowRuleSet", Name: "rs", UID: "rs-uid", Controller: toPtr(true)}}
	src = &enrollmentSources{policies: []v1alpha2.Policy{*owned}, ruleSets: []tinkerbell.WorkflowRuleSet{rs}}
	_ = src.handler().enroll(context.Background(), "agent-1", convert(serialAttributes), enrollmentHardware(true))
	if src.created == nil || len(src.created.Spec.Tasks) != 1 || src.created.Spec.Tasks[0].TaskRef == nil {
		t.Fatalf("created = %+v, want the Workflow of the Policy", src.created)
	}

	// A rule set that was deleted is replaced by its Policy, which no longer has anything to follow.
	src = &enrollmentSources{policies: []v1alpha2.Policy{*policy}}
	_ = src.handler().enroll(context.Background(), "agent-1", convert(serialAttributes), enrollmentHardware(true))
	if src.created == nil || len(src.created.Spec.Tasks) != 1 || src.created.Spec.Tasks[0].TaskRef == nil {
		t.Fatalf("created = %+v, want the Workflow of the Policy", src.created)
	}

	// Without the Policy, the rule set enrolls as before.
	src = &enrollmentSources{ruleSets: []tinkerbell.WorkflowRuleSet{rs}}
	_ = src.handler().enroll(context.Background(), "agent-1", convert(serialAttributes), enrollmentHardware(true))
	if src.created == nil || src.created.Annotations[conversion.AnnotationTemplate] != "enroll" {
		t.Fatalf("created = %+v, want a v1alpha1 compatibility mode Workflow", src.created)
	}

	// So does it for an Agent without Hardware, which the Policy's Workflow could not target.
	src = &enrollmentSources{policies: []v1alpha2.Policy{*policy}, ruleSets: []tinkerbell.WorkflowRuleSet{rs}}
	_ = src.handler().enroll(context.Background(), "agent-1", convert(serialAttributes), nil)
	if src.created == nil || src.created.Annotations[conversion.AnnotationTemplate] != "enroll" {
		t.Fatalf("created = %+v, want the rule set's Workflow", src.created)
	}
}

func TestEnrollBestMatch(t *testing.T) {
	ruleSet := func(patterns ...string) tinkerbell.WorkflowRuleSet {
		return tinkerbell.WorkflowRuleSet{
			ObjectMeta: metav1.ObjectMeta{Name: "rs", Namespace: "tink", UID: "rs-uid"},
			Spec: tinkerbell.WorkflowRuleSetSpec{
				Rules:    patterns,
				Workflow: tinkerbell.WorkflowRuleSetWorkflow{Template: tinkerbell.TemplateConfig{Ref: "tpl", AgentValue: "device_1"}},
			},
		}
	}
	exact := `{"chassis":{"serial":["12345"]}}`
	prefix := `{"chassis":{"serial":[{"prefix":"123"}]}}`
	tests := map[string]struct {
		policies   []v1alpha2.Policy
		ruleSets   []tinkerbell.WorkflowRuleSet
		hardware   *v1alpha2.Hardware
		wantPolicy string // the Policy the Workflow comes from; "" for the rule set, "-" for none
	}{
		"Policy rule of a higher priority wins": {
			policies:   []v1alpha2.Policy{policyOf("p", "tink", policyRule("r", 2, serialPattern))},
			ruleSets:   []tinkerbell.WorkflowRuleSet{ruleSet(exact, prefix)},
			hardware:   enrollmentHardware(true),
			wantPolicy: "p",
		},
		"patterns matched count only among rule sets, so the first name wins at the same priority": {
			policies:   []v1alpha2.Policy{serialPolicy("p", "tink", serialPattern)},
			ruleSets:   []tinkerbell.WorkflowRuleSet{ruleSet(exact, prefix)},
			hardware:   enrollmentHardware(true),
			wantPolicy: "p",
		},
		"Policy that does not match": {
			policies: []v1alpha2.Policy{serialPolicy("p", "tink", `{"chassis":{"serialNumber":["999"]}}`)},
			ruleSets: []tinkerbell.WorkflowRuleSet{ruleSet(exact)},
		},
		"Policy outside the Hardware's namespace": {
			policies:   []v1alpha2.Policy{serialPolicy("p", "other", serialPattern)},
			hardware:   enrollmentHardware(true),
			wantPolicy: "-",
		},
		"Policy rule without tasks": {
			policies: func() []v1alpha2.Policy {
				p := serialPolicy("p", "tink", serialPattern)
				p.Spec.WorkflowAutoCreation.Rules[0].Config.Tasks = nil
				return []v1alpha2.Policy{p}
			}(),
			wantPolicy: "-",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			src := &enrollmentSources{policies: tt.policies, ruleSets: tt.ruleSets}
			err := src.handler().enroll(context.Background(), "agent-1", convert(serialAttributes), tt.hardware)
			if status.Code(err) != codes.NotFound {
				t.Fatalf("err = %v, want NotFound", err)
			}
			switch {
			case tt.wantPolicy == "-":
				if src.created != nil {
					t.Fatalf("created %+v, want none", src.created.OwnerReferences)
				}
			case src.created == nil:
				t.Fatal("no Workflow created")
			case tt.wantPolicy == "":
				if src.created.OwnerReferences[0].Kind != "WorkflowRuleSet" {
					t.Errorf("owner = %+v, want the rule set", src.created.OwnerReferences)
				}
			default:
				if o := src.created.OwnerReferences[0]; o.Kind != "Policy" || o.Name != tt.wantPolicy {
					t.Errorf("owner = %+v, want Policy %s", o, tt.wantPolicy)
				}
			}
		})
	}
}

// TestEnrollmentPriority verifies the highest priority wins, whatever the number of patterns
// matched. WorkflowRuleSets have priority 0 and, among themselves, more matched patterns win.
func TestEnrollmentPriority(t *testing.T) {
	ruleSet := func(name string, patterns ...string) tinkerbell.WorkflowRuleSet {
		return tinkerbell.WorkflowRuleSet{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "tink", UID: types.UID("uid-" + name)},
			Spec: tinkerbell.WorkflowRuleSetSpec{
				Rules:    patterns,
				Workflow: tinkerbell.WorkflowRuleSetWorkflow{Template: tinkerbell.TemplateConfig{Ref: "tpl", AgentValue: "device_1"}},
			},
		}
	}
	exact := `{"chassis":{"serial":["12345"]}}`
	prefix := `{"chassis":{"serial":[{"prefix":"123"}]}}`
	tests := map[string]struct {
		policies []v1alpha2.Policy
		ruleSets []tinkerbell.WorkflowRuleSet
		want     string // "Policy/<name>/<rule>" or "WorkflowRuleSet/<name>"
	}{
		"a Policy rule with priority 10 beats a rule set with more matched patterns": {
			policies: []v1alpha2.Policy{policyOf("zzz", "tink", policyRule("r", 10, serialPattern))},
			ruleSets: []tinkerbell.WorkflowRuleSet{ruleSet("aaa", exact, prefix)},
			want:     "Policy/zzz/r",
		},
		"two rule sets at priority 0 compare by matched patterns": {
			ruleSets: []tinkerbell.WorkflowRuleSet{ruleSet("aaa", exact), ruleSet("zzz", exact, prefix)},
			want:     "WorkflowRuleSet/zzz",
		},
		"the higher of two rules of a Policy wins over a first name": {
			policies: []v1alpha2.Policy{policyOf("p", "tink", policyRule("a", 1, serialPattern), policyRule("z", 5, serialPattern))},
			want:     "Policy/p/z",
		},
		"a Policy rule of a lower priority loses to a Policy of a later name": {
			policies: []v1alpha2.Policy{policyOf("a", "tink", policyRule("r", 1, serialPattern)), policyOf("z", "tink", policyRule("r", 2, serialPattern))},
			want:     "Policy/z/r",
		},
		"at the same priority the first namespace and name win, rule sets and Policies alike": {
			policies: []v1alpha2.Policy{policyOf("zzz", "tink", policyRule("r", 0, serialPattern))},
			ruleSets: []tinkerbell.WorkflowRuleSet{ruleSet("aaa", exact)},
			want:     "WorkflowRuleSet/aaa",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			// The result must not depend on the order the backend lists them in.
			for _, reversed := range []bool{false, true} {
				policies := append([]v1alpha2.Policy(nil), tt.policies...)
				ruleSets := append([]tinkerbell.WorkflowRuleSet(nil), tt.ruleSets...)
				if reversed {
					for i, j := 0, len(policies)-1; i < j; i, j = i+1, j-1 {
						policies[i], policies[j] = policies[j], policies[i]
					}
					for i, j := 0, len(ruleSets)-1; i < j; i, j = i+1, j-1 {
						ruleSets[i], ruleSets[j] = ruleSets[j], ruleSets[i]
					}
				}
				src := &enrollmentSources{policies: policies, ruleSets: ruleSets}
				_ = src.handler().enroll(context.Background(), "agent-1", convert(serialAttributes), enrollmentHardware(true))
				if src.created == nil {
					t.Fatal("no Workflow created")
				}
				o := src.created.OwnerReferences[0]
				got := o.Kind + "/" + o.Name
				if o.Kind == "Policy" {
					got += "/" + src.created.Spec.Tasks[0].TaskRef.Name
				}
				if got != tt.want {
					t.Fatalf("Workflow created from %s, want %s (reversed %v)", got, tt.want, reversed)
				}
			}
		})
	}
}

func TestEnrollPolicyDisabledHardware(t *testing.T) {
	src := &enrollmentSources{policies: []v1alpha2.Policy{serialPolicy("p", "tink", serialPattern)}}
	err := src.handler().enroll(context.Background(), "agent-1", convert(serialAttributes), enrollmentHardware(false))
	if status.Code(err) != codes.FailedPrecondition || src.created != nil {
		t.Fatalf("err = %v, created = %v; want enrollment refused", err, src.created)
	}
}

// TestEnrollPolicyOrder verifies the Policy that enrolls an Agent does not depend on the order the
// backend lists Policies in: of several rules of the same priority, the first by Policy and
// rule name wins, and one of a higher priority wins over a first name.
func TestEnrollPolicyOrder(t *testing.T) {
	tests := map[string]struct {
		policies  func() []v1alpha2.Policy
		wantOwner string
	}{
		"tie goes to the first name": {
			policies: func() []v1alpha2.Policy {
				return []v1alpha2.Policy{policyOf("zzz-default", "tink", policyRule("any", 0, anyMACPattern)), policyOf("server", "tink", policyRule("serial", 0, serialPattern))}
			},
			wantOwner: "tink/server/serial",
		},
		"tie in one Policy goes to the first rule name": {
			policies: func() []v1alpha2.Policy {
				return []v1alpha2.Policy{policyOf("p", "tink", policyRule("b-rule", 0, serialPattern), policyRule("a-rule", 0, serialPattern)), policyOf("q", "tink", policyRule("c-rule", 0, serialPattern))}
			},
			wantOwner: "tink/p/a-rule",
		},
		"a higher priority wins over a first name": {
			policies: func() []v1alpha2.Policy {
				return []v1alpha2.Policy{policyOf("zzz-default", "tink", policyRule("any", 5, anyMACPattern)), policyOf("server", "tink", policyRule("serial", 0, serialPattern))}
			},
			wantOwner: "tink/zzz-default/any",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			// The result must not depend on the order the backend lists the Policies in.
			for _, policies := range [][]v1alpha2.Policy{tt.policies(), {tt.policies()[1], tt.policies()[0]}} {
				src := &enrollmentSources{policies: policies}
				attr := convert(&proto.AgentAttributes{
					Chassis: &proto.Chassis{Serial: toPtr("12345")},
					Network: []*proto.Network{{Mac: toPtr("de:ad:be:ef:00:00")}},
				})
				_ = src.handler().enroll(context.Background(), "agent-1", attr, enrollmentHardware(true))
				if src.created == nil {
					t.Fatal("no Workflow created")
				}
				// The first task's Task is named after the rule (policyRule).
				got := src.created.Namespace + "/" + src.created.OwnerReferences[0].Name + "/" + src.created.Spec.Tasks[0].TaskRef.Name
				if got != tt.wantOwner {
					t.Fatalf("Workflow created from %q, want %q", got, tt.wantOwner)
				}
			}
		})
	}
}
