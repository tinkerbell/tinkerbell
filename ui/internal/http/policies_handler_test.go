package webhttp

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	tinkv1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func newTestPolicy() *tinkv1alpha2.Policy {
	disabled := true
	return &tinkv1alpha2.Policy{
		ObjectMeta: metav1.ObjectMeta{Name: "enroll", Namespace: "default", CreationTimestamp: metav1.Now()},
		Spec: tinkv1alpha2.PolicySpec{
			WorkflowAutoCreation: &tinkv1alpha2.WorkflowAutoCreationRules{Rules: []tinkv1alpha2.WorkflowRule{{
				Name:              "install-dell",
				Priority:          10,
				AttributesPattern: tinkv1alpha2.AttributesPattern{Raw: json.RawMessage(`{"chassis":{"vendor":"Dell"}}`)},
				Config: tinkv1alpha2.WorkflowConfig{
					Disabled: &disabled,
					Tasks:    []tinkv1alpha2.WorkflowTaskConfig{{Name: "os", TaskRef: tinkv1alpha2.SimpleReference{Name: "install"}}},
				},
			}}},
			ReferenceAccess: &tinkv1alpha2.ReferenceAccessRules{},
		},
	}
}

func TestHandlePolicyList_Empty(t *testing.T) {
	kubeClient := newFakeKubeClient(newTestNamespace("default"))
	c, w := setupTestContext("/policies", kubeClient)

	HandlePolicyList(c, testLog)

	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "No Policies found") {
		t.Errorf("status = %d; want the empty list", w.Code)
	}
}

func TestHandlePolicyList_WithData(t *testing.T) {
	kubeClient := newFakeKubeClient(newTestNamespace("default"), newTestPolicy())
	c, w := setupTestContext("/policies", kubeClient)

	HandlePolicyList(c, testLog)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}
	body := w.Body.String()
	if !strings.Contains(body, "enroll") || !strings.Contains(body, `data-href="/policies/default/enroll"`) {
		t.Error("response should list the Policy")
	}
}

func TestHandlePolicyList_HTMXRequest(t *testing.T) {
	kubeClient := newFakeKubeClient(newTestNamespace("default"), newTestPolicy())
	c, w := setupTestContext("/policies", kubeClient)
	c.Request.Header.Set("HX-Request", "true")

	HandlePolicyList(c, testLog)

	body := w.Body.String()
	if !strings.Contains(body, "enroll") || strings.Contains(strings.ToLower(body), "<!doctype html>") {
		t.Errorf("response should be the table alone, listing the Policy: %s", body)
	}
}

func TestHandlePolicyData(t *testing.T) {
	kubeClient := newFakeKubeClient(newTestNamespace("default"), newTestPolicy())
	c, w := setupTestContext("/policies-data?namespace=default", kubeClient)

	HandlePolicyData(c, testLog)

	body := w.Body.String()
	if !strings.Contains(body, "enroll") || strings.Contains(strings.ToLower(body), "<!doctype html>") {
		t.Errorf("response should be the table alone, listing the Policy: %s", body)
	}
}

func TestHandlePolicyDetail_Found(t *testing.T) {
	kubeClient := newFakeKubeClient(newTestNamespace("default"), newTestPolicy())
	c, w := setupTestContext("/policies/default/enroll", kubeClient)
	c.Params = gin.Params{{Key: "namespace", Value: "default"}, {Key: "name", Value: "enroll"}}

	HandlePolicyDetail(c, testLog)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}
	body := w.Body.String()
	for _, want := range []string{"Workflow Auto-Creation Rule 1: install-dell (priority 10)", "Dell", `href="/tasks/default/install"`, "Reference Access"} {
		if !strings.Contains(body, want) {
			t.Errorf("response should contain %q", want)
		}
	}
}

func TestHandlePolicyDetail_NotFound(t *testing.T) {
	kubeClient := newFakeKubeClient(newTestNamespace("default"))
	c, w := setupTestContext("/policies/default/missing", kubeClient)
	c.Params = gin.Params{{Key: "namespace", Value: "default"}, {Key: "name", Value: "missing"}}

	HandlePolicyDetail(c, testLog)

	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want %d", w.Code, http.StatusNotFound)
	}
}
