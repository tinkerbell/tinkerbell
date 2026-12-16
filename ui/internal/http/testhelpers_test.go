package webhttp

import (
	"net/http"
	"net/http/httptest"

	"github.com/gin-gonic/gin"
	"github.com/go-logr/logr"
	bmcv1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	tinkv1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	tinkv1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	bmcv1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var testLog = logr.Discard()

func init() {
	gin.SetMode(gin.TestMode)
}

// newTestScheme creates a scheme with all required types registered.
func newTestScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = tinkv1alpha1.AddToScheme(scheme)
	_ = tinkv1alpha2.AddToScheme(scheme)
	_ = bmcv1alpha1.AddToScheme(scheme)
	_ = bmcv1alpha2.AddToScheme(scheme)
	return scheme
}

// newFakeKubeClient creates a KubeClient with a fake underlying client.
func newFakeKubeClient(objs ...runtime.Object) *KubeClient {
	scheme := newTestScheme()
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRuntimeObjects(objs...).
		Build()
	return &KubeClient{Client: fakeClient}
}

// setupTestContext creates a gin context with a fake kube client injected.
func setupTestContext(path string, kubeClient *KubeClient) (*gin.Context, *httptest.ResponseRecorder) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, path, nil)
	c.Set("kubeClient", kubeClient)
	return c, w
}

// Test data factories.

func newTestNamespace(name string) *corev1.Namespace {
	return &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
	}
}

func newTestHardware(name, namespace, mac, ip string) *tinkv1alpha2.Hardware {
	hw := &tinkv1alpha2.Hardware{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         namespace,
			CreationTimestamp: metav1.Now(),
		},
	}
	if mac != "" || ip != "" {
		ni := tinkv1alpha2.NetworkInterface{}
		if ip != "" {
			ni.IPAM = &tinkv1alpha2.IPAM{IPv4: &tinkv1alpha2.IPConfig{Address: ip, Prefix: 24}}
		}
		hw.Spec.NetworkInterfaces = tinkv1alpha2.NetworkInterfaces{tinkv1alpha2.MAC(mac): ni}
	}
	return hw
}

// newTestWorkflow returns a Workflow that runs the Task named task. A state of
// Pending, Running, Succeeded or Failed sets the Workflow's Succeeded condition
// the way the controller does; any other state leaves the status empty.
func newTestWorkflow(name, task, state string) *tinkv1alpha2.Workflow {
	wf := &tinkv1alpha2.Workflow{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         "default",
			CreationTimestamp: metav1.Now(),
		},
		Spec: tinkv1alpha2.WorkflowSpec{
			Tasks: []tinkv1alpha2.WorkflowTask{{
				Name:    "task",
				TaskRef: &tinkv1alpha2.SimpleReference{Name: task},
			}},
		},
	}
	cond := metav1.Condition{Type: tinkv1alpha2.WorkflowConditionSucceeded, Status: metav1.ConditionUnknown, Reason: tinkv1alpha2.ReasonPending}
	switch state {
	case statusPending:
	case statusRunning:
		cond.Reason = tinkv1alpha2.ReasonRunning
	case "Succeeded":
		cond.Status, cond.Reason = metav1.ConditionTrue, tinkv1alpha2.ReasonSucceeded
	case statusFailed:
		cond.Status, cond.Reason = metav1.ConditionFalse, tinkv1alpha2.ReasonActionFailed
	default:
		return wf
	}
	wf.Status.Conditions = []metav1.Condition{cond}
	return wf
}

func newTestTemplate(name string, data *string) *tinkv1alpha1.Template {
	return &tinkv1alpha1.Template{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         "default",
			CreationTimestamp: metav1.Now(),
		},
		Spec: tinkv1alpha1.TemplateSpec{
			Data: data,
		},
	}
}

func newTestBMCMachine(name, namespace, host string, power bmcv1alpha1.PowerState) *bmcv1alpha1.Machine {
	return &bmcv1alpha1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         namespace,
			CreationTimestamp: metav1.Now(),
		},
		Spec: bmcv1alpha1.MachineSpec{
			Connection: bmcv1alpha1.Connection{
				Host: host,
			},
		},
		Status: bmcv1alpha1.MachineStatus{
			Power: power,
		},
	}
}

// newTestBMCJob returns a Job that runs against the Hardware named hardware.
func newTestBMCJob(name, namespace, hardware string, conditions []bmcv1alpha2.Condition) *bmcv1alpha2.Job {
	return &bmcv1alpha2.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         namespace,
			CreationTimestamp: metav1.Now(),
		},
		Spec: bmcv1alpha2.JobSpec{
			HardwareRef: &bmcv1alpha2.SimpleReference{Name: hardware},
		},
		Status: bmcv1alpha2.JobStatus{
			Conditions: conditions,
		},
	}
}

func newTestBMCTask(name, namespace string, power bmcv1alpha1.PowerAction) *bmcv1alpha1.Task { //nolint:unparam // not a problem that namespace always receives "default".
	return &bmcv1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         namespace,
			CreationTimestamp: metav1.Now(),
		},
		Spec: bmcv1alpha1.TaskSpec{
			Task: bmcv1alpha1.Action{
				PowerAction: &power,
			},
		},
	}
}

func newTestWorkflowRuleSet(name, namespace, templateRef string, rules []string) *tinkv1alpha1.WorkflowRuleSet {
	return &tinkv1alpha1.WorkflowRuleSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         namespace,
			CreationTimestamp: metav1.Now(),
		},
		Spec: tinkv1alpha1.WorkflowRuleSetSpec{
			Rules: rules,
			Workflow: tinkv1alpha1.WorkflowRuleSetWorkflow{
				Template: tinkv1alpha1.TemplateConfig{
					Ref: templateRef,
				},
			},
		},
	}
}

// Helper function for string containment check.
func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(s) > 0 && containsString(s, substr))
}

func containsString(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}
