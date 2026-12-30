package workflow

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/tink/internal/engine"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// TestTime is a static time that can be used for testing.
var TestTime = NewFrozenTimeUnix(1637361793)

// renderCompatOf renders a Workflow created through v1alpha1, in v1alpha1 compatibility mode, and
// returns it with the status the rendering wrote.
func renderCompatOf(t *testing.T, r *Reconciler, wf *v1alpha1.Workflow) (*v1alpha2.Workflow, error) {
	t.Helper()
	w2 := v2Workflow(t, wf)
	// The Workflow is in the cluster, where the global_timeout of the Template is recorded.
	if err := r.client.Create(context.Background(), w2.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	if err := r.client.Get(context.Background(), client.ObjectKeyFromObject(w2), w2); err != nil {
		t.Fatal(err)
	}
	err := r.renderCompat(context.Background(), logr.Discard(), w2, metav1.NewTime(TestTime.Now()))
	return w2, err
}

func TestProcessWorkflowRenderedHardware(t *testing.T) {
	stored := &v1alpha1.Hardware{ObjectMeta: metav1.ObjectMeta{Name: "machine1", Namespace: "default"}, Spec: v1alpha1.HardwareSpec{UserData: toPtr("{{ .references.x }}")}}
	rendered := stored.DeepCopy()
	rendered.Spec.UserData = toPtr("\x30\x82\x00\xff")
	text := strings.Replace(minimalTemplate, "IMG_URL:", "LOWER: '{{ .hardware.spec.userData | b64enc }}'\n          LEGACY: '{{ .Hardware.UserData | b64enc }}'\n          IMG_URL:", 1)
	tpl := &v1alpha1.Template{ObjectMeta: metav1.ObjectMeta{Name: "debian", Namespace: "default"}, Spec: v1alpha1.TemplateSpec{Data: &text}}
	for name, tt := range map[string]struct {
		references fakeReferences
		wantErr    bool
	}{
		"rendered":     {references: fakeReferences{rendered: rendered}},
		"not rendered": {references: fakeReferences{renderErr: errors.New("not rendered")}, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := &Reconciler{client: GetFakeClientBuilder().WithObjects(v2(t, stored), tpl).Build(), references: tt.references}
			wf := &v1alpha1.Workflow{ObjectMeta: metav1.ObjectMeta{Name: "workflow", Namespace: "default"}, Spec: v1alpha1.WorkflowSpec{HardwareRef: "machine1", TemplateRef: "debian", HardwareMap: map[string]string{"device_1": "agent"}}}
			w2, err := renderCompatOf(t, r, wf)
			if tt.wantErr {
				if c := condition(w2, v1alpha2.TemplateRenderedSuccess); err == nil || c == nil || c.Status != metav1.ConditionFalse || len(w2.Status.Tasks) != 0 {
					t.Fatalf("err = %v, status = %+v; want a retried rendering failure", err, w2.Status)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := base64.StdEncoding.EncodeToString([]byte(*rendered.Spec.UserData))
			if env := w2.Status.Tasks[0].Actions[0].Env; env["LOWER"] != want || env["LEGACY"] != want {
				t.Fatalf("LOWER = %q, LEGACY = %q; want %q", env["LOWER"], env["LEGACY"], want)
			}
		})
	}
}

func TestProcessWorkflowReferences(t *testing.T) {
	tpl := `version: "0.1"
name: debian
global_timeout: 1800
tasks:
  - name: t
    worker: "{{.device_1}}"
    actions:
      - name: a
        image: "{{ .references.img.spec.image }}"
        timeout: 60`
	tests := map[string]struct {
		refs      map[string]any
		err       error
		wantImage string
		wantMsg   string
	}{
		"resolved":       {refs: map[string]any{"img": map[string]any{"spec": map[string]any{"image": "alpine"}}}, wantImage: "alpine"},
		"resolver error": {err: errors.New("reference denied"), wantMsg: "reference denied"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			var gotHW string
			r := &Reconciler{
				client: GetFakeClientBuilder().WithObjects(
					v2(t, &v1alpha1.Hardware{ObjectMeta: metav1.ObjectMeta{Name: "machine1", Namespace: "default"}}),
					&v1alpha1.Template{ObjectMeta: metav1.ObjectMeta{Name: "debian", Namespace: "default"}, Spec: v1alpha1.TemplateSpec{Data: &tpl}},
				).Build(),
				references: fakeReferences{refs: tt.refs, err: tt.err, gotHW: &gotHW},
			}
			wf := &v1alpha1.Workflow{
				ObjectMeta: metav1.ObjectMeta{Name: "debian", Namespace: "default"},
				Spec:       v1alpha1.WorkflowSpec{TemplateRef: "debian", HardwareRef: "machine1", HardwareMap: map[string]string{"device_1": "aa"}},
			}

			w2, err := renderCompatOf(t, r, wf)
			if gotHW != "machine1" {
				t.Errorf("resolver got Hardware %q, want machine1", gotHW)
			}
			if tt.wantMsg != "" {
				c := condition(w2, v1alpha2.TemplateRenderedSuccess)
				if err == nil || c == nil || !strings.Contains(c.Message, tt.wantMsg) {
					t.Fatalf("err = %v, condition = %+v, want message containing %q", err, c, tt.wantMsg)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := w2.Status.Tasks[0].Actions[0].Image; got != tt.wantImage {
				t.Errorf("image = %q, want %q", got, tt.wantImage)
			}
		})
	}
}

func TestHardwareTemplateDataBinary(t *testing.T) {
	raw := "\x30\x82\x00\xff\xfe"
	data, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&v1alpha1.Hardware{Spec: v1alpha1.HardwareSpec{UserData: &raw}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := renderTemplate("binary", `{{ .hardware.spec.userData | b64enc }}`, map[string]any{"hardware": data})
	if want := base64.StdEncoding.EncodeToString([]byte(raw)); err != nil || string(got) != want {
		t.Fatalf("render = %q, %v; want %q", got, err, want)
	}
}

func TestProcessWorkflowHardwareIntegers(t *testing.T) {
	hw := &v1alpha1.Hardware{
		ObjectMeta: metav1.ObjectMeta{Name: "machine1", Namespace: "default"},
		Status: v1alpha1.HardwareStatus{Attributes: &v1alpha1.HardwareAttributes{
			InBand: &v1alpha1.Attributes{CPU: &v1alpha1.CPU{TotalCores: 8}, Memory: &v1alpha1.Memory{TotalBytes: 9007199254740993}},
		}},
	}
	text := strings.Replace(minimalTemplate, "IMG_URL:", "BYTES: '{{ .hardware.status.attributes.inBand.memory.totalBytes }}'\n          EIGHT: '{{ eq .hardware.status.attributes.inBand.cpu.totalCores 8 }}'\n          IMG_URL:", 1)
	r := &Reconciler{
		client:     GetFakeClientBuilder().WithObjects(v2(t, hw), &v1alpha1.Template{ObjectMeta: metav1.ObjectMeta{Name: "debian", Namespace: "default"}, Spec: v1alpha1.TemplateSpec{Data: &text}}).Build(),
		references: fakeReferences{},
	}
	wf := &v1alpha1.Workflow{ObjectMeta: metav1.ObjectMeta{Name: "workflow", Namespace: "default"}, Spec: v1alpha1.WorkflowSpec{HardwareRef: "machine1", TemplateRef: "debian", HardwareMap: map[string]string{"device_1": "agent"}}}
	w2, err := renderCompatOf(t, r, wf)
	if err != nil {
		t.Fatal(err)
	}
	env := w2.Status.Tasks[0].Actions[0].Env
	if env["BYTES"] != "9007199254740993" || env["EIGHT"] != valueTrue {
		t.Fatalf("BYTES = %q, EIGHT = %q; want 9007199254740993, true", env["BYTES"], env["EIGHT"])
	}
}

func TestProcessWorkflowHardwareConversionFailure(t *testing.T) {
	hw := &v1alpha1.Hardware{ObjectMeta: metav1.ObjectMeta{Name: "machine1", Namespace: "default"}}
	tpl := &v1alpha1.Template{ObjectMeta: metav1.ObjectMeta{Name: "debian", Namespace: "default"}, Spec: v1alpha1.TemplateSpec{Data: &minimalTemplate}}
	c := fake.NewClientBuilder().WithScheme(runtimescheme).WithObjects(v2(t, hw), tpl).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			// Set after Get because the fake client cannot store FieldsV1 that is not valid JSON.
			if h, ok := obj.(*v1alpha2.Hardware); ok {
				h.ManagedFields = []metav1.ManagedFieldsEntry{{FieldsV1: &metav1.FieldsV1{Raw: []byte("invalid")}}}
			}
			return nil
		},
	}).Build()
	r := &Reconciler{client: c, references: fakeReferences{}}
	wf := &v1alpha1.Workflow{ObjectMeta: metav1.ObjectMeta{Name: "workflow", Namespace: "default"}, Spec: v1alpha1.WorkflowSpec{HardwareRef: "machine1", TemplateRef: "debian"}}
	w2, err := renderCompatOf(t, r, wf)
	if err == nil || !strings.Contains(err.Error(), "convert hardware template data") {
		t.Fatalf("err = %v, want conversion failure", err)
	}
	cond := condition(w2, v1alpha2.TemplateRenderedSuccess)
	if cond == nil || cond.Status != metav1.ConditionFalse || len(w2.Status.Tasks) != 0 || !strings.Contains(cond.Message, "error converting hardware template data") {
		t.Fatalf("conversion failure must not continue with empty data or publish tasks: %+v", w2.Status)
	}
}

var minimalTemplate = `version: "0.1"
name: debian
global_timeout: 1800
tasks:
  - name: "os-installation"
    worker: "{{.device_1}}"
    volumes:
      - /dev:/dev
      - /dev/console:/dev/console
      - /lib/firmware:/lib/firmware:ro
    actions:
      - name: "stream-debian-image"
        image: quay.io/tinkerbell-actions/image2disk:v1.0.0
        timeout: 600
        environment:
          DEST_DISK: /dev/nvme0n1
          # Tootles IP
          IMG_URL: "http://10.1.1.11:8080/debian-10-openstack-amd64.raw.gz"
          COMPRESSED: true`

var templateWithDiskTemplate = `version: "0.1"
name: debian
global_timeout: 1800
tasks:
  - name: "os-installation"
    worker: "{{.device_1}}"
    volumes:
      - /dev:/dev
      - /dev/console:/dev/console
      - /lib/firmware:/lib/firmware:ro
    actions:
      - name: "stream-debian-image"
        image: quay.io/tinkerbell-actions/image2disk:v1.0.0
        timeout: 600
        environment:
          DEST_DISK: {{ index .Hardware.Disks 0 }}
          # Tootles IP
          IMG_URL: "http://10.1.1.11:8080/debian-10-openstack-amd64.raw.gz"
          COMPRESSED: true
      - name: "action to test templating"
        image: alpine
        timeout: 600
        environment:
          USER_DATA: {{ .Hardware.UserData }}
          VENDOR_DATA: {{ .Hardware.VendorData }}
          METADATA: {{ .Hardware.Metadata.State }}`

// compatSeed is a Workflow created through v1alpha1, with its Template and Hardware.
func compatSeed(t *testing.T, tpl *string, hardwareRef string) []client.Object {
	t.Helper()
	objs := []client.Object{
		v2(t, &v1alpha1.Hardware{
			ObjectMeta: metav1.ObjectMeta{Name: "machine1", Namespace: "default"},
			Spec: v1alpha1.HardwareSpec{
				UserData: toPtr("user-data"), VendorData: toPtr("vendor-data"),
				Metadata: &v1alpha1.HardwareMetadata{State: "active"},
				Disks:    []v1alpha1.Disk{{Device: "/dev/nvme0n1"}},
				Interfaces: []v1alpha1.Interface{{
					Netboot: &v1alpha1.Netboot{AllowPXE: valueToPointer(true), AllowWorkflow: valueToPointer(true)},
					DHCP:    &v1alpha1.DHCP{Arch: "x86_64", Hostname: "sm01", MAC: "3c:ec:ef:4c:4f:54", UEFI: true},
				}},
			},
		}),
		v2(t, &v1alpha1.Workflow{
			ObjectMeta: metav1.ObjectMeta{Name: "debian", Namespace: "default"},
			Spec: v1alpha1.WorkflowSpec{
				TemplateRef: "debian", HardwareRef: hardwareRef,
				HardwareMap: map[string]string{"device_1": "3c:ec:ef:4c:4f:54"},
			},
		}),
	}
	if tpl != nil {
		objs = append(objs, &v1alpha1.Template{ObjectMeta: metav1.ObjectMeta{Name: "debian", Namespace: "default"}, Spec: v1alpha1.TemplateSpec{Data: tpl}})
	}
	return objs
}

func TestReconcile(t *testing.T) {
	malformed := "version: \"0.1\"\n\t\tname: debian\nglobal_timeout: 1800\ntasks:\n\t- name: \"os-installation\"\n\t\tworker: \"{{.device_1}}\""
	cases := []struct {
		name    string
		tpl     *string
		ref     string
		missing bool
		wantErr string
		// check inspects the Workflow after the reconcile.
		check func(t *testing.T, wf *v1alpha2.Workflow)
	}{
		{name: "DoesNotExist", missing: true},
		{
			name: "NewWorkflow", tpl: &minimalTemplate, ref: "machine1",
			check: func(t *testing.T, wf *v1alpha2.Workflow) {
				t.Helper()
				if c := condition(wf, v1alpha2.TemplateRenderedSuccess); c == nil || c.Status != metav1.ConditionTrue || c.Reason != engine.ReasonRendered {
					t.Errorf("TemplateRenderedSuccess = %+v, want True/%s", c, engine.ReasonRendered)
				}
				if c := condition(wf, v1alpha2.WorkflowConditionSucceeded); c == nil || c.Status != metav1.ConditionUnknown {
					t.Errorf("Succeeded = %+v, want Unknown", c)
				}
				if wf.Annotations[annotationGlobalTimeout] != "1800" {
					t.Errorf("global timeout annotation = %q, want 1800", wf.Annotations[annotationGlobalTimeout])
				}
				want := []v1alpha2.ActionStatus{{
					Action: v1alpha2.Action{
						Name: "stream-debian-image", Image: "quay.io/tinkerbell-actions/image2disk:v1.0.0", TimeoutSeconds: valueToPointer(int64(600)),
						Env:     map[string]string{"COMPRESSED": valueTrue, "DEST_DISK": "/dev/nvme0n1", "IMG_URL": "http://10.1.1.11:8080/debian-10-openstack-amd64.raw.gz"},
						Volumes: []v1alpha2.Volume{"/dev:/dev", "/dev/console:/dev/console", "/lib/firmware:/lib/firmware:ro"},
					},
					State: v1alpha2.ActionStatePending,
				}}
				if len(wf.Status.Tasks) != 1 {
					t.Fatalf("tasks = %+v", wf.Status.Tasks)
				}
				task := wf.Status.Tasks[0]
				if task.Name != "os-installation" || task.AgentID != "3c:ec:ef:4c:4f:54" || task.State != v1alpha2.WorkflowTaskStateWaitingForAgent {
					t.Errorf("task = %+v, want os-installation waiting for its Agent", task)
				}
				if d := cmp.Diff(want, task.Actions, ignoreIDs); d != "" {
					t.Errorf("actions (-want +got):\n%s", d)
				}
			},
		},
		{name: "MalformedWorkflow", tpl: &malformed, ref: "machine1", wantErr: "found character that cannot start any token", check: renderFailedCheck},
		{name: "MissingTemplate", ref: "machine1", wantErr: "no template found: name=debian; namespace=default", check: renderFailedCheck},
		{name: "ErrorGettingHardwareRef", tpl: &minimalTemplate, ref: "i_dont_exist", wantErr: "hardware not found: name=i_dont_exist; namespace=default", check: renderFailedCheck},
		{
			name: "SuccessWithHardwareRef", tpl: &templateWithDiskTemplate, ref: "machine1",
			check: func(t *testing.T, wf *v1alpha2.Workflow) {
				t.Helper()
				if len(wf.Status.Tasks) != 1 || len(wf.Status.Tasks[0].Actions) != 2 {
					t.Fatalf("tasks = %+v, want one with two actions", wf.Status.Tasks)
				}
				a := wf.Status.Tasks[0].Actions
				if d := cmp.Diff(map[string]string{"USER_DATA": "user-data", "VENDOR_DATA": "vendor-data", "METADATA": "active"}, a[1].Env); d != "" {
					t.Errorf("env (-want +got):\n%s", d)
				}
				if a[0].Env["DEST_DISK"] != "/dev/nvme0n1" {
					t.Errorf("DEST_DISK = %q, want /dev/nvme0n1", a[0].Env["DEST_DISK"])
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kc := GetFakeClientBuilder()
			if !tc.missing {
				kc = kc.WithObjects(compatSeed(t, tc.tpl, tc.ref)...)
			}
			r := &Reconciler{client: kc.Build(), nowFunc: TestTime.Now, references: fakeReferences{}}
			key := types.NamespacedName{Name: "debian", Namespace: "default"}
			if tc.missing {
				key.Name = "notreal"
			}
			res, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: key})
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("error = %v, want one containing %q", err, tc.wantErr)
			}
			if res != (reconcile.Result{}) {
				t.Errorf("result = %+v, want none", res)
			}
			if tc.missing {
				return
			}
			got := &v1alpha2.Workflow{}
			if err := r.client.Get(context.Background(), key, got); err != nil {
				t.Fatal(err)
			}
			tc.check(t, got)
		})
	}
}

// renderFailedCheck checks the Workflow recorded why it did not render, and published no tasks.
func renderFailedCheck(t *testing.T, wf *v1alpha2.Workflow) {
	t.Helper()
	c := condition(wf, v1alpha2.TemplateRenderedSuccess)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != v1alpha2.ReasonRenderFailed {
		t.Errorf("TemplateRenderedSuccess = %+v, want False/%s", c, v1alpha2.ReasonRenderFailed)
	}
	if len(wf.Status.Tasks) != 0 || engine.Started(wf) {
		t.Errorf("a Workflow that cannot render has no tasks and has not started: %+v", wf.Status)
	}
}

// TestTimedOutWorkflow shows the global_timeout of the Template counts from the start of the Workflow.
func TestTimedOutWorkflow(t *testing.T) {
	wf := compatSeed(t, &minimalTemplate, "machine1")
	h := newHarness(t, wf[1].(*v1alpha2.Workflow), fakeReferences{}, append(wf[:1:1], &v1alpha1.Template{ObjectMeta: metav1.ObjectMeta{Name: "debian", Namespace: "default"}, Spec: v1alpha1.TemplateSpec{Data: &minimalTemplate}})...)
	h.reconcile()
	h.agent(func(wf *v1alpha2.Workflow) { engine.Start(wf, metav1.NewTime(h.now)) })
	h.now = h.now.Add(1799 * time.Second)
	h.reconcile()
	if engine.Finished(h.get()) {
		t.Fatal("the Workflow timed out before its global_timeout")
	}
	h.now = h.now.Add(2 * time.Second)
	h.reconcile()
	got := h.get()
	if c := condition(got, v1alpha2.WorkflowConditionSucceeded); c == nil || c.Status != metav1.ConditionFalse || c.Reason != v1alpha2.ReasonTimedOut {
		t.Fatalf("Succeeded = %+v, want False/%s", c, v1alpha2.ReasonTimedOut)
	}
	if got.Status.Tasks[0].State != v1alpha2.WorkflowTaskStateFailed || got.Status.Tasks[0].Actions[0].State != v1alpha2.ActionStateFailed {
		t.Errorf("task = %+v, want it and its action failed", got.Status.Tasks[0])
	}
}

// NewFrozenTime returns a FrozenTime for a given unix second.
func NewFrozenTimeUnix(unix int64) *FrozenTime {
	return &FrozenTime{t: time.Unix(unix, 0).UTC()}
}

// FrozenTime is a type for testing out fake times.
type FrozenTime struct {
	t time.Time
}

// Now never changes.
func (f *FrozenTime) Now() time.Time { return f.t }

// Before Now() by int64 seconds.
func (f *FrozenTime) BeforeSec(s int64) time.Time {
	return f.Now().Add(time.Duration(-s) * time.Second)
}

// After Now() by int64 seconds.
func (f *FrozenTime) AfterSec(s int64) time.Time {
	return f.Now().Add(time.Duration(s) * time.Second)
}

func (f *FrozenTime) MetaV1BeforeSec(s int64) *metav1.Time {
	t := metav1.NewTime(f.BeforeSec(s))
	return &t
}

func (f *FrozenTime) MetaV1AfterSec(s int64) *metav1.Time {
	t := metav1.NewTime(f.AfterSec(s))
	return &t
}

// TestReconcileWithMultipleTasksAndAgents shows every task keeps its own Agent as the Workflow moves from
// one task to the next: the Workflow has no current Agent to update, as it had in v1alpha1.
func TestReconcileWithMultipleTasksAndAgents(t *testing.T) {
	three := `version: "0.1"
name: multi
global_timeout: 1800
tasks:
  - name: first
    worker: "{{.device_1}}"
    actions:
      - {name: a, image: alpine, timeout: 60}
  - name: second
    worker: "agent-2"
    actions:
      - {name: b, image: alpine, timeout: 60}
      - {name: c, image: alpine, timeout: 60}
  - name: third
    worker: "{{.device_1}}"
    actions:
      - {name: d, image: alpine, timeout: 60}`
	objs := compatSeed(t, &three, "machine1")
	h := newHarness(t, objs[1].(*v1alpha2.Workflow), fakeReferences{}, objs[0], &v1alpha1.Template{ObjectMeta: metav1.ObjectMeta{Name: "debian", Namespace: "default"}, Spec: v1alpha1.TemplateSpec{Data: &three}})
	h.reconcile()

	agents := func() []string {
		var out []string
		for _, tk := range h.get().Status.Tasks {
			out = append(out, tk.AgentID)
		}
		return out
	}
	want := []string{"3c:ec:ef:4c:4f:54", "agent-2", "3c:ec:ef:4c:4f:54"}
	if d := cmp.Diff(want, agents()); d != "" {
		t.Fatalf("agents (-want +got):\n%s", d)
	}
	type position struct {
		Task, Action int
	}
	var seen []position
	for range 4 {
		wf := h.get()
		j, a, ok := engine.Current(wf)
		if !ok {
			t.Fatal("the Workflow finished early")
		}
		seen = append(seen, position{j, a})
		h.agent(func(wf *v1alpha2.Workflow) { engine.Start(wf, metav1.NewTime(h.now)) })
		h.succeed()
		h.reconcile()
		if d := cmp.Diff(want, agents()); d != "" {
			t.Fatalf("agents changed (-want +got):\n%s", d)
		}
	}
	if d := cmp.Diff([]position{{0, 0}, {1, 0}, {1, 1}, {2, 0}}, seen); d != "" {
		t.Errorf("progress (-want +got):\n%s", d)
	}
	got := h.get()
	if !engine.Succeeded(got) {
		t.Errorf("Succeeded = %+v, want the Workflow succeeded", condition(got, v1alpha2.WorkflowConditionSucceeded))
	}
}
