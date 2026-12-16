package workflow

import (
	"context"
	"fmt"

	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"

	"github.com/tinkerbell/tinkerbell/api/conversion"
	bmcv1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"github.com/tinkerbell/tinkerbell/pkg/journal"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

type jobName string

const (
	jobNameNetboot             jobName = "netboot"
	jobNameISOMount            jobName = "iso-mount"
	jobNameISOEject            jobName = "iso-eject"
	jobNameCustombootPreparing jobName = "customboot-preparing"
	jobNameCustombootPost      jobName = "customboot-post"
)

func (j jobName) String() string {
	return string(j)
}

// jobNameFor returns the name of the Job of kind j that the boot options of spec.tasks[index] of the
// Workflow named workflow create. The first task's Jobs have the names v1alpha1 used.
func jobNameFor(j jobName, workflow string, index int) jobName {
	if index == 0 {
		return jobName(fmt.Sprintf("%s-%s", j, workflow))
	}
	return jobName(fmt.Sprintf("%s-%s-%d", j, workflow, index))
}

// job returns the status of the Job name, which the boot of the status task s.holder created.
func (s *state) job(name jobName) v1alpha2.JobStatus {
	if b := s.bootStatus(false); b != nil {
		return b.Jobs[name.String()]
	}
	return v1alpha2.JobStatus{}
}

// setJob records the status of the Job name.
func (s *state) setJob(name jobName, js v1alpha2.JobStatus) {
	b := s.bootStatus(true)
	if b.Jobs == nil {
		b.Jobs = map[string]v1alpha2.JobStatus{}
	}
	b.Jobs[name.String()] = js
}

// this function will update the Workflow status.
func (s *state) handleJob(ctx context.Context, hwRef v1alpha2.SimpleReference, ops []bmc.Operation, name jobName) (reconcile.Result, error) {
	// there are 3 phases. 1. Clean up existing 2. Create new 3. Track status
	// 1. clean up existing job if it wasn't already deleted.
	// A missing status entry must count as "not yet cleaned up": createJob doesn't record an
	// entry when it creates the Job, only on the following reconcile when it finds the Job and
	// stores its UID. Gating this on the entry existing would skip cleanup on a fresh Workflow,
	// then run it one reconcile after creation and delete the Job this Workflow just created.
	if !s.job(name).ExistingJobDeleted {
		journal.Log(ctx, "deleting existing job", "name", name)
		return s.deleteExisting(ctx, name)
	}

	// 2. create a new job
	if uid := s.job(name).UID; uid == "" {
		if len(ops) == 0 {
			journal.Log(ctx, "no actions provided", "name", name)
			return reconcile.Result{}, nil
		}
		journal.Log(ctx, "no uid found for job", "name", name)
		return s.createJob(ctx, hwRef, ops, name)
	}

	// 3. track status
	if !s.job(name).Complete {
		journal.Log(ctx, "tracking job", "name", name)
		// track status
		r, _, err := s.trackRunningJob(ctx, name)
		return r, err
	}

	return reconcile.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: Requeue keeps rate-limited backoff; RequeueAfter would change behavior.
}

func (s *state) deleteExisting(ctx context.Context, name jobName) (reconcile.Result, error) {
	// delete the tasks.bmc.tinkerbell.org objects
	// Generally, deleting tasks is not needed. But because we have an embedded kube-apiserver option
	// this is precautionary. The Kubernetes garbage collector is not part of the
	// kube-apiserver, it is a separate controller (kube-controller-manager) that
	// watches for delete events, and is not embedded in Tinkerbell, at the moment.
	op := []client.DeleteAllOfOption{
		client.GracePeriodSeconds(0),
		client.PropagationPolicy(metav1.DeletePropagationBackground),
		client.MatchingLabels{"owner-name": name.String()},
		client.InNamespace(s.workflow.Namespace),
	}
	// No match: the bmc Task CRD was removed, with every Task.
	if err := s.client.DeleteAllOf(ctx, &bmcv1alpha1.Task{}, op...); client.IgnoreNotFound(err) != nil && !meta.IsNoMatchError(err) {
		journal.Log(ctx, "error deleting tasks", "name", name, "error", err)
		return reconcile.Result{}, fmt.Errorf("error deleting tasks.bmc.tinkerbell.org objects: %w", err)
	}

	opts := []client.DeleteOption{
		client.GracePeriodSeconds(0),
		client.PropagationPolicy(metav1.DeletePropagationBackground),
	}
	existingJob := &bmc.Job{ObjectMeta: metav1.ObjectMeta{Name: name.String(), Namespace: s.workflow.Namespace}}
	if err := s.client.Delete(ctx, existingJob, opts...); client.IgnoreNotFound(err) != nil {
		journal.Log(ctx, "error deleting job", "name", name, "error", err)
		return reconcile.Result{}, fmt.Errorf("error deleting job.bmc.tinkerbell.org object: %w", err)
	}

	journal.Log(ctx, "job deleted", "name", name)

	jStatus := s.job(name)
	jStatus.ExistingJobDeleted = true
	// if we delete an existing job, we need to remove any uid that was set.
	jStatus.UID = ""
	jStatus.Complete = false
	s.setJob(name, jStatus)

	return reconcile.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: Requeue keeps rate-limited backoff; RequeueAfter would change behavior.
}

// createJob creates the Workflow's Job, or adopts an existing one by recording its UID in the Workflow status.
// The status must not have a UID for the Job yet.
//
// It adopts only a Job this Workflow controls: when a Workflow is recreated under the same name, the cache
// can still show the leftover Job that the clean up phase just deleted.
func (s *state) createJob(ctx context.Context, hwRef v1alpha2.SimpleReference, ops []bmc.Operation, name jobName) (reconcile.Result, error) {
	rj := &bmc.Job{}
	err := s.client.Get(ctx, client.ObjectKey{Name: name.String(), Namespace: s.workflow.Namespace}, rj)
	if client.IgnoreNotFound(err) != nil {
		// Not a reason to create: the create would fail on "already exists" if the Job is there, and
		// that requeues without failing the Workflow, which would hide this error.
		return reconcile.Result{}, fmt.Errorf("error getting job: %w", err)
	}
	if err == nil {
		journal.Log(ctx, "job already exists", "name", name)
		if !rj.DeletionTimestamp.IsZero() {
			journal.Log(ctx, "job is being deleted", "name", name)
			return reconcile.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: Requeue keeps rate-limited backoff; RequeueAfter would change behavior.
		}
		if !metav1.IsControlledBy(rj, s.workflow) {
			// A Job of the same name from another Workflow: one created after the clean up phase ran,
			// or a deleted one the cache still shows. Only a Job this Workflow controls is adopted.
			journal.Log(ctx, "job is not owned by this workflow, deleting it", "name", name)
			return s.deleteExisting(ctx, name)
		}
		// get the UID and update the status
		jStatus := s.job(name)
		jStatus.UID = rj.GetUID()
		s.setJob(name, jStatus)

		return reconcile.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: Requeue keeps rate-limited backoff; RequeueAfter would change behavior.
	}

	// create a new job
	hw, err := hardwareFrom(ctx, s.client, s.workflow, hwRef)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("error getting hardware: %w", err)
	}
	if !hasBMC(hw) {
		return reconcile.Result{}, fmt.Errorf("hardware %q does not have a BMC", hw.Name)
	}

	// Not s.workflow.APIVersion and s.workflow.Kind: only the manager's cache fills in TypeMeta, so a
	// Workflow read any other way would give the Job an owner reference with neither.
	ownerRef := []metav1.OwnerReference{
		{
			APIVersion: v1alpha2.GroupVersion.String(),
			Kind:       "Workflow",
			Name:       s.workflow.Name,
			UID:        s.workflow.UID,
			Controller: valueToPointer(true),
		},
	}

	if err := create(ctx, s.client, name.String(), hw, s.workflow.Namespace, ops, ownerRef); err != nil {
		if apierrors.IsAlreadyExists(err) {
			// The cache doesn't show yet the Job a previous pass created. The next pass adopts it,
			// or deletes it if it isn't this Workflow's.
			journal.Log(ctx, "job already exists but is not in the cache yet", "name", name)
			return reconcile.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: Requeue keeps rate-limited backoff; RequeueAfter would change behavior.
		}
		return reconcile.Result{}, fmt.Errorf("error creating job: %w", err)
	}
	journal.Log(ctx, "job created", "name", name)

	return reconcile.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: Requeue keeps rate-limited backoff; RequeueAfter would change behavior.
}

type trackedState string

var (
	trackedStateComplete trackedState = "complete"
	trackedStateRunning  trackedState = "running"
	trackedStateError    trackedState = "error"
	trackedStateFailed   trackedState = "failed"
)

// This function will update the Workflow status.
func (s *state) trackRunningJob(ctx context.Context, name jobName) (reconcile.Result, trackedState, error) {
	// track status
	// get the job
	rj := &bmc.Job{}
	if err := s.client.Get(ctx, client.ObjectKey{Name: name.String(), Namespace: s.workflow.Namespace}, rj); err != nil {
		return reconcile.Result{}, trackedStateError, fmt.Errorf("error getting job: %w", err)
	}
	if bmc.HasConditionStatus(rj.Status.Conditions, bmc.ConditionTypeFailed, bmc.ConditionStatusTrue) {
		journal.Log(ctx, "job failed", "name", name)
		// job failed
		return reconcile.Result{}, trackedStateFailed, fmt.Errorf("job failed")
	}
	if bmc.HasConditionStatus(rj.Status.Conditions, bmc.ConditionTypeCompleted, bmc.ConditionStatusTrue) {
		journal.Log(ctx, "job completed", "name", name)
		// job completed
		jStatus := s.job(name)
		jStatus.Complete = true
		s.setJob(name, jStatus)

		return reconcile.Result{}, trackedStateComplete, nil
	}
	// still running
	journal.Log(ctx, "job still running", "name", name)
	// No need to wait here: the Workflow is reconciled again when the Job's status changes (it Owns its Jobs).
	return reconcile.Result{Requeue: true}, trackedStateRunning, nil //nolint:staticcheck // SA1019: Requeue keeps rate-limited backoff; RequeueAfter would change behavior.
}

// create creates the bmc Job name, running ops against the BMC of hw. Hardware created through v1alpha1
// names its BMC by a bmc Machine (bmcRef): such Jobs name the Machine, as v1alpha1 Jobs did, in the
// bmc.tinkerbell.org/machine annotation, so that Rufio, whichever version it reads, uses the same BMC as
// before. Other Hardware holds its BMC connection in spec.bmc, which the Job uses through hardwareRef.
func create(ctx context.Context, cc client.Client, name string, hw *v1alpha2.Hardware, ns string, ops []bmc.Operation, ownerRef []metav1.OwnerReference) error {
	job := &bmc.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ns,
			Annotations: map[string]string{
				"tink-controller-auto-created": "true",
			},
			Labels: map[string]string{
				"tink-controller-auto-created": "true",
			},
			OwnerReferences: ownerRef,
		},
		Spec: bmc.JobSpec{
			Operations: ops,
		},
	}
	if machine := bmcMachine(hw); machine != "" {
		job.Annotations[conversion.AnnotationMachine] = ns + "/" + machine
	} else {
		job.Spec.HardwareRef = &bmc.SimpleReference{Name: hw.Name}
	}

	journal.Log(ctx, "creating job", "name", name)
	if err := cc.Create(ctx, job); err != nil {
		return fmt.Errorf("error creating job.bmc.tinkerbell.org object for netbooting machine: %w", err)
	}

	return nil
}

// bmcMachine returns the bmc Machine that holds the BMC connection of Hardware created through v1alpha1
// (its bmcRef), or "".
func bmcMachine(hw *v1alpha2.Hardware) string {
	if ref := v1alpha1.HardwareBMCRef(hw); ref != nil {
		return ref.Name
	}
	return ""
}

// hasBMC reports whether Jobs can run against the BMC of hw.
func hasBMC(hw *v1alpha2.Hardware) bool {
	return bmcMachine(hw) != "" || (hw.Spec.BMC != nil && hw.Spec.BMC.Host != "")
}
