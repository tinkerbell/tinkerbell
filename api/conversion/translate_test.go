package conversion

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/tinkerbell/tinkerbell/api/internal/convert"

	"github.com/google/go-cmp/cmp"
	bmcv1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	bmcv2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestTemplateTaskNames(t *testing.T) {
	c := &TemplateConversion{Tasks: []TemplateTask{{Name: "OS Install"}, {Name: "os install"}, {Name: "!!"}}}
	got := TemplateTaskNames("tpl", c)
	if d := cmp.Diff([]string{"tpl-os-install", "tpl-os-install-2", "tpl-2"}, got); d != "" {
		t.Errorf("(-want +got):\n%s", d)
	}
}

func TestWorkflowRuleSetToPolicy(t *testing.T) {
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
`
	c, err := ConvertTemplate(tpl, testFuncs())
	if err != nil {
		t.Fatal(err)
	}
	rs := &v1alpha1.WorkflowRuleSet{
		ObjectMeta: metav1.ObjectMeta{Name: "enroll", Namespace: "tink"},
		Spec: v1alpha1.WorkflowRuleSetSpec{
			Rules: []string{`{"cpu":{"totalCores":[{"numeric":[">=",8]}]}}`, `{"networkInterfaces":{"mac":[{"prefix":"52:54"}]}}`},
			Workflow: v1alpha1.WorkflowRuleSetWorkflow{
				AddAttributes: true,
				Template:      v1alpha1.TemplateConfig{Ref: "enroll", AgentValue: "device_id", KVs: map[string]string{"site": "lab"}},
			},
		},
	}
	p, err := WorkflowRuleSetToPolicy(rs, c)
	if err != nil {
		t.Fatal(err)
	}
	r := p.Spec.WorkflowAutoCreation.Rules[0]
	if p.Name != "enroll" || p.Namespace != "tink" || !r.Config.AddAttributes || convert.Deref(r.Config.TimeoutSeconds) != 1800 {
		t.Errorf("policy: %+v", p)
	}
	if r.Config.Vars["site"] != "lab" || r.Config.Tasks[0].Name != "inventory" || r.Config.Tasks[0].TaskRef != (v1alpha2.SimpleReference{Name: "enroll-inventory"}) {
		t.Errorf("workflow config: %+v", r.Config)
	}
	// The rules are the same Quamina patterns over the v1alpha2 attributes: a network interface's
	// mac is a port's.
	wantRules := []string{`{"cpu":{"totalCores":[{"numeric":[">=",8]}]}}`, `{"networkInterfaces":{"ports":{"mac":[{"prefix":"52:54"}]}}}`}
	for i, want := range wantRules {
		got := p.Spec.WorkflowAutoCreation.Rules[i].AttributesPattern.Raw
		if !jsonEqual(t, want, string(got)) {
			t.Errorf("rule %d: got %s, want %s", i, got, want)
		}
	}

	rs.Spec.Rules = []string{`{"cpu":{"vendorString":["x"]}}`}
	if _, err := WorkflowRuleSetToPolicy(rs, c); !IsNotConvertible(err) {
		t.Errorf("unknown attribute: want NotConvertibleError, got %v", err)
	}
	rs.Spec.Rules = []string{`{"cpu":{"processors":{"id":[0]}}}`}
	p, err = WorkflowRuleSetToPolicy(rs, c)
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Spec.WorkflowAutoCreation.Rules[0].AttributesPattern.Raw; !jsonEqual(t, `{"cpu":{"sockets":{"slot":["0"]}}}`, string(got)) {
		t.Errorf("processor id: got %s, want a string slot", got)
	}
	rs.Spec.Rules = nil
	rs.Spec.Workflow.Template.AgentValue = "other"
	if _, err := WorkflowRuleSetToPolicy(rs, c); !IsNotConvertible(err) {
		t.Errorf("worker is not the agent: want NotConvertibleError, got %v", err)
	}
}

func jsonEqual(t *testing.T, a, b string) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal([]byte(a), &x); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(b), &y); err != nil {
		t.Fatal(err)
	}
	return cmp.Equal(x, y)
}

func TestMachineConnectionToV1Alpha2(t *testing.T) {
	got, err := MachineConnectionToV1Alpha2(bmcv1.Connection{
		Host: "10.0.80.1", Port: 623, InsecureTLS: true,
		AuthSecretRef: corev1.SecretReference{Name: "creds", Namespace: "tink"},
		ProviderOptions: &bmcv1.ProviderOptions{
			PreferredOrder: []bmcv1.ProviderName{"ipmi"},
			IPMITOOL:       &bmcv1.IPMITOOLOptions{Port: 623, CipherSuite: "17"},
			HomeAssistant:  &bmcv1.HomeAssistantOptions{SwitchEntityID: "switch.node1"},
		},
	}, "tink")
	if err != nil {
		t.Fatal(err)
	}
	want := &bmcv2.Connection{
		Host:                 "10.0.80.1",
		TLS:                  &bmcv2.TLS{VerificationDisabled: convert.Ptr(true)},
		CredentialsSecretRef: &bmcv2.CredentialsSecretReference{Name: "creds"},
		ProviderSelection:    &bmcv2.ProviderSelection{Policy: bmcv2.ProviderSelectionPolicyPrefer, Providers: []bmcv2.ProviderName{bmcv2.ProviderNameIPMITool, bmcv2.ProviderNameIPMI}},
		ProviderOptions: &bmcv2.ProviderOptions{
			IPMITool:      &bmcv2.IPMITOOLOptions{Port: 623, CipherSuite: "17"},
			HomeAssistant: &bmcv2.HomeAssistantOptions{SwitchEntityID: "switch.node1"},
		},
	}
	if d := cmp.Diff(want, got); d != "" {
		t.Errorf("(-want +got):\n%s", d)
	}
}

// The top-level port was never read by Rufio, and it is not a provider's port: it is dropped, whatever
// providers the connection names. Only a provider's own port reaches v1alpha2.
func TestMachineConnectionTopLevelPort(t *testing.T) {
	tests := map[string]struct {
		port int
		opts *bmcv1.ProviderOptions
		want *bmcv2.ProviderOptions
	}{
		"redfish only with the defaulted port": {
			port: 623,
			opts: &bmcv1.ProviderOptions{Providers: []bmcv1.ProviderName{"gofish", "dell"}},
		},
		"ipmi only with another port": {
			port: 443,
			opts: &bmcv1.ProviderOptions{IPMITOOL: &bmcv1.IPMITOOLOptions{CipherSuite: "17"}},
			want: &bmcv2.ProviderOptions{IPMITool: &bmcv2.IPMITOOLOptions{CipherSuite: "17"}},
		},
		"intelamt only": {
			port: 623,
			opts: &bmcv1.ProviderOptions{PreferredOrder: []bmcv1.ProviderName{"intelamt"}},
		},
		"its own port is kept": {
			port: 8443,
			opts: &bmcv1.ProviderOptions{Redfish: &bmcv1.RedfishOptions{Port: 443}},
			want: &bmcv2.ProviderOptions{Redfish: &bmcv2.RedfishOptions{Port: 443}},
		},
		"two providers with a port": {
			port: 8443,
			opts: &bmcv1.ProviderOptions{PreferredOrder: []bmcv1.ProviderName{"gofish", "ipmi"}},
		},
		"no provider": {port: 8443},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := MachineConnectionToV1Alpha2(bmcv1.Connection{Host: "h", Port: tt.port, ProviderOptions: tt.opts}, "tink")
			if err != nil {
				t.Fatal(err)
			}
			if d := cmp.Diff(tt.want, got.ProviderOptions); d != "" {
				t.Errorf("providerOptions (-want +got):\n%s", d)
			}
		})
	}
}

func TestMachineConnectionProviderSelection(t *testing.T) {
	tests := map[string]struct {
		opts     *bmcv1.ProviderOptions
		insecure bool
		wantSel  *bmcv2.ProviderSelection
		wantTLS  *bmcv2.TLS
	}{
		"no selection": {},
		"preferred order": {
			opts:    &bmcv1.ProviderOptions{PreferredOrder: []bmcv1.ProviderName{"gofish", "ipmitool"}},
			wantSel: &bmcv2.ProviderSelection{Policy: bmcv2.ProviderSelectionPolicyPrefer, Providers: []bmcv2.ProviderName{bmcv2.ProviderNameRedfish, bmcv2.ProviderNameIPMITool}},
		},
		"ipmi names both ipmi providers": {
			opts:    &bmcv1.ProviderOptions{PreferredOrder: []bmcv1.ProviderName{"IPMI", "Dell"}},
			wantSel: &bmcv2.ProviderSelection{Policy: bmcv2.ProviderSelectionPolicyPrefer, Providers: []bmcv2.ProviderName{bmcv2.ProviderNameIPMITool, bmcv2.ProviderNameIPMI, bmcv2.ProviderNameDell}},
		},
		"providers only": {
			opts:    &bmcv1.ProviderOptions{Providers: []bmcv1.ProviderName{"redfish"}},
			wantSel: &bmcv2.ProviderSelection{Policy: bmcv2.ProviderSelectionPolicyOnly, Providers: []bmcv2.ProviderName{bmcv2.ProviderNameRedfish}},
		},
		"providers with a preferred order": {
			opts: &bmcv1.ProviderOptions{
				Providers:      []bmcv1.ProviderName{"dell", "gofish", "supermicro"},
				PreferredOrder: []bmcv1.ProviderName{"supermicro", "gofish"},
			},
			wantSel: &bmcv2.ProviderSelection{Policy: bmcv2.ProviderSelectionPolicyOnly, Providers: []bmcv2.ProviderName{bmcv2.ProviderNameSupermicro, bmcv2.ProviderNameRedfish, bmcv2.ProviderNameDell}},
		},
		"insecureTLS": {insecure: true, wantTLS: &bmcv2.TLS{VerificationDisabled: convert.Ptr(true)}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := MachineConnectionToV1Alpha2(bmcv1.Connection{
				Host: "10.0.80.1", InsecureTLS: tt.insecure, ProviderOptions: tt.opts,
			}, "tink")
			if err != nil {
				t.Fatal(err)
			}
			if d := cmp.Diff(tt.wantSel, got.ProviderSelection); d != "" {
				t.Errorf("providerSelection (-want +got):\n%s", d)
			}
			if d := cmp.Diff(tt.wantTLS, got.TLS); d != "" {
				t.Errorf("tls (-want +got):\n%s", d)
			}
		})
	}

	// insecureTLS false is no tls, not an explicit verificationDisabled: false.
	got, err := MachineConnectionToV1Alpha2(bmcv1.Connection{Host: "h", InsecureTLS: false}, "tink")
	if err != nil || got.TLS != nil {
		t.Errorf("insecureTLS false: tls = %+v, err = %v; want nil", got.TLS, err)
	}
	if _, err := MachineConnectionToV1Alpha2(bmcv1.Connection{
		Host: "h", ProviderOptions: &bmcv1.ProviderOptions{Providers: []bmcv1.ProviderName{"nonesuch"}},
	}, "tink"); !IsNotConvertible(err) {
		t.Errorf("an unknown provider in providers must fail, not widen the selection: %v", err)
	}
}

func TestWorkflowRuleSetToPolicySplitsOR(t *testing.T) {
	c := &TemplateConversion{Tasks: []TemplateTask{{Name: "inventory", WorkerKey: "device_id"}}}
	rs := &v1alpha1.WorkflowRuleSet{
		ObjectMeta: metav1.ObjectMeta{Name: "enroll", Namespace: "tink"},
		Spec: v1alpha1.WorkflowRuleSetSpec{
			Rules:    []string{`{"cpu":{"totalCores":[8]}}`, `{"memory":{"totalBytes":[1024]}}`},
			Workflow: v1alpha1.WorkflowRuleSetWorkflow{Template: v1alpha1.TemplateConfig{Ref: "enroll", AgentValue: "device_id"}},
		},
	}
	p, err := WorkflowRuleSetToPolicy(rs, c)
	if err != nil {
		t.Fatal(err)
	}
	rules := p.Spec.WorkflowAutoCreation.Rules
	if len(rules) != 2 {
		t.Fatalf("want one Policy rule per OR pattern, got %d", len(rules))
	}
	for i, r := range rules {
		if want := fmt.Sprintf("enroll-%d", i); r.Name != want || r.Priority != 0 {
			t.Errorf("rule %d: name %q priority %d, want %q and 0", i, r.Name, r.Priority, want)
		}
	}
	if !jsonEqual(t, `{"cpu":{"totalCores":[8]}}`, string(rules[0].AttributesPattern.Raw)) || !jsonEqual(t, `{"memory":{"totalBytes":[1024]}}`, string(rules[1].AttributesPattern.Raw)) {
		t.Errorf("patterns: %s %s", rules[0].AttributesPattern.Raw, rules[1].AttributesPattern.Raw)
	}
}
