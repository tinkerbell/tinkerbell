package webhttp

import (
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	tinkv1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func newTestTask(name string, actions ...tinkv1alpha2.Action) *tinkv1alpha2.Task {
	return &tinkv1alpha2.Task{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", CreationTimestamp: metav1.Now()},
		Spec:       tinkv1alpha2.TaskSpec{Actions: actions},
	}
}

func TestHandleTaskList_Empty(t *testing.T) {
	kubeClient := newFakeKubeClient(newTestNamespace("default"))
	c, w := setupTestContext("/tasks", kubeClient)

	HandleTaskList(c, testLog)

	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "No Tasks found") {
		t.Errorf("status = %d; want the empty list", w.Code)
	}
}

func TestHandleTaskList_WithData(t *testing.T) {
	kubeClient := newFakeKubeClient(
		newTestNamespace("default"),
		newTestTask("task-1", tinkv1alpha2.Action{Name: "a", Image: "alpine"}),
		newTestTask("task-2"),
	)
	c, w := setupTestContext("/tasks", kubeClient)

	HandleTaskList(c, testLog)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}
	body := w.Body.String()
	for _, want := range []string{"<!doctype html>", "task-1", "task-2", `data-href="/tasks/default/task-1"`} {
		if !strings.Contains(strings.ToLower(body), strings.ToLower(want)) {
			t.Errorf("response should contain %q", want)
		}
	}
}

func TestHandleTaskList_HTMXRequest(t *testing.T) {
	kubeClient := newFakeKubeClient(newTestNamespace("default"), newTestTask("task-1"))
	c, w := setupTestContext("/tasks", kubeClient)
	c.Request.Header.Set("HX-Request", "true")

	HandleTaskList(c, testLog)

	body := w.Body.String()
	if !strings.Contains(body, "task-1") || strings.Contains(strings.ToLower(body), "<!doctype html>") {
		t.Errorf("response should be the table alone, listing the Task: %s", body)
	}
}

func TestHandleTaskData(t *testing.T) {
	kubeClient := newFakeKubeClient(newTestNamespace("default"), newTestTask("task-1"))
	c, w := setupTestContext("/tasks-data?namespace=default", kubeClient)

	HandleTaskData(c, testLog)

	body := w.Body.String()
	if !strings.Contains(body, "task-1") || strings.Contains(strings.ToLower(body), "<!doctype html>") {
		t.Errorf("response should be the table alone, listing the Task: %s", body)
	}
}

func TestHandleTaskDetail_Found(t *testing.T) {
	timeout := int64(300)
	retries := int32(2)
	task := newTestTask("install",
		tinkv1alpha2.Action{
			Name:           "stream",
			Image:          "quay.io/tinkerbell/actions/image2disk:latest",
			Command:        "/bin/sh",
			Args:           []string{"-c", "echo hi"},
			TimeoutSeconds: &timeout,
			Retries:        &retries,
			Env:            map[string]string{"DEST_DISK": "/dev/sda"},
			Namespaces:     tinkv1alpha2.Namespaces{PID: "host"},
		},
	)
	task.Spec.Vars = map[string]string{"os": "ubuntu"}
	task.Spec.References = map[string]tinkv1alpha2.Reference{"cfg": {Group: "", Version: "v1", Resource: "configmaps", Name: "settings"}}
	kubeClient := newFakeKubeClient(newTestNamespace("default"), task)

	c, w := setupTestContext("/tasks/default/install", kubeClient)
	c.Params = gin.Params{{Key: "namespace", Value: "default"}, {Key: "name", Value: "install"}}
	HandleTaskDetail(c, testLog)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}
	body := w.Body.String()
	for _, want := range []string{"image2disk", "/bin/sh -c echo hi", "300s", "retries: 2", "DEST_DISK=/dev/sda", "pid namespace: host", "ubuntu", "configmaps/v1 settings"} {
		if !strings.Contains(body, want) {
			t.Errorf("response should contain %q", want)
		}
	}
}

func TestHandleTaskDetail_NotFound(t *testing.T) {
	kubeClient := newFakeKubeClient(newTestNamespace("default"))
	c, w := setupTestContext("/tasks/default/missing", kubeClient)
	c.Params = gin.Params{{Key: "namespace", Value: "default"}, {Key: "name", Value: "missing"}}

	HandleTaskDetail(c, testLog)

	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want %d", w.Code, http.StatusNotFound)
	}
}
