package controller_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	bmcv2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"github.com/tinkerbell/tinkerbell/rufio/internal/controller"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func secureBootOp(sb bmcv2.SecureBootOperation) bmcv2.Operation {
	return bmcv2.Operation{SecureBoot: &sb}
}

func importCertificateOp(configMap, key string) bmcv2.Operation {
	return secureBootOp(bmcv2.SecureBootOperation{CertificateImport: &bmcv2.SecureBootCertificateImport{
		Database:                   "db",
		CertificatePEMConfigMapRef: bmcv2.ConfigMapKeyReference{Name: configMap, Key: key},
	}})
}

// certConfigMap is the ConfigMap of createCertConfigMap in the namespace of the Jobs of newJob.
func certConfigMap(t *testing.T) *corev1.ConfigMap {
	t.Helper()
	cm := createCertConfigMap(t)
	cm.Namespace = "test-namespace"
	return cm
}

// TestJobSecureBootOperations runs each Secure Boot operation as a Job operation, which reaches the
// BMC as the secureBoot Task does for a v1alpha1 Job.
func TestJobSecureBootOperations(t *testing.T) {
	cm := certConfigMap(t)
	tests := map[string]struct {
		op    bmcv2.Operation
		check func(t *testing.T, p *testProvider)
	}{
		"enable": {
			op: secureBootOp(bmcv2.SecureBootOperation{Enabled: toPtr(true)}),
			check: func(t *testing.T, p *testProvider) {
				t.Helper()
				if !p.SecureBootEnabled {
					t.Error("Secure Boot was not enabled")
				}
			},
		},
		"allowCustomKeys": {
			op: secureBootOp(bmcv2.SecureBootOperation{Policy: bmcv2.SecureBootPolicyCustom}),
			check: func(t *testing.T, p *testProvider) {
				t.Helper()
				if p.AllowCustomSecureBootKeysCalledWith == nil || !*p.AllowCustomSecureBootKeysCalledWith {
					t.Errorf("AllowCustomSecureBootKeys called with %v, want true", p.AllowCustomSecureBootKeysCalledWith)
				}
			},
		},
		"resetKeys": {
			op: secureBootOp(bmcv2.SecureBootOperation{ResetKeys: &bmcv2.SecureBootResetKeys{ResetType: "DeletePK"}}),
			check: func(t *testing.T, p *testProvider) {
				t.Helper()
				if p.ResetSecureBootKeysCalledWith != "DeletePK" {
					t.Errorf("ResetSecureBootKeys called with %q, want DeletePK", p.ResetSecureBootKeysCalledWith)
				}
			},
		},
		"resetKeys of one database": {
			op: secureBootOp(bmcv2.SecureBootOperation{ResetKeys: &bmcv2.SecureBootResetKeys{Database: "dbx", ResetType: "DeleteAllKeys"}}),
			check: func(t *testing.T, p *testProvider) {
				t.Helper()
				if want := [2]string{"dbx", "DeleteAllKeys"}; p.ResetSecureBootDatabaseKeysCalledWith != want {
					t.Errorf("ResetSecureBootDatabaseKeys called with %v, want %v", p.ResetSecureBootDatabaseKeysCalledWith, want)
				}
			},
		},
		"certificateImport": {
			op: importCertificateOp("test-cert", "cert.pem"),
			check: func(t *testing.T, p *testProvider) {
				t.Helper()
				if want := [2]string{"db", cm.Data["cert.pem"]}; p.ImportSecureBootCertificateCalledWith != want {
					t.Errorf("ImportSecureBootCertificate called with %v, want %v", p.ImportSecureBootCertificateCalledWith, want)
				}
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			job := newJob(tt.op)
			job.Spec.Connection = newConnection("10.0.0.1")
			cl := newClientBuilder().WithObjects(job, createSecret(), cm.DeepCopy()).Build()
			provider := &testProvider{}
			r := controller.NewJobReconciler(cl, cl, newTestClient(provider))

			if _, err := r.Reconcile(context.Background(), jobRequest(job)); err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}
			got := getJob(t, cl, job)
			if diff := cmp.Diff([]string{"Running=True", "Completed=True"}, conditionSummary(got.Status.Conditions)); diff != "" {
				t.Errorf("conditions (-want +got):\n%s", diff)
			}
			tt.check(t, provider)
		})
	}
}

func TestJobSecureBootFailure(t *testing.T) {
	job := newJob(secureBootOp(bmcv2.SecureBootOperation{Enabled: toPtr(true)}))
	job.Spec.Connection = newConnection("10.0.0.1")
	cl := newClientBuilder().WithObjects(job, createSecret()).Build()
	provider := &testProvider{ErrSetSecureBoot: errors.New("not supported")}
	r := controller.NewJobReconciler(cl, cl, newTestClient(provider))

	_, err := r.Reconcile(context.Background(), jobRequest(job))
	if !errors.Is(err, reconcile.TerminalError(nil)) || !strings.Contains(err.Error(), "SetSecureBoot") {
		t.Errorf("Reconcile() error = %v, want a terminal SetSecureBoot error", err)
	}
	if got := getJob(t, cl, job); !bmcv2.HasConditionStatus(got.Status.Conditions, bmcv2.ConditionTypeFailed, bmcv2.ConditionStatusTrue) {
		t.Errorf("conditions = %v, want Failed", conditionSummary(got.Status.Conditions))
	}
}

// TestJobCertificateReference checks that a certificate a Job imports is read before anything is
// sent to the BMC: a reference that cannot be read is retried, not failed, and the operations
// before the import, which would have changed the machine, do not run.
func TestJobCertificateReference(t *testing.T) {
	notPEM := certConfigMap(t)
	notPEM.Data["cert.pem"] = "not a certificate"
	otherNamespace := certConfigMap(t)
	otherNamespace.Namespace = "elsewhere"

	tests := map[string]struct {
		configMap *corev1.ConfigMap
		key       string
		wantErr   string
	}{
		"holds a certificate": {configMap: certConfigMap(t), key: "cert.pem"},
		"missing":             {wantErr: "not found"},
		"in another namespace": {
			configMap: otherNamespace,
			key:       "cert.pem",
			wantErr:   "not found",
		},
		"missing key":       {configMap: certConfigMap(t), key: "other.pem", wantErr: "not found in the data"},
		"not a certificate": {configMap: notPEM, key: "cert.pem", wantErr: "PEM-encoded certificate"},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			// The power off is the first operation: it must not run when a later operation cannot import.
			job := newJob(powerOp(bmcv2.PowerOperationOff), importCertificateOp("test-cert", tt.key))
			job.Spec.Connection = newConnection("10.0.0.1")
			objs := []client.Object{job, createSecret()}
			if tt.configMap != nil {
				objs = append(objs, tt.configMap)
			}
			cl := newClientBuilder().WithObjects(objs...).Build()
			provider := &testProvider{Powerstate: "off", PowerSetOK: true, FollowPowerSet: true}
			var hosts []string
			r := controller.NewJobReconciler(cl, cl, recordHosts(newTestClient(provider), &hosts))

			_, err := r.Reconcile(context.Background(), jobRequest(job))
			got := getJob(t, cl, job)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Reconcile() error = %v", err)
				}
				if !bmcv2.HasConditionStatus(got.Status.Conditions, bmcv2.ConditionTypeCompleted, bmcv2.ConditionStatusTrue) {
					t.Errorf("conditions = %v, want Completed", conditionSummary(got.Status.Conditions))
				}
				return
			}
			if err == nil || errors.Is(err, reconcile.TerminalError(nil)) || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Reconcile() error = %v, want an error that is retried and contains %q", err, tt.wantErr)
			}
			if calls, _ := provider.recorded(); len(calls) != 0 || len(hosts) != 0 {
				t.Errorf("BMC calls = %v, hosts = %v, want none", calls, hosts)
			}
			if len(got.Status.Conditions) != 0 {
				t.Errorf("conditions = %v, want none: the Job is retried, not failed", conditionSummary(got.Status.Conditions))
			}
		})
	}
}

// TestJobWaitsOutTransitionPowerStates checks that a BMC reporting a power state in transition (Redfish's
// PoweringOn and PoweringOff) is not taken for the state the power action asked for: the operation is
// done once the BMC reports it settled.
func TestJobWaitsOutTransitionPowerStates(t *testing.T) {
	tests := map[string]struct {
		action     bmcv2.PowerOperation
		transition string
		settled    string
	}{
		"power on":  {action: bmcv2.PowerOperationOn, transition: "PoweringOn", settled: "On"},
		"power off": {action: bmcv2.PowerOperationOff, transition: "PoweringOff", settled: "Off"},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			job := newJob(powerOp(tt.action), bootPXEOp())
			job.Spec.Connection = newConnection("10.0.0.1")
			cl := newClientBuilder().WithObjects(job, createSecret()).Build()
			provider := &testProvider{Powerstate: tt.transition, PowerSetOK: true, BootdeviceOK: true}
			r := controller.NewJobReconciler(cl, cl, newTestClient(provider))

			result, err := r.Reconcile(context.Background(), jobRequest(job))
			if err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}
			if result.RequeueAfter != 3*time.Second {
				t.Errorf("Reconcile() result = %+v, want a requeue after 3s while the BMC reports %q", result, tt.transition)
			}
			if got := getJob(t, cl, job); got.Status.CompletedOperations != 0 {
				t.Errorf("completedOperations = %d while the BMC reports %q, want 0", got.Status.CompletedOperations, tt.transition)
			}

			provider.setPowerState(tt.settled)
			if _, err := r.Reconcile(context.Background(), jobRequest(job)); err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}
			if got := getJob(t, cl, job); got.Status.CompletedOperations != 2 {
				t.Errorf("completedOperations = %d after the BMC reports %q, want 2", got.Status.CompletedOperations, tt.settled)
			}
		})
	}
}

// TestJobStatusPatchNotFound checks that a Job deleted while it is reconciled, which a Workflow's cleanup
// does, is not an error: there is no status left to update.
func TestJobStatusPatchNotFound(t *testing.T) {
	tests := map[string]struct {
		patchErr error
		wantErr  bool
	}{
		"not found": {patchErr: apierrors.NewNotFound(schema.GroupResource{Group: "bmc.tinkerbell.org", Resource: "jobs"}, "job")},
		"other":     {patchErr: errors.New("injected failure"), wantErr: true},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			job := newJob(powerOp(bmcv2.PowerOperationOn))
			job.Spec.Connection = newConnection("10.0.0.1")
			cl := interceptor.NewClient(newClientBuilder().WithObjects(job, createSecret()).Build(), interceptor.Funcs{
				SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
					return tt.patchErr
				},
			})
			r := controller.NewJobReconciler(cl, cl, newTestClient(&testProvider{Powerstate: "on", PowerSetOK: true}))

			_, err := r.Reconcile(context.Background(), jobRequest(job))
			if (err != nil) != tt.wantErr {
				t.Errorf("Reconcile() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}
