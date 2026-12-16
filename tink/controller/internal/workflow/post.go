package workflow

import (
	"context"
	"fmt"

	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/pkg/journal"
	"github.com/tinkerbell/tinkerbell/tink/internal/engine"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// finishTask runs the boot operations of status task j whose actions all succeeded: it disallows
// netboot when the task allowed it, then runs its post Job. Once they are done the task has
// succeeded, and the Workflow moves on to its next task, or finishes.
func (s *state) finishTask(ctx context.Context, j int) (reconcile.Result, error) {
	s.holder = engine.BootHolder(s.workflow, j)
	boot, err := s.renderedBoot(ctx, j, engine.BootAfter)
	if err != nil {
		return reconcile.Result{}, err
	}
	if !boot.Post() {
		engine.Complete(s.workflow, j, s.clock())
		return reconcile.Result{}, nil
	}
	hwRef := v1alpha2.SimpleReference{Name: boot.Hardware}

	// 1. Disallow netboot on the Hardware if the task allowed it.
	if engine.NetbootEnabledDuringTask(boot.Task) && s.bootStatus(true).NetbootDisabledTime == nil {
		journal.Log(ctx, "disallowing netboot")
		if err := s.toggleHardware(ctx, hwRef, false); err != nil {
			return reconcile.Result{}, err
		}
	}

	// 2. Handle the post operations: ejecting an ISO, or customboot.
	var name jobName
	switch boot.Task.Boot.Method {
	case v1alpha2.BootMethodISOBoot:
		name = jobNameISOEject
	case v1alpha2.BootMethodCustomBoot:
		name = jobNameCustombootPost
	case v1alpha2.BootMethodNetboot:
		// Netbooting needs nothing undone.
	}
	if name != "" {
		hw, err := hardwareFrom(ctx, s.client, s.workflow, hwRef)
		if err != nil {
			return reconcile.Result{}, fmt.Errorf("failed to get hardware: %w", err)
		}
		_, post := engine.TaskBootOps(boot.Task, hw)
		if post, err = s.templateOperations(post, hw); err != nil {
			return reconcile.Result{}, fmt.Errorf("failed to template post actions: %w", err)
		}
		name = jobNameFor(name, s.workflow.GetName(), boot.Index)
		if len(post) > 0 && !s.jobComplete(name) {
			journal.Log(ctx, "running post boot job", "name", name)
			r, err := s.handleJob(ctx, hwRef, post, name)
			if err != nil || !s.jobComplete(name) {
				return r, err
			}
		}
	}

	engine.Complete(s.workflow, j, s.clock())
	return reconcile.Result{}, nil
}
