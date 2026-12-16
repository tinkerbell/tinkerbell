package webhttp

import (
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	bmcv1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func newOperationsJob() *bmcv1alpha2.Job {
	enable := true
	pxe := true
	url := "http://boot.example/ipxe.efi"
	off, on := bmcv1alpha2.PowerOperation("Off"), bmcv1alpha2.PowerOperation("On")
	return &bmcv1alpha2.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "reprovision", Namespace: "default", CreationTimestamp: metav1.Now()},
		Spec: bmcv1alpha2.JobSpec{
			HardwareRef: &bmcv1alpha2.SimpleReference{Name: "hw-1"},
			Operations: []bmcv1alpha2.Operation{
				{Power: &off},
				{NetworkBootConfig: &bmcv1alpha2.NetworkBootConfigOperation{
					PXE:  &bmcv1alpha2.PXEBootConfig{Enabled: &pxe},
					HTTP: &bmcv1alpha2.HTTPBootConfig{URL: &url},
				}},
				{SecureBoot: &bmcv1alpha2.SecureBootOperation{Enabled: &enable}},
				{Power: &on},
			},
		},
		Status: bmcv1alpha2.JobStatus{Conditions: []bmcv1alpha2.Condition{
			{Type: bmcv1alpha2.ConditionTypeRunning, Status: bmcv1alpha2.ConditionStatusTrue},
		}},
	}
}

func TestToBMCJobRow(t *testing.T) {
	row := toBMCJobRow(newOperationsJob())

	if row.Target != "default/hw-1" || row.TargetPath != "/hardware/default/hw-1" || row.Status != statusRunning {
		t.Errorf("row = %+v", row)
	}
	want := "power Off, network boot PXE boot on, HTTP boot URL http://boot.example/ipxe.efi, secure boot on, power On"
	if row.Operations != want {
		t.Errorf("Operations = %q\nwant %q", row.Operations, want)
	}
}

func TestJobTarget(t *testing.T) {
	host := &bmcv1alpha2.Job{Spec: bmcv1alpha2.JobSpec{Connection: &bmcv1alpha2.Connection{Host: "10.0.0.5"}}}
	if target, path := jobTarget(host); target != "10.0.0.5" || path != "" {
		t.Errorf("target of a Job with a connection = %q, %q; want the host and no path", target, path)
	}
	if target, path := jobTarget(&bmcv1alpha2.Job{}); target != "" || path != "" {
		t.Errorf("target of a Job with none = %q, %q", target, path)
	}
}

func TestDescribeSecureBootOperation(t *testing.T) {
	enable := true
	ops := []bmcv1alpha2.Operation{
		{SecureBoot: &bmcv1alpha2.SecureBootOperation{Enabled: &enable}},
		{SecureBoot: &bmcv1alpha2.SecureBootOperation{Policy: bmcv1alpha2.SecureBootPolicyCustom}},
		{SecureBoot: &bmcv1alpha2.SecureBootOperation{ResetKeys: &bmcv1alpha2.SecureBootResetKeys{ResetType: "ResetAllKeysToDefault"}}},
		{SecureBoot: &bmcv1alpha2.SecureBootOperation{ResetKeys: &bmcv1alpha2.SecureBootResetKeys{Database: "db", ResetType: "DeleteAllKeys"}}},
	}
	want := "secure boot on, secure boot policy Custom, secure boot reset keys ResetAllKeysToDefault, secure boot reset db keys DeleteAllKeys"
	if got := operationsSummary(ops); got != want {
		t.Errorf("operationsSummary = %q, want %q", got, want)
	}
}

func TestHandleBMCJobPages_ShowTargetAndOperations(t *testing.T) {
	kubeClient := newFakeKubeClient(newTestNamespace("default"), newOperationsJob())

	c, w := setupTestContext("/bmc/jobs", kubeClient)
	HandleBMCJobList(c, testLog)
	c2, w2 := setupTestContext("/bmc/jobs/default/reprovision", kubeClient)
	c2.Params = gin.Params{{Key: "namespace", Value: "default"}, {Key: "name", Value: "reprovision"}}
	HandleBMCJobDetail(c2, testLog)

	for name, resp := range map[string]string{"list": w.Body.String(), "detail": w2.Body.String()} {
		for _, want := range []string{`href="/hardware/default/hw-1"`, "default/hw-1", "secure boot on", "Running"} {
			if !strings.Contains(resp, want) {
				t.Errorf("%s should contain %q", name, want)
			}
		}
	}
	if w.Code != http.StatusOK || w2.Code != http.StatusOK {
		t.Errorf("status = %d and %d", w.Code, w2.Code)
	}
}
