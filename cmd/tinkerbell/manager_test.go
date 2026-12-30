package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	bmcv1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	bmcv1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"github.com/tinkerbell/tinkerbell/cmd/tinkerbell/flag"
	"github.com/tinkerbell/tinkerbell/crd"
	"github.com/tinkerbell/tinkerbell/rufio"
	"github.com/tinkerbell/tinkerbell/tink/controller"
	coordinationv1 "k8s.io/api/coordination/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
)

// The scheme has to know both versions of every convertible kind, for the webhook: a manager built
// on a scheme without one of them fails when it is set up.
func TestManagerScheme(t *testing.T) {
	scheme, err := managerScheme()
	if err != nil {
		t.Fatal(err)
	}
	for _, gvk := range []schema.GroupVersionKind{
		v1alpha1.GroupVersion.WithKind("Hardware"),
		v1alpha2.GroupVersion.WithKind("Hardware"),
		v1alpha1.GroupVersion.WithKind("Workflow"),
		v1alpha2.GroupVersion.WithKind("Workflow"),
		bmcv1alpha1.GroupVersion.WithKind("Job"),
		bmcv1alpha2.GroupVersion.WithKind("Job"),
	} {
		if !scheme.Recognizes(gvk) {
			t.Errorf("the scheme does not know %s", gvk)
		}
	}
}

// TestConversionWebhook serves the conversion webhook to a real API server, which has to call it
// to serve a Hardware in a version other than the one it was written in. Set KUBEBUILDER_ASSETS to
// the directory with the etcd and kube-apiserver binaries; without it the test is skipped.
func TestConversionWebhook(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set")
	}
	scheme, err := managerScheme()
	if err != nil {
		t.Fatal(err)
	}
	merged, err := crd.Merge(crd.TinkerbellDefaults, crd.TinkerbellV1Alpha2)
	if err != nil {
		t.Fatal(err)
	}
	var crds []*apiextensionsv1.CustomResourceDefinition
	for name, raw := range merged {
		c := &apiextensionsv1.CustomResourceDefinition{}
		if err := yaml.UnmarshalStrict(raw, c); err != nil {
			t.Fatalf("failed to decode CRD %s: %v", name, err)
		}
		crds = append(crds, c)
	}
	// With the scheme, envtest points the CRDs of convertible kinds at a webhook served locally,
	// as the Helm chart does in a cluster.
	env := &envtest.Environment{CRDInstallOptions: envtest.CRDInstallOptions{CRDs: crds, Scheme: scheme}}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("failed to start the API server: %v", err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Errorf("failed to stop the API server: %v", err)
		}
	})

	served := env.WebhookInstallOptions
	// The webhook alone.
	mgr, err := newControllerManager(context.Background(), cfg, logr.Discard(), controllerManagerConfig{
		webhook: flag.WebhookConfig{CertPath: served.LocalServingCertDir, Port: served.LocalServingPort},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() { stopped <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-stopped; err != nil {
			t.Errorf("the webhook manager failed: %v", err)
		}
	})

	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	const mac = "52:54:00:00:00:01"
	key := client.ObjectKey{Namespace: "default", Name: "machine"}
	old := &v1alpha1.Hardware{
		ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name},
		Spec:       v1alpha1.HardwareSpec{Interfaces: []v1alpha1.Interface{{DHCP: &v1alpha1.DHCP{MAC: mac}}}},
	}
	// Storing a v1alpha1 object takes the webhook, which is still starting.
	if err := wait.PollUntilContextTimeout(ctx, 200*time.Millisecond, 30*time.Second, true, func(ctx context.Context) (bool, error) {
		err = c.Create(ctx, old.DeepCopy())
		return err == nil, nil
	}); err != nil {
		t.Fatalf("failed to create a v1alpha1 Hardware: %v", err)
	}

	stored := &v1alpha2.Hardware{}
	if err := c.Get(ctx, key, stored); err != nil {
		t.Fatalf("failed to get the Hardware as v1alpha2: %v", err)
	}
	if _, ok := stored.Spec.NetworkInterfaces[mac]; !ok {
		t.Errorf("v1alpha2 network interfaces = %v, want one for %s", stored.Spec.NetworkInterfaces, mac)
	}

	back := &v1alpha1.Hardware{}
	if err := c.Get(ctx, key, back); err != nil {
		t.Fatalf("failed to get the Hardware as v1alpha1: %v", err)
	}
	if len(back.Spec.Interfaces) != 1 || back.Spec.Interfaces[0].DHCP == nil || back.Spec.Interfaces[0].DHCP.MAC != mac {
		t.Errorf("v1alpha1 interfaces = %+v, want the one it was created with", back.Spec.Interfaces)
	}
}

func TestControllerManagerLeaderElection(t *testing.T) {
	tink := func(enabled bool, namespace string) *controller.Config {
		return controller.NewConfig(controller.WithEnableLeaderElection(enabled), controller.WithLeaderElectionNamespace(namespace))
	}
	bmc := func(enabled bool, namespace string) *rufio.Config {
		return rufio.NewConfig(rufio.WithEnableLeaderElection(enabled), rufio.WithLeaderElectionNamespace(namespace))
	}
	tests := map[string]struct {
		tink    *controller.Config
		rufio   *rufio.Config
		want    leaderElection
		wantErr bool
	}{
		"nothing registered":                {},
		"neither asks":                      {tink: tink(false, "tink"), rufio: bmc(false, "tink")},
		"both ask":                          {tink: tink(true, "tink"), rufio: bmc(true, "tink"), want: leaderElection{true, tinkControllerLease, "tink"}},
		"both ask, for another namespace":   {tink: tink(true, "tink"), rufio: bmc(true, "bmc"), wantErr: true},
		"the Tink controller asks":          {tink: tink(true, "tink"), rufio: bmc(false, "bmc"), want: leaderElection{true, tinkControllerLease, "tink"}},
		"Rufio asks":                        {tink: tink(false, "tink"), rufio: bmc(true, "bmc"), want: leaderElection{true, rufioLease, "bmc"}},
		"the Tink controller alone":         {tink: tink(true, "tink"), want: leaderElection{true, tinkControllerLease, "tink"}},
		"Rufio alone":                       {rufio: bmc(true, "bmc"), want: leaderElection{true, rufioLease, "bmc"}},
		"the pod's namespace, when unnamed": {tink: tink(true, ""), rufio: bmc(true, ""), want: leaderElection{true, tinkControllerLease, ""}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := controllerManagerConfig{tinkController: tt.tink, rufio: tt.rufio}.leaderElection()
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, want one: %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("leader election = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestControllerManagerNeeded(t *testing.T) {
	if (controllerManagerConfig{}).needed() {
		t.Error("a manager is needed for nothing")
	}
	for name, c := range map[string]controllerManagerConfig{
		"the Tink controller": {tinkController: controller.NewConfig()},
		"Rufio":               {rufio: rufio.NewConfig()},
		"the webhook":         {webhook: flag.WebhookConfig{CertPath: "/certs"}},
	} {
		if !c.needed() {
			t.Errorf("no manager for %s", name)
		}
	}
}

func TestControllerManagers(t *testing.T) {
	type manager struct {
		name               string
		webhook, tink, bmc bool
		election           leaderElection
		namespaces         int
	}
	tink := controller.NewConfig(controller.WithEnableLeaderElection(true), controller.WithLeaderElectionNamespace("tink"))
	bmc := rufio.NewConfig(rufio.WithEnableLeaderElection(true), rufio.WithLeaderElectionNamespace("bmc"))
	sameNamespace := rufio.NewConfig(rufio.WithEnableLeaderElection(true), rufio.WithLeaderElectionNamespace("tink"))
	hook := flag.WebhookConfig{CertPath: "/certs"}
	tests := map[string]struct {
		config controllerManagerConfig
		shared bool
		want   []manager
	}{
		"one manager for everything": {
			config: controllerManagerConfig{namespaces: []string{"a", "b"}, webhook: hook, tinkController: tink, rufio: sameNamespace},
			shared: true,
			want:   []manager{{sharedManager, true, true, true, leaderElection{true, tinkControllerLease, "tink"}, 2}},
		},
		"one manager for nothing": {
			shared: true,
		},
		"a manager each": {
			config: controllerManagerConfig{namespaces: []string{"a", "b"}, webhook: hook, tinkController: tink, rufio: bmc},
			want: []manager{
				{apiVersionsManager, true, false, false, leaderElection{}, 2},
				{tinkControllerManager, false, true, false, leaderElection{true, tinkControllerLease, "tink"}, 2},
				{rufioManager, false, false, true, leaderElection{true, rufioLease, "bmc"}, 2},
			},
		},
		"a manager each, for the Tink controller alone": {
			config: controllerManagerConfig{tinkController: tink},
			want:   []manager{{tinkControllerManager, false, true, false, leaderElection{true, tinkControllerLease, "tink"}, 0}},
		},
		"a manager each, for Rufio and the webhook": {
			config: controllerManagerConfig{webhook: hook, rufio: bmc},
			want: []manager{
				{apiVersionsManager, true, false, false, leaderElection{}, 0},
				{rufioManager, false, false, true, leaderElection{true, rufioLease, "bmc"}, 0},
			},
		},
		"a manager each, for nothing": {},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			var got []manager
			for _, m := range tt.config.managers(tt.shared) {
				election, err := m.leaderElection()
				if err != nil {
					t.Fatalf("leader election of %s: %v", m.name, err)
				}
				got = append(got, manager{
					m.name, m.webhook.CertPath != "", m.tinkController != nil, m.rufio != nil, election, len(m.namespaces),
				})
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("managers = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestControllerManagerLogger(t *testing.T) {
	var names []string
	base := funcr.New(func(prefix, _ string) { names = append(names, prefix) }, funcr.Options{})
	config := controllerManagerConfig{
		webhook:        flag.WebhookConfig{CertPath: "/certs"},
		tinkController: controller.NewConfig(), tinkControllerLog: base.WithName("tink"),
		rufio: rufio.NewConfig(), rufioLog: base.WithName("bmc"),
	}
	for _, shared := range []bool{true, false} {
		for _, m := range config.managers(shared) {
			m.logger(base).Info("named")
		}
	}
	if want := []string{sharedManager, apiVersionsManager, "tink", "bmc"}; !slices.Equal(names, want) {
		t.Errorf("the managers log as %v, want %v", names, want)
	}
}

// noReferences resolves nothing: the test runs no Workflow.
type noReferences struct{}

func (noReferences) RenderedHardwareV1Alpha1(_ context.Context, hw *v1alpha1.Hardware) (*v1alpha1.Hardware, error) {
	return hw, nil
}

func (noReferences) RenderedHardware(_ context.Context, hw *v1alpha2.Hardware) (*v1alpha2.Hardware, error) {
	return hw, nil
}

func (noReferences) ResolveReferencesFor(context.Context, types.NamespacedName, map[string]v1alpha2.Reference) (map[string]any, error) {
	return map[string]any{}, nil
}

// TestControllerManagerRunsEverything registers all that Tinkerbell has for a manager, as the command
// does, and starts it against a real API server: the conversion webhook and the controllers of the
// Tink controller and Rufio. With one manager they share its scheme, its cache and
// its leader election; with a manager each, the Tink controller and Rufio elect a leader each. Set
// KUBEBUILDER_ASSETS to the directory with the etcd and kube-apiserver binaries; without it the test
// is skipped.
func TestControllerManagerRunsEverything(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set")
	}
	t.Run("in one manager", func(t *testing.T) { runEverything(t, true) })
	t.Run("in a manager each", func(t *testing.T) { runEverything(t, false) })
}

// runEverything is TestControllerManagerRunsEverything for one manager (shared) or for a manager each.
func runEverything(t *testing.T, shared bool) { //nolint:thelper // the test itself, run twice.
	scheme, err := managerScheme()
	if err != nil {
		t.Fatal(err)
	}
	merged, err := crd.Merge(crd.TinkerbellDefaults, crd.TinkerbellV1Alpha2)
	if err != nil {
		t.Fatal(err)
	}
	var crds []*apiextensionsv1.CustomResourceDefinition
	for name, raw := range merged {
		c := &apiextensionsv1.CustomResourceDefinition{}
		if err := yaml.UnmarshalStrict(raw, c); err != nil {
			t.Fatalf("failed to decode CRD %s: %v", name, err)
		}
		crds = append(crds, c)
	}
	env := &envtest.Environment{
		CRDInstallOptions: envtest.CRDInstallOptions{CRDs: crds, Scheme: scheme},
		// The configuration `make manifests` generates for the Helm chart, pointed at the webhook server
		// of this test as the chart points it at the Service of a release.
		WebhookInstallOptions: envtest.WebhookInstallOptions{Paths: []string{filepath.Join("..", "..", "helm", "tinkerbell", "files", "webhooks")}},
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("failed to start the API server: %v", err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Errorf("failed to stop the API server: %v", err)
		}
	})

	served := env.WebhookInstallOptions
	tink := controller.NewConfig(controller.WithLeaderElectionNamespace("default"), controller.WithReferenceResolver(noReferences{}))
	// In the one manager Rufio does not wait for a leader, so its controllers run whoever leads. With a
	// manager of its own it elects one, with a Lease in another namespace than the Tink controller's.
	bmc := rufio.NewConfig(rufio.WithEnableLeaderElection(!shared), rufio.WithLeaderElectionNamespace("kube-system"), rufio.WithBmcConnectTimeout(time.Second))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	managers := controllerManagerConfig{
		webhook:        flag.WebhookConfig{CertPath: served.LocalServingCertDir, Port: served.LocalServingPort},
		tinkController: tink, tinkControllerLog: logr.Discard(),
		rufio: bmc, rufioLog: logr.Discard(),
		// The two subtests register the same controllers in one process.
		skipNameValidation: true,
	}.managers(shared)
	if want := map[bool]int{true: 1, false: 3}[shared]; len(managers) != want {
		t.Fatalf("%d managers, want %d", len(managers), want)
	}
	for _, m := range managers {
		mgr, err := newControllerManager(ctx, cfg, logr.Discard(), m)
		if err != nil {
			t.Fatalf("failed to create the manager %s: %v", m.name, err)
		}
		stopped := make(chan error, 1)
		go func() { stopped <- mgr.Start(ctx) }()
		t.Cleanup(func() {
			cancel()
			if err := <-stopped; err != nil {
				t.Errorf("the manager %s failed: %v", m.name, err)
			}
		})
	}

	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	eventually := func(what string, done func(ctx context.Context) bool) {
		t.Helper()
		if err := wait.PollUntilContextTimeout(ctx, 200*time.Millisecond, time.Minute, true, func(ctx context.Context) (bool, error) {
			return done(ctx), nil
		}); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}

	// One leader election, with the Lease of the Tink controller's manager, or one for each.
	held := func(namespace, name string) func(ctx context.Context) bool {
		return func(ctx context.Context) bool {
			lease := &coordinationv1.Lease{}
			return c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, lease) == nil && lease.Spec.HolderIdentity != nil
		}
	}
	eventually("no leader was elected", held("default", tinkControllerLease))
	if shared {
		for _, namespace := range []string{"default", "kube-system"} {
			if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: rufioLease}, &coordinationv1.Lease{}); !apierrors.IsNotFound(err) {
				t.Errorf("getting the Lease of Rufio's manager in %s: %v, want it not found", namespace, err)
			}
		}
	} else {
		eventually("Rufio elected no leader of its own", held("kube-system", rufioLease))
	}

	// The validations: the API server asks for them, and rejects what they reject.
	const mac = "aa:bb:cc:dd:ee:01"
	first := &v1alpha2.Hardware{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "first"},
		Spec:       v1alpha2.HardwareSpec{NetworkInterfaces: v1alpha2.NetworkInterfaces{mac: {}}},
	}
	eventually("failed to create a Hardware", func(ctx context.Context) bool {
		return c.Create(ctx, first.DeepCopy()) == nil
	})
	// The validation reads the cache of the manager, which sees the first Hardware a moment later.
	eventually("a Hardware with the MAC address of another was admitted", func(ctx context.Context) bool {
		second := &v1alpha2.Hardware{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "second"}, Spec: first.Spec}
		err := c.Create(ctx, second)
		if err == nil {
			return c.Delete(ctx, second) != nil
		}
		return apierrors.IsInvalid(err) && strings.Contains(err.Error(), "default/first")
	})
	// Through v1alpha1 as well: the API server has it converted, and validated as v1alpha2.
	err = c.Create(ctx, &v1alpha1.Hardware{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "third"},
		Spec:       v1alpha1.HardwareSpec{Interfaces: []v1alpha1.Interface{{DHCP: &v1alpha1.DHCP{MAC: mac}}}},
	})
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "default/first") {
		t.Errorf("creating a v1alpha1 Hardware with the MAC address of another: %v, want it rejected", err)
	}
	for kind, obj := range map[string]client.Object{
		"Task": &v1alpha2.Task{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "unparsable"},
			Spec:       v1alpha2.TaskSpec{Actions: []v1alpha2.Action{{Name: "a", Image: "alpine", Args: []string{"{{ .workflow.spec.vars.k "}}}},
		},
		"Workflow": &v1alpha2.Workflow{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "unparsable"},
			Spec: v1alpha2.WorkflowSpec{
				TaskInputs: v1alpha2.TaskInputs{Vars: map[string]string{"k": "{{ .hardware.spec.agent.id "}},
				Tasks: []v1alpha2.WorkflowTask{{
					Name: "a", Target: v1alpha2.WorkflowTaskTarget{HardwareRef: &v1alpha2.SimpleReference{Name: "first"}}, TaskRef: &v1alpha2.SimpleReference{Name: "task"},
				}},
			},
		},
		"Policy": &v1alpha2.Policy{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "uncompilable"},
			Spec: v1alpha2.PolicySpec{WorkflowAutoCreation: &v1alpha2.WorkflowAutoCreationRules{Rules: []v1alpha2.WorkflowRule{{
				Name:              "rule",
				AttributesPattern: v1alpha2.AttributesPattern(apiextensionsv1.JSON{Raw: []byte(`{"chassis": {"serial": "not-a-list"}}`)}),
				Config:            v1alpha2.WorkflowConfig{Tasks: []v1alpha2.WorkflowTaskConfig{{Name: "a", TaskRef: v1alpha2.SimpleReference{Name: "task"}}}},
			}}}},
		},
	} {
		if err := c.Create(ctx, obj); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "admission webhook") {
			t.Errorf("creating a %s that Tinkerbell cannot use: %v, want the webhook to reject it", kind, err)
		}
	}

	// The webhook: a Job created through v1alpha1, as a v1alpha1 Job controller left it once it had
	// completed, with the bmc Task it ran its action through.
	on := bmcv1alpha1.PowerOn
	old := &bmcv1alpha1.Job{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "job"},
		Spec: bmcv1alpha1.JobSpec{
			MachineRef: bmcv1alpha1.MachineRef{Namespace: "default", Name: "machine"},
			Tasks:      []bmcv1alpha1.Action{{PowerAction: &on}},
		},
	}
	eventually("failed to create a v1alpha1 Job", func(ctx context.Context) bool {
		return c.Create(ctx, old.DeepCopy()) == nil
	})
	if err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		if err := c.Get(ctx, client.ObjectKeyFromObject(old), old); err != nil {
			return err
		}
		old.SetCondition(bmcv1alpha1.JobRunning, bmcv1alpha1.ConditionTrue)
		old.SetCondition(bmcv1alpha1.JobCompleted, bmcv1alpha1.ConditionTrue)
		return c.Status().Update(ctx, old)
	}); err != nil {
		t.Fatalf("failed to complete the v1alpha1 Job: %v", err)
	}
	controlled := true
	task := &bmcv1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: old.Namespace, Name: bmcv1alpha1.FormatTaskName(*old, 0),
			OwnerReferences: []metav1.OwnerReference{{APIVersion: bmcv1alpha1.GroupVersion.String(), Kind: "Job", Name: old.Name, UID: old.UID, Controller: &controlled}},
		},
		Spec: bmcv1alpha1.TaskSpec{Task: old.Spec.Tasks[0], Connection: bmcv1alpha1.Connection{Host: "192.0.2.1"}},
	}
	if err := c.Create(ctx, task); err != nil {
		t.Fatalf("failed to create the Task of the Job: %v", err)
	}

	// Rufio: the Task is moved into the Job and deleted.
	eventually("the Task of the Job was not deleted", func(ctx context.Context) bool {
		return apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(task), &bmcv1alpha1.Task{}))
	})
	job := &bmcv1alpha2.Job{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(old), job); err != nil {
		t.Fatalf("failed to get the Job as v1alpha2: %v", err)
	}
	if job.Status.CompletedOperations != 1 {
		t.Errorf("completedOperations = %d, want 1", job.Status.CompletedOperations)
	}

	// The Tink controller: a Template is translated into a Task.
	tmpl := &v1alpha1.Template{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "tmpl"},
		Spec: v1alpha1.TemplateSpec{Data: ptrTo(`version: "0.1"
name: tmpl
global_timeout: 600
tasks:
  - name: install
    worker: "{{.device_1}}"
    actions:
      - name: hello
        image: alpine
        timeout: 60
`)},
	}
	if err := c.Create(ctx, tmpl); err != nil {
		t.Fatalf("failed to create a Template: %v", err)
	}
	// It is replaced by the Task, and deleted: no garbage collector runs here, and none is needed.
	eventually("the Template was not replaced by its Task", func(ctx context.Context) bool {
		task := &v1alpha2.Task{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: "default", Name: "tmpl-install"}, task); err != nil {
			return false
		}
		return task.Annotations["tinkerbell.org/v1alpha1-template"] == "tmpl" &&
			apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(tmpl), &v1alpha1.Template{}))
	})
}

func ptrTo[T any](v T) *T { return &v }
