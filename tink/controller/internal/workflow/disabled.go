package workflow

import (
	"context"
	"fmt"

	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/tink/internal/engine"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// hardwareWorkflowsOf maps a Hardware to the Workflows that reference it and have not started, so that
// one held by the Hardware's spec.workflows.disabled is released, or held, when the flag changes.
func (r *Reconciler) hardwareWorkflowsOf(ctx context.Context, obj ctrlclient.Object) []reconcile.Request {
	hw, ok := obj.(*v1alpha2.Hardware)
	if !ok {
		return nil
	}
	list := &v1alpha2.WorkflowList{}
	if err := r.client.List(ctx, list, ctrlclient.InNamespace(hw.Namespace)); err != nil {
		return nil // a held Workflow looks again on its own, the Hardware watch is the fast path only
	}
	var reqs []reconcile.Request
	for i := range list.Items {
		wf := &list.Items[i]
		if engine.Started(wf) || engine.Finished(wf) || wf.DeletionTimestamp != nil || !targets(wf, hw.Name) {
			continue
		}
		reqs = append(reqs, reconcile.Request{NamespacedName: ctrlclient.ObjectKeyFromObject(wf)})
	}
	return reqs
}

// targets reports whether a Task of wf runs against the Hardware of a name.
func targets(wf *v1alpha2.Workflow, hardware string) bool {
	for _, t := range wf.Spec.Tasks {
		if ref := t.Target.HardwareRef; ref != nil && ref.Name == hardware {
			return true
		}
	}
	return false
}

// hardwareWorkflowsDisabled returns the Hardware, referenced by a Task of wf, that has
// spec.workflows.disabled, or "". A Hardware that does not exist is not disabled.
func (r *Reconciler) hardwareWorkflowsDisabled(ctx context.Context, wf *v1alpha2.Workflow) (string, error) {
	seen := map[string]bool{}
	for _, t := range wf.Spec.Tasks {
		ref := t.Target.HardwareRef
		if ref == nil || ref.Name == "" || seen[ref.Name] {
			continue
		}
		seen[ref.Name] = true
		hw := &v1alpha2.Hardware{}
		if err := r.client.Get(ctx, types.NamespacedName{Namespace: wf.Namespace, Name: ref.Name}, hw); err != nil {
			if kerrors.IsNotFound(err) {
				continue
			}
			return "", fmt.Errorf("reading Hardware %s: %w", ref.Name, err)
		}
		if hw.Spec.Workflows != nil && hw.Spec.Workflows.Disabled != nil && *hw.Spec.Workflows.Disabled {
			return ref.Name, nil
		}
	}
	return "", nil
}

// hardwareDisabledChanged reports whether an update changes spec.workflows.disabled of a Hardware.
func hardwareDisabledChanged(e event.UpdateEvent) bool {
	o, ok1 := e.ObjectOld.(*v1alpha2.Hardware)
	n, ok2 := e.ObjectNew.(*v1alpha2.Hardware)
	return ok1 && ok2 && hardwareWorkflowsOff(o) != hardwareWorkflowsOff(n)
}

// hardwareWorkflowsOff reports whether hw has spec.workflows.disabled.
func hardwareWorkflowsOff(hw *v1alpha2.Hardware) bool {
	return hw.Spec.Workflows != nil && hw.Spec.Workflows.Disabled != nil && *hw.Spec.Workflows.Disabled
}
