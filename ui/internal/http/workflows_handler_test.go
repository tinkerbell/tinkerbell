package webhttp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	tinkv1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/pkg/constant"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestHandleWorkflowList_Empty(t *testing.T) {
	kubeClient := newFakeKubeClient(
		newTestNamespace("default"),
	)

	c, w := setupTestContext("/workflows", kubeClient)

	HandleWorkflowList(c, testLog)

	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", w.Code, http.StatusOK)
	}
}

func TestHandleWorkflowList_WithData(t *testing.T) {
	kubeClient := newFakeKubeClient(
		newTestNamespace("default"),
		newTestWorkflow("wf-1", "template-1", statusRunning),
		newTestWorkflow("wf-2", "template-2", "Succeeded"),
	)

	c, w := setupTestContext("/workflows", kubeClient)

	HandleWorkflowList(c, testLog)

	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", w.Code, http.StatusOK)
	}
	body := w.Body.String()
	if !contains(body, "wf-1") {
		t.Error("response should contain wf-1")
	}
	if !contains(body, "wf-2") {
		t.Error("response should contain wf-2")
	}
}

func TestHandleWorkflowList_HTMXRequest(t *testing.T) {
	kubeClient := newFakeKubeClient(
		newTestNamespace("default"),
		newTestWorkflow("wf-1", "template-1", statusRunning),
	)

	c, w := setupTestContext("/workflows", kubeClient)
	c.Request.Header.Set("HX-Request", "true")

	HandleWorkflowList(c, testLog)

	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", w.Code, http.StatusOK)
	}
}

func TestHandleWorkflowDetail_Found(t *testing.T) {
	kubeClient := newFakeKubeClient(
		newTestNamespace("default"),
		newTestWorkflow("wf-1", "template-1", statusRunning),
	)

	c, w := setupTestContext("/workflows/default/wf-1", kubeClient)
	c.Params = gin.Params{
		{Key: "namespace", Value: "default"},
		{Key: "name", Value: "wf-1"},
	}

	HandleWorkflowDetail(c, testLog)

	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", w.Code, http.StatusOK)
	}
}

func TestHandleWorkflowDetail_NotFound(t *testing.T) {
	kubeClient := newFakeKubeClient(
		newTestNamespace("default"),
	)

	c, w := setupTestContext("/workflows/default/nonexistent", kubeClient)
	c.Params = gin.Params{
		{Key: "namespace", Value: "default"},
		{Key: "name", Value: "nonexistent"},
	}

	HandleWorkflowDetail(c, testLog)

	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want %d", w.Code, http.StatusNotFound)
	}
}

func TestHandleWorkflowList_DisabledWorkflowsAcrossNamespaces(t *testing.T) {
	wfDefault := newTestWorkflow("wf-1", "template-1", "Succeeded")
	wfDefault.Annotations = map[string]string{constant.DisabledAnnotation: "maintenance"}
	wfOther := newTestWorkflow("wf-2", "template-2", "Succeeded")
	wfOther.Namespace = "other"
	wfOther.Annotations = map[string]string{constant.DisabledAnnotation: "maintenance"}

	kubeClient := newFakeKubeClient(
		newTestNamespace("default"),
		newTestNamespace("other"),
		wfDefault,
		wfOther,
	)

	c, w := setupTestContext("/workflows", kubeClient)

	HandleWorkflowList(c, testLog)

	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", w.Code, http.StatusOK)
	}
	body := w.Body.String()
	if !contains(body, "wf-1") || !contains(body, "wf-2") {
		t.Error("response should contain both disabled workflows across namespaces")
	}
}

func TestHandleWorkflowEnable_Row(t *testing.T) {
	wf := newTestWorkflow("wf-1", "template-1", "Succeeded")
	wf.Annotations = map[string]string{constant.DisabledAnnotation: "maintenance"}
	kubeClient := newFakeKubeClient(
		newTestNamespace("default"),
		wf,
	)

	c, w := setupTestContext("/workflows/default/wf-1/enable", kubeClient)
	c.Request = httptest.NewRequest(http.MethodPost, "/workflows/default/wf-1/enable", nil)
	c.Request.PostForm = map[string][]string{"render": {"row"}}
	c.Params = gin.Params{
		{Key: "namespace", Value: "default"},
		{Key: "name", Value: "wf-1"},
	}

	HandleWorkflowEnable(c, testLog)

	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", w.Code, http.StatusOK)
	}
	body := w.Body.String()
	if !contains(body, "<tr") {
		t.Error("response should contain a <tr> row fragment")
	}
	if contains(body, "Enable this Workflow") {
		t.Error("enabled row should no longer show the Enable action")
	}
}

func TestHandleWorkflowEnable_DetailFragment(t *testing.T) {
	wf := newTestWorkflow("wf-1", "template-1", "Succeeded")
	wf.Annotations = map[string]string{constant.DisabledAnnotation: "maintenance"}
	kubeClient := newFakeKubeClient(
		newTestNamespace("default"),
		wf,
	)

	c, w := setupTestContext("/workflows/default/wf-1/enable", kubeClient)
	c.Request = httptest.NewRequest(http.MethodPost, "/workflows/default/wf-1/enable", nil)
	c.Params = gin.Params{
		{Key: "namespace", Value: "default"},
		{Key: "name", Value: "wf-1"},
	}

	HandleWorkflowEnable(c, testLog)

	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", w.Code, http.StatusOK)
	}
	body := w.Body.String()
	if !contains(body, "workflow-disabled-control") {
		t.Error("response should contain the disabled-control fragment")
	}
}

func TestHandleWorkflowEnable_Forbidden(t *testing.T) {
	wf := newTestWorkflow("wf-1", "template-1", "Succeeded")
	wf.Annotations = map[string]string{constant.DisabledAnnotation: "maintenance"}

	scheme := newTestScheme()
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRuntimeObjects(newTestNamespace("default"), wf).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(_ context.Context, _ client.WithWatch, _ client.Object, _ client.Patch, _ ...client.PatchOption) error {
				return apierrors.NewForbidden(schema.GroupResource{Group: "tinkerbell.org", Resource: "workflows"}, "wf-1", nil)
			},
		}).
		Build()
	kubeClient := &KubeClient{Client: fakeClient}

	c, w := setupTestContext("/workflows/default/wf-1/enable", kubeClient)
	c.Request = httptest.NewRequest(http.MethodPost, "/workflows/default/wf-1/enable", nil)
	c.Params = gin.Params{
		{Key: "namespace", Value: "default"},
		{Key: "name", Value: "wf-1"},
	}

	HandleWorkflowEnable(c, testLog)

	if w.Code != http.StatusForbidden {
		t.Errorf("status = %d, want %d", w.Code, http.StatusForbidden)
	}
}

func TestHandleWorkflowEnable_NotFound(t *testing.T) {
	kubeClient := newFakeKubeClient(
		newTestNamespace("default"),
	)

	c, w := setupTestContext("/workflows/default/nonexistent/enable", kubeClient)
	c.Request = httptest.NewRequest(http.MethodPost, "/workflows/default/nonexistent/enable", nil)
	c.Params = gin.Params{
		{Key: "namespace", Value: "default"},
		{Key: "name", Value: "nonexistent"},
	}

	HandleWorkflowEnable(c, testLog)

	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want %d", w.Code, http.StatusNotFound)
	}
}

// newProvisionWorkflow returns a Workflow of three Tasks, the second of which is
// running on an Agent: the first has succeeded and the third has not started.
func newProvisionWorkflow() *tinkv1alpha2.Workflow {
	return &tinkv1alpha2.Workflow{
		ObjectMeta: metav1.ObjectMeta{Name: "provision", Namespace: "default", CreationTimestamp: metav1.Now()},
		Spec: tinkv1alpha2.WorkflowSpec{Tasks: []tinkv1alpha2.WorkflowTask{
			{
				Name:    "partition",
				Target:  tinkv1alpha2.WorkflowTaskTarget{HardwareRef: &tinkv1alpha2.SimpleReference{Name: "hw-1"}},
				TaskRef: &tinkv1alpha2.SimpleReference{Name: "partition-disks"},
				Boot:    &tinkv1alpha2.Boot{Method: tinkv1alpha2.BootMethodNetboot, NetbootPolicy: tinkv1alpha2.NetbootPolicyEnabledDuringTask},
			},
			{
				Name:    "install",
				Target:  tinkv1alpha2.WorkflowTaskTarget{AgentID: "agent-1", HardwareRef: &tinkv1alpha2.SimpleReference{Name: "hw-1"}},
				TaskRef: &tinkv1alpha2.SimpleReference{Name: "install-os"},
			},
			{Name: "reboot", Target: tinkv1alpha2.WorkflowTaskTarget{AgentID: "agent-1"}},
		}},
		Status: tinkv1alpha2.WorkflowStatus{
			Conditions: []metav1.Condition{{Type: tinkv1alpha2.WorkflowConditionSucceeded, Status: metav1.ConditionUnknown, Reason: tinkv1alpha2.ReasonRunning}},
			Tasks: []tinkv1alpha2.WorkflowTaskStatus{
				{Name: "partition", State: tinkv1alpha2.WorkflowTaskStateSucceeded, AgentID: "agent-0"},
				{Name: "install", State: tinkv1alpha2.WorkflowTaskStateRunning, AgentID: "agent-1", Actions: []tinkv1alpha2.ActionStatus{
					{Action: tinkv1alpha2.Action{Name: "wipe"}, State: tinkv1alpha2.ActionStateSucceeded},
					{Action: tinkv1alpha2.Action{Name: "stream"}, State: tinkv1alpha2.ActionStateRunning},
				}},
				{Name: "reboot", State: tinkv1alpha2.WorkflowTaskStatePending, AgentID: "agent-1"},
			},
		},
	}
}

func TestToWorkflowRow(t *testing.T) {
	row := toWorkflowRow(*newProvisionWorkflow())

	if row.State != statusRunning || row.Task != "install" || row.Action != "stream" || row.Agent != "agent-1" || row.Disabled {
		t.Errorf("row = %+v; want Running at task install, action stream, on agent-1", row)
	}
	if got := strings.Join(row.Tasks, ","); got != "partition-disks,install-os" {
		t.Errorf("Tasks = %s; want the Tasks the Workflow references", got)
	}
}

func TestWorkflowState(t *testing.T) {
	succeeded := func(status metav1.ConditionStatus, reason string) *tinkv1alpha2.Workflow {
		return &tinkv1alpha2.Workflow{Status: tinkv1alpha2.WorkflowStatus{Conditions: []metav1.Condition{
			{Type: tinkv1alpha2.WorkflowConditionSucceeded, Status: status, Reason: reason},
		}}}
	}
	for name, tt := range map[string]struct {
		wf   *tinkv1alpha2.Workflow
		want string
	}{
		"not reported yet": {&tinkv1alpha2.Workflow{}, ""},
		"pending":          {succeeded(metav1.ConditionUnknown, tinkv1alpha2.ReasonPending), statusPending},
		"running":          {succeeded(metav1.ConditionUnknown, tinkv1alpha2.ReasonRunning), statusRunning},
		"succeeded":        {succeeded(metav1.ConditionTrue, tinkv1alpha2.ReasonSucceeded), "Succeeded"},
		"failed":           {succeeded(metav1.ConditionFalse, tinkv1alpha2.ReasonActionFailed), statusFailed},
	} {
		t.Run(name, func(t *testing.T) {
			if got := workflowState(tt.wf); got != tt.want {
				t.Errorf("workflowState = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestWorkflowProgress(t *testing.T) {
	wf := newProvisionWorkflow()
	if task, action, agent := workflowProgress(wf); task != "install" || action != "stream" || agent != "agent-1" {
		t.Errorf("workflowProgress = %q, %q, %q", task, action, agent)
	}

	for i := range wf.Status.Tasks {
		wf.Status.Tasks[i].State = tinkv1alpha2.WorkflowTaskStateSucceeded
	}
	if task, action, agent := workflowProgress(wf); task != "" || action != "" || agent != "agent-1" {
		t.Errorf("workflowProgress of a finished Workflow = %q, %q, %q; want only the last Agent", task, action, agent)
	}
}

func TestHandleWorkflowDetail_Tasks(t *testing.T) {
	kubeClient := newFakeKubeClient(newTestNamespace("default"), newProvisionWorkflow())
	c, w := setupTestContext("/workflows/default/provision", kubeClient)
	c.Params = gin.Params{{Key: "namespace", Value: "default"}, {Key: "name", Value: "provision"}}

	HandleWorkflowDetail(c, testLog)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}
	body := w.Body.String()
	for _, want := range []string{
		`href="/tasks/default/partition-disks"`,
		`href="/tasks/default/install-os"`,
		`href="/hardware/default/hw-1"`,
		"Netboot, EnabledDuringTask",
		"agent-1",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("response should contain %q", want)
		}
	}
	if n := strings.Count(body, `>default/hw-1</a>`); n < 2 {
		// The Hardware appears once in the Workflow Details and once for each Task that runs on it.
		t.Errorf("Hardware linked %d times, want it in the details and in the Tasks", n)
	}
}

func TestHandleWorkflowList_TaskLinks(t *testing.T) {
	kubeClient := newFakeKubeClient(newTestNamespace("default"), newProvisionWorkflow())
	c, w := setupTestContext("/workflows", kubeClient)

	HandleWorkflowList(c, testLog)

	if !strings.Contains(w.Body.String(), `href="/tasks/default/install-os"`) {
		t.Error("the Workflow list should link the Tasks of each Workflow")
	}
}
