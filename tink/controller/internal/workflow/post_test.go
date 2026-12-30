package workflow

import (
	"context"
	"testing"

	"github.com/google/go-cmp/cmp"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	bmcv2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"github.com/tinkerbell/tinkerbell/tink/internal/engine"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestPostActions(t *testing.T) {
	const iso = "http://example.com/hook.iso"
	tests := map[string]struct {
		boot *v1alpha2.Boot
		// netbootWasAllowed is whether the task allowed netboot before it ran.
		netbootWasAllowed bool
		wantJob           string
		wantOps           []string
	}{
		"nothing to do": {},
		"toggle netboot false": {
			boot:              &v1alpha2.Boot{NetbootPolicy: v1alpha2.NetbootPolicyEnabledDuringTask},
			netbootWasAllowed: true,
		},
		"boot mode netboot needs nothing undone": {
			boot: &v1alpha2.Boot{Method: v1alpha2.BootMethodNetboot},
		},
		"boot mode iso ejects the ISO": {
			boot:    &v1alpha2.Boot{Method: v1alpha2.BootMethodISOBoot, ISOBoot: &v1alpha2.ISOBoot{URL: iso}},
			wantJob: "iso-eject-wf",
			wantOps: []string{"media:Ejected:"},
		},
		"boot mode customboot": {
			boot: &v1alpha2.Boot{Method: v1alpha2.BootMethodCustomBoot, CustomBoot: &v1alpha2.CustomBoot{
				PreOperations:  []bmcv2.Operation{{Power: valueToPointer(bmcv2.PowerOperationOn)}},
				PostOperations: []bmcv2.Operation{{Power: valueToPointer(bmcv2.PowerOperationOff)}},
			}},
			wantJob: "customboot-post-wf",
			wantOps: []string{"power:Off"},
		},
		"boot mode customboot no post actions": {
			boot: &v1alpha2.Boot{Method: v1alpha2.BootMethodCustomBoot, CustomBoot: &v1alpha2.CustomBoot{
				PreOperations: []bmcv2.Operation{{Power: valueToPointer(bmcv2.PowerOperationOn)}},
			}},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			hw := nativeHardware()
			if tt.netbootWasAllowed {
				hw.Spec.NetworkInterfaces[mac1].Netboot.Disabled = valueToPointer(false)
			}
			s, c := bootFixture(t, tt.boot, v1alpha2.WorkflowTaskStateFinishing, hw)
			if tt.netbootWasAllowed {
				enabled := metav1.NewTime(TestTime.BeforeSec(30))
				s.workflow.Status.Tasks[0].Boot = &v1alpha2.BootStatus{NetbootEnabledTime: &enabled}
			}
			step := func(ctx context.Context, j int) error { _, err := s.finishTask(ctx, j); return err }
			done := func() bool { return s.workflow.Status.Tasks[0].State != v1alpha2.WorkflowTaskStateFinishing }
			job := runBoot(t, s, c, types.NamespacedName{Name: tt.wantJob, Namespace: "default"}, step, done)

			if got := s.workflow.Status.Tasks[0].State; got != v1alpha2.WorkflowTaskStateSucceeded {
				t.Errorf("task state = %s, want succeeded", got)
			}
			if !engine.Succeeded(s.workflow) {
				t.Errorf("Succeeded = %+v, want the Workflow to finish with its only task", condition(s.workflow, v1alpha2.WorkflowConditionSucceeded))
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
			}
			if netbootAllowed(t, c) {
				t.Error("netboot is still allowed after the task")
			}
			if tt.netbootWasAllowed && s.workflow.Status.Tasks[0].Boot.NetbootDisabledTime == nil {
				t.Error("netbootDisabledTime was not recorded")
			}
		})
	}
}
