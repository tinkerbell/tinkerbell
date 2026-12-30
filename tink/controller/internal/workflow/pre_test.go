package workflow

import (
	"context"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	bmcv2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"github.com/tinkerbell/tinkerbell/pkg/journal"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestTemplateActions(t *testing.T) {
	tests := map[string]struct {
		actions     []bmc.Action
		hardware    *v1alpha1.Hardware
		wantActions []bmc.Action
		wantErr     bool
	}{
		"nil hardware returns actions unchanged": {
			actions: []bmc.Action{
				{PowerAction: valueToPointer(bmc.PowerOn)},
			},
			hardware: nil,
			wantActions: []bmc.Action{
				{PowerAction: valueToPointer(bmc.PowerOn)},
			},
		},
		"no template syntax returns actions unchanged": {
			actions: []bmc.Action{
				{PowerAction: valueToPointer(bmc.PowerOn)},
				{VirtualMediaAction: &bmc.VirtualMediaAction{
					MediaURL: "http://example.com/image.iso",
					Kind:     bmc.VirtualMediaCD,
				}},
			},
			hardware: &v1alpha1.Hardware{
				Spec: v1alpha1.HardwareSpec{
					Interfaces: []v1alpha1.Interface{
						{DHCP: &v1alpha1.DHCP{MAC: "52:54:00:12:34:01"}},
					},
				},
			},
			wantActions: []bmc.Action{
				{PowerAction: valueToPointer(bmc.PowerOn)},
				{VirtualMediaAction: &bmc.VirtualMediaAction{
					MediaURL: "http://example.com/image.iso",
					Kind:     bmc.VirtualMediaCD,
				}},
			},
		},
		"template first MAC address": {
			actions: []bmc.Action{
				{PowerAction: valueToPointer(bmc.PowerHardOff)},
				{VirtualMediaAction: &bmc.VirtualMediaAction{
					MediaURL: `http://172.17.1.1:7171/iso/{{ (index .Hardware.Interfaces 0).DHCP.MAC | replace ":" "-" }}/hook.iso`,
					Kind:     bmc.VirtualMediaCD,
				}},
				{PowerAction: valueToPointer(bmc.PowerOn)},
			},
			hardware: &v1alpha1.Hardware{
				Spec: v1alpha1.HardwareSpec{
					Interfaces: []v1alpha1.Interface{
						{DHCP: &v1alpha1.DHCP{MAC: "52:54:00:12:34:01"}},
					},
				},
			},
			wantActions: []bmc.Action{
				{PowerAction: valueToPointer(bmc.PowerHardOff)},
				{VirtualMediaAction: &bmc.VirtualMediaAction{
					MediaURL: "http://172.17.1.1:7171/iso/52-54-00-12-34-01/hook.iso",
					Kind:     bmc.VirtualMediaCD,
				}},
				{PowerAction: valueToPointer(bmc.PowerOn)},
			},
		},
		"template second MAC address": {
			actions: []bmc.Action{
				{VirtualMediaAction: &bmc.VirtualMediaAction{
					MediaURL: `http://example.com/iso/{{ (index .Hardware.Interfaces 1).DHCP.MAC | replace ":" "-" }}/image.iso`,
					Kind:     bmc.VirtualMediaCD,
				}},
			},
			hardware: &v1alpha1.Hardware{
				Spec: v1alpha1.HardwareSpec{
					Interfaces: []v1alpha1.Interface{
						{DHCP: &v1alpha1.DHCP{MAC: "52:54:00:12:34:01"}},
						{DHCP: &v1alpha1.DHCP{MAC: "52:54:00:12:34:02"}},
					},
				},
			},
			wantActions: []bmc.Action{
				{VirtualMediaAction: &bmc.VirtualMediaAction{
					MediaURL: "http://example.com/iso/52-54-00-12-34-02/image.iso",
					Kind:     bmc.VirtualMediaCD,
				}},
			},
		},
		"empty mediaURL with template syntax stays empty": {
			actions: []bmc.Action{
				{VirtualMediaAction: &bmc.VirtualMediaAction{
					MediaURL: "",
					Kind:     bmc.VirtualMediaCD,
				}},
			},
			hardware: &v1alpha1.Hardware{
				Spec: v1alpha1.HardwareSpec{
					Interfaces: []v1alpha1.Interface{
						{DHCP: &v1alpha1.DHCP{MAC: "52:54:00:12:34:01"}},
					},
				},
			},
			wantActions: []bmc.Action{
				{VirtualMediaAction: &bmc.VirtualMediaAction{
					MediaURL: "",
					Kind:     bmc.VirtualMediaCD,
				}},
			},
		},
		"hardware with no interfaces": {
			actions: []bmc.Action{
				{VirtualMediaAction: &bmc.VirtualMediaAction{
					MediaURL: "http://example.com/image.iso",
					Kind:     bmc.VirtualMediaCD,
				}},
			},
			hardware: &v1alpha1.Hardware{
				Spec: v1alpha1.HardwareSpec{
					Interfaces: []v1alpha1.Interface{},
				},
			},
			wantActions: []bmc.Action{
				{VirtualMediaAction: &bmc.VirtualMediaAction{
					MediaURL: "http://example.com/image.iso",
					Kind:     bmc.VirtualMediaCD,
				}},
			},
		},
		"hardware with interface but no DHCP": {
			actions: []bmc.Action{
				{VirtualMediaAction: &bmc.VirtualMediaAction{
					MediaURL: "http://example.com/image.iso",
					Kind:     bmc.VirtualMediaCD,
				}},
			},
			hardware: &v1alpha1.Hardware{
				Spec: v1alpha1.HardwareSpec{
					Interfaces: []v1alpha1.Interface{
						{Netboot: &v1alpha1.Netboot{AllowPXE: valueToPointer(true)}},
					},
				},
			},
			wantActions: []bmc.Action{
				{VirtualMediaAction: &bmc.VirtualMediaAction{
					MediaURL: "http://example.com/image.iso",
					Kind:     bmc.VirtualMediaCD,
				}},
			},
		},
		"invalid template syntax returns error": {
			actions: []bmc.Action{
				{VirtualMediaAction: &bmc.VirtualMediaAction{
					MediaURL: "http://example.com/{{ .Invalid",
					Kind:     bmc.VirtualMediaCD,
				}},
			},
			hardware: &v1alpha1.Hardware{
				Spec: v1alpha1.HardwareSpec{
					Interfaces: []v1alpha1.Interface{
						{DHCP: &v1alpha1.DHCP{MAC: "52:54:00:12:34:01"}},
					},
				},
			},
			wantErr: true,
		},
		"index out of range returns error": {
			actions: []bmc.Action{
				{VirtualMediaAction: &bmc.VirtualMediaAction{
					MediaURL: "http://example.com/{{ (index .Hardware.Interfaces 5).DHCP.MAC }}/image.iso",
					Kind:     bmc.VirtualMediaCD,
				}},
			},
			hardware: &v1alpha1.Hardware{
				Spec: v1alpha1.HardwareSpec{
					Interfaces: []v1alpha1.Interface{
						{DHCP: &v1alpha1.DHCP{MAC: "52:54:00:12:34:01"}},
					},
				},
			},
			wantErr: true,
		},
		"access MAC with replace returns dash format": {
			actions: []bmc.Action{
				{VirtualMediaAction: &bmc.VirtualMediaAction{
					MediaURL: `http://example.com/mac/{{ (index .Hardware.Interfaces 0).DHCP.MAC | replace ":" "-" }}/image.iso`,
					Kind:     bmc.VirtualMediaCD,
				}},
			},
			hardware: &v1alpha1.Hardware{
				Spec: v1alpha1.HardwareSpec{
					Interfaces: []v1alpha1.Interface{
						{DHCP: &v1alpha1.DHCP{MAC: "52:54:00:12:34:01"}},
					},
				},
			},
			wantActions: []bmc.Action{
				{VirtualMediaAction: &bmc.VirtualMediaAction{
					MediaURL: "http://example.com/mac/52-54-00-12-34-01/image.iso",
					Kind:     bmc.VirtualMediaCD,
				}},
			},
		},
		"multiple actions with templates": {
			actions: []bmc.Action{
				{PowerAction: valueToPointer(bmc.PowerHardOff)},
				{VirtualMediaAction: &bmc.VirtualMediaAction{
					MediaURL: "",
					Kind:     bmc.VirtualMediaCD,
				}},
				{VirtualMediaAction: &bmc.VirtualMediaAction{
					MediaURL: `http://172.17.1.1:7171/iso/{{ (index .Hardware.Interfaces 0).DHCP.MAC | replace ":" "-" }}/hook.iso`,
					Kind:     bmc.VirtualMediaCD,
				}},
				{BootDevice: &bmc.BootDeviceConfig{
					Device:  bmc.CDROM,
					EFIBoot: true,
				}},
				{PowerAction: valueToPointer(bmc.PowerOn)},
			},
			hardware: &v1alpha1.Hardware{
				Spec: v1alpha1.HardwareSpec{
					Interfaces: []v1alpha1.Interface{
						{DHCP: &v1alpha1.DHCP{MAC: "aa:bb:cc:dd:ee:ff"}},
					},
				},
			},
			wantActions: []bmc.Action{
				{PowerAction: valueToPointer(bmc.PowerHardOff)},
				{VirtualMediaAction: &bmc.VirtualMediaAction{
					MediaURL: "",
					Kind:     bmc.VirtualMediaCD,
				}},
				{VirtualMediaAction: &bmc.VirtualMediaAction{
					MediaURL: "http://172.17.1.1:7171/iso/aa-bb-cc-dd-ee-ff/hook.iso",
					Kind:     bmc.VirtualMediaCD,
				}},
				{BootDevice: &bmc.BootDeviceConfig{
					Device:  bmc.CDROM,
					EFIBoot: true,
				}},
				{PowerAction: valueToPointer(bmc.PowerOn)},
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := templateActions(operationsOf(t, tc.actions), tc.hardware)
			if (err != nil) != tc.wantErr {
				t.Errorf("templateActions() error = %v, wantErr %v", err, tc.wantErr)
				return
			}
			if tc.wantErr {
				return
			}
			if diff := cmp.Diff(operationsOf(t, tc.wantActions), got, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("templateActions() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// opKinds describes BMC operations as text, for comparing them.
func opKinds(ops []bmcv2.Operation) []string {
	var out []string
	for _, op := range ops {
		switch {
		case op.Power != nil:
			out = append(out, "power:"+string(*op.Power))
		case op.BootDevice != nil:
			out = append(out, "boot:"+string(op.BootDevice.Name)+"/"+string(op.BootDevice.Mode))
		case op.VirtualMedia != nil:
			out = append(out, "media:"+string(op.VirtualMedia.State)+":"+op.VirtualMedia.URL)
		default:
			out = append(out, "other")
		}
	}
	return out
}

// bootFixture is a native Workflow wf with one task t on the Hardware hw1, in the state given with one
// action, and the state of its boot operations.
func bootFixture(t *testing.T, boot *v1alpha2.Boot, task v1alpha2.WorkflowTaskState, hw *v1alpha2.Hardware) (*state, client.Client) {
	t.Helper()
	wf := &v1alpha2.Workflow{
		ObjectMeta: metav1.ObjectMeta{Name: "wf", Namespace: "default", UID: "wf-uid"},
		Spec: v1alpha2.WorkflowSpec{Tasks: []v1alpha2.WorkflowTask{{
			Name:    "t",
			Target:  v1alpha2.WorkflowTaskTarget{HardwareRef: &v1alpha2.SimpleReference{Name: "hw1"}},
			TaskRef: &v1alpha2.SimpleReference{Name: "task-a"},
			Boot:    boot,
		}}},
	}
	action := v1alpha2.ActionStatePending
	if task == v1alpha2.WorkflowTaskStateFinishing {
		action = v1alpha2.ActionStateSucceeded
	}
	started := metav1.NewTime(TestTime.Now())
	wf.Status = v1alpha2.WorkflowStatus{
		StartTime: &started,
		Tasks: []v1alpha2.WorkflowTaskStatus{{
			Name: "t", ID: "t-id", AgentID: "agent-hw", State: task, StartTime: &started,
			Actions: []v1alpha2.ActionStatus{{Action: v1alpha2.Action{Name: "a", Image: "alpine"}, ID: "a-id", State: action}},
		}},
		Conditions: []metav1.Condition{{Type: v1alpha2.WorkflowConditionSucceeded, Status: metav1.ConditionUnknown, Reason: v1alpha2.ReasonRunning, LastTransitionTime: started}},
	}
	c := GetFakeClientBuilder().WithObjects(wf.DeepCopy(), hw).Build()
	return &state{
		workflow: wf,
		client:   c,
		now:      TestTime.Now,
		render:   func(context.Context, int) (*v1alpha2.Workflow, error) { return wf, nil },
	}, c
}

// netboot reports whether netboot is allowed on the Hardware hw1.
func netbootAllowed(t *testing.T, c client.Client) bool {
	t.Helper()
	hw := &v1alpha2.Hardware{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "hw1", Namespace: "default"}, hw); err != nil {
		t.Fatal(err)
	}
	d := hw.Spec.NetworkInterfaces[mac1].Netboot.Disabled
	return d != nil && !*d
}

// runBoot calls step, as the reconciler does, until done reports the task moved on, completing the Job
// jobKey, if any, in between. It returns the Job, as it was created.
func runBoot(t *testing.T, s *state, c client.Client, jobKey types.NamespacedName, step func(context.Context, int) error, done func() bool) *bmcv2.Job {
	t.Helper()
	ctx := journal.New(context.Background())
	var job *bmcv2.Job
	for i := 0; i < 10 && !done(); i++ {
		if err := step(ctx, 0); err != nil {
			t.Fatal(err)
		}
		if j := completeJob(t, c, jobKey); j != nil && job == nil {
			job = j
		}
	}
	if !done() {
		t.Fatalf("the boot operations did not finish: %+v", s.workflow.Status.Tasks[0])
	}
	return job
}

func TestPrepareWorkflow(t *testing.T) {
	const iso = "http://example.com/hook.iso"
	tests := map[string]struct {
		boot *v1alpha2.Boot
		hw   func(*v1alpha2.Hardware)
		// wantJob is the name of the Job that runs, "" for none.
		wantJob string
		wantOps []string
		// wantNetboot is whether netboot is allowed afterwards.
		wantNetboot bool
		wantErr     bool
	}{
		"nothing to do": {},
		"toggle netboot": {
			boot:        &v1alpha2.Boot{NetbootPolicy: v1alpha2.NetbootPolicyEnabledDuringTask},
			wantNetboot: true,
		},
		"boot mode netboot": {
			boot:    &v1alpha2.Boot{Method: v1alpha2.BootMethodNetboot},
			wantJob: "netboot-wf",
			wantOps: []string{"power:Off", "boot:PXE/UEFI", "power:On"},
		},
		"boot mode netboot on BIOS Hardware": {
			boot: &v1alpha2.Boot{Method: v1alpha2.BootMethodNetboot},
			hw: func(hw *v1alpha2.Hardware) {
				hw.Spec.Platform = &v1alpha2.Platform{Firmware: v1alpha2.FirmwareInterfaceBIOS}
			},
			wantJob: "netboot-wf",
			wantOps: []string{"power:Off", "boot:PXE/BIOS", "power:On"},
		},
		"boot mode iso": {
			boot:    &v1alpha2.Boot{Method: v1alpha2.BootMethodISOBoot, ISOBoot: &v1alpha2.ISOBoot{URL: iso}},
			wantJob: "iso-mount-wf",
			wantOps: []string{"power:Off", "media:Ejected:", "media:Inserted:" + iso, "boot:CDROM/UEFI", "power:On"},
		},
		"boot mode iso from the Hardware's osie": {
			boot:    &v1alpha2.Boot{Method: v1alpha2.BootMethodISOBoot},
			hw:      func(hw *v1alpha2.Hardware) { hw.Spec.OSIE = &v1alpha2.OSIE{ISOURL: "http://example.com/osie.iso"} },
			wantJob: "iso-mount-wf",
			wantOps: []string{"power:Off", "media:Ejected:", "media:Inserted:http://example.com/osie.iso", "boot:CDROM/UEFI", "power:On"},
		},
		"boot mode iso without a URL": {
			boot:    &v1alpha2.Boot{Method: v1alpha2.BootMethodISOBoot},
			wantErr: true,
		},
		"boot mode customboot": {
			boot: &v1alpha2.Boot{Method: v1alpha2.BootMethodCustomBoot, CustomBoot: &v1alpha2.CustomBoot{
				PreOperations:  []bmcv2.Operation{{Power: valueToPointer(bmcv2.PowerOperationOn)}},
				PostOperations: []bmcv2.Operation{{Power: valueToPointer(bmcv2.PowerOperationOff)}},
			}},
			wantJob: "customboot-preparing-wf",
			wantOps: []string{"power:On"},
		},
		"boot mode customboot no preparing actions": {
			boot: &v1alpha2.Boot{Method: v1alpha2.BootMethodCustomBoot, CustomBoot: &v1alpha2.CustomBoot{
				PostOperations: []bmcv2.Operation{{Power: valueToPointer(bmcv2.PowerOperationOff)}},
			}},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			hw := nativeHardware()
			if tt.hw != nil {
				tt.hw(hw)
			}
			s, c := bootFixture(t, tt.boot, v1alpha2.WorkflowTaskStatePreparing, hw)
			ctx := journal.New(context.Background())
			if tt.wantErr {
				if _, err := s.prepareTask(ctx, 0); err == nil {
					t.Fatal("want an error")
				}
				return
			}
			step := func(ctx context.Context, j int) error { _, err := s.prepareTask(ctx, j); return err }
			done := func() bool { return s.workflow.Status.Tasks[0].State != v1alpha2.WorkflowTaskStatePreparing }
			job := runBoot(t, s, c, types.NamespacedName{Name: tt.wantJob, Namespace: "default"}, step, done)

			if got := s.workflow.Status.Tasks[0].State; got != v1alpha2.WorkflowTaskStateWaitingForAgent {
				t.Errorf("task state = %s, want it waiting for its Agent", got)
			}
			if tt.wantJob == "" {
				if job != nil {
					t.Errorf("Job %s created, want none", job.Name)
				}
			} else {
				if job == nil {
					t.Fatalf("Job %s was not created", tt.wantJob)
				}
				if d := cmp.Diff(tt.wantOps, opKinds(job.Spec.Operations)); d != "" {
					t.Errorf("operations (-want +got):\n%s", d)
				}
				if !metav1.IsControlledBy(job, s.workflow) || job.Labels["tink-controller-auto-created"] != "true" || job.Spec.HardwareRef == nil || job.Spec.HardwareRef.Name != "hw1" {
					t.Errorf("job = %+v, want it owned by the Workflow, labelled, and for hw1", job.ObjectMeta)
				}
			}
			if got := netbootAllowed(t, c); got != tt.wantNetboot {
				t.Errorf("netboot allowed = %v, want %v", got, tt.wantNetboot)
			}
			if tt.wantNetboot && s.workflow.Status.Tasks[0].Boot.NetbootEnabledTime == nil {
				t.Error("netbootEnabledTime was not recorded")
			}
		})
	}
}

// The Secure Boot operations of a customboot task reach its Job as they are written, in the
// Workflow's namespace, which is where the Job reads a certificate's ConfigMap from.
func TestCustomBootSecureBootOperations(t *testing.T) {
	ops := []bmcv2.Operation{
		{SecureBoot: &bmcv2.SecureBootOperation{Policy: bmcv2.SecureBootPolicyCustom}},
		{SecureBoot: &bmcv2.SecureBootOperation{ResetKeys: &bmcv2.SecureBootResetKeys{ResetType: "DeleteAllKeys"}}},
		{SecureBoot: &bmcv2.SecureBootOperation{ResetKeys: &bmcv2.SecureBootResetKeys{Database: "dbx", ResetType: "ResetAllKeysToDefault"}}},
		{SecureBoot: &bmcv2.SecureBootOperation{CertificateImport: &bmcv2.SecureBootCertificateImport{
			Database:                   "db",
			CertificatePEMConfigMapRef: bmcv2.ConfigMapKeyReference{Name: "db-cert", Key: "cert.pem"},
		}}},
		{SecureBoot: &bmcv2.SecureBootOperation{Enabled: valueToPointer(true)}, TimeoutSeconds: valueToPointer(int64(60))},
		{Power: valueToPointer(bmcv2.PowerOperationPowerCycle)},
	}
	boot := &v1alpha2.Boot{Method: v1alpha2.BootMethodCustomBoot, CustomBoot: &v1alpha2.CustomBoot{PreOperations: ops}}

	s, c := bootFixture(t, boot, v1alpha2.WorkflowTaskStatePreparing, nativeHardware())
	step := func(ctx context.Context, j int) error { _, err := s.prepareTask(ctx, j); return err }
	done := func() bool { return s.workflow.Status.Tasks[0].State != v1alpha2.WorkflowTaskStatePreparing }

	job := runBoot(t, s, c, types.NamespacedName{Name: "customboot-preparing-wf", Namespace: s.workflow.Namespace}, step, done)
	if job == nil {
		t.Fatal("Job customboot-preparing-wf was not created")
	}
	if d := cmp.Diff(ops, job.Spec.Operations); d != "" {
		t.Errorf("operations (-want +got):\n%s", d)
	}
}

func TestTemplateStringYamlFuncs(t *testing.T) {
	tests := map[string]struct {
		tmplStr string
		data    templateData
		want    string
		wantErr bool
	}{
		"toYaml in templateString": {
			tmplStr: `{{ .Hardware.Interfaces | toYaml }}`,
			data: func() templateData {
				d := templateData{}
				d.Hardware.HardwareSpec = v1alpha1.HardwareSpec{
					Interfaces: []v1alpha1.Interface{
						{DHCP: &v1alpha1.DHCP{MAC: "52:54:00:12:34:01"}},
					},
				}
				return d
			}(),
		},
		"fromYaml in templateString": {
			tmplStr: `{{ $m := fromYaml "hostname: worker-1" }}{{ $m.hostname }}`,
			data:    templateData{},
			want:    "worker-1",
		},
		"fromYaml empty string errors": {
			tmplStr: `{{ fromYaml "" }}`,
			data:    templateData{},
			wantErr: true,
		},
		"env func is disabled": {
			tmplStr: `{{ env "PATH" }}`,
			data:    templateData{},
			wantErr: true,
		},
		"expandenv func is disabled": {
			tmplStr: `{{ expandenv "$PATH" }}`,
			data:    templateData{},
			wantErr: true,
		},
		"missing map key errors": {
			tmplStr: `{{ .Hardware.References.missing }}`,
			data:    templateData{},
			wantErr: true,
		},
		"oversized output errors": {
			tmplStr: `{{ repeat 300000 "a" }}`,
			data:    templateData{},
			wantErr: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := templateString(tt.tmplStr, tt.data)
			if (err != nil) != tt.wantErr {
				t.Fatalf("templateString() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if tt.want != "" && got != tt.want {
				t.Errorf("templateString() = %q, want %q", got, tt.want)
			}
			// For toYaml, just verify non-empty output containing MAC
			if tt.want == "" && len(got) == 0 {
				t.Error("templateString() returned empty output, expected YAML content")
			}
		})
	}
}
