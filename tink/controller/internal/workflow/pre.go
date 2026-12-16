package workflow

import (
	"context"
	"errors"
	"fmt"

	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"github.com/tinkerbell/tinkerbell/pkg/journal"
	"github.com/tinkerbell/tinkerbell/tink/internal/engine"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// renderedBoot returns the boot options of status task j with their templates rendered.
func (s *state) renderedBoot(ctx context.Context, j int, pick func(*v1alpha2.Workflow, int) *engine.Boot) (*engine.Boot, error) {
	rw, err := s.render(ctx, j)
	if err != nil {
		return nil, fmt.Errorf("rendering the boot options of task %d: %w", j, err)
	}
	return pick(rw, j), nil
}

// jobComplete reports whether the Job name was created by this Workflow and completed.
func (s *state) jobComplete(name jobName) bool {
	js := s.job(name)
	return js.ExistingJobDeleted && js.UID != "" && js.Complete
}

// prepareTask runs the boot operations of status task j before its actions are served: it allows
// netboot when the task asks to, then runs its boot Job. Once they are done the task waits for its
// Agent. The workflow (s.workflow) can be updated even if an error occurs. Any patching of the
// workflow object in a cluster is left up to the caller. Boot options require the task have a
// hardwareRef and the object exists.
func (s *state) prepareTask(ctx context.Context, j int) (reconcile.Result, error) {
	s.holder = engine.BootHolder(s.workflow, j)
	boot, err := s.renderedBoot(ctx, j, engine.BootBefore)
	if err != nil {
		return reconcile.Result{}, err
	}
	if !boot.Pre() {
		engine.Prepared(s.workflow, j, s.clock())
		return reconcile.Result{}, nil
	}
	hwRef := v1alpha2.SimpleReference{Name: boot.Hardware}

	// 1. Allow netboot on the Hardware if the task asks to.
	if engine.NetbootEnabledDuringTask(boot.Task) && s.bootStatus(true).NetbootEnabledTime == nil {
		journal.Log(ctx, "allowing netboot")
		if err := s.toggleHardware(ctx, hwRef, true); err != nil {
			return reconcile.Result{}, err
		}
	}

	// 2. Handle booting scenarios.
	hw, err := hardwareFrom(ctx, s.client, s.workflow, hwRef)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to get hardware: %w", err)
	}
	pre, _ := engine.TaskBootOps(boot.Task, hw)
	if boot.Task.Boot.Method == v1alpha2.BootMethodISOBoot && engine.ISOURL(boot.Task, hw) == "" {
		return reconcile.Result{}, errors.New("iso url must be a valid url: set isoBoot.url or the Hardware's osie.isoURL")
	}
	if pre, err = s.templateOperations(pre, hw); err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to template actions: %w", err)
	}
	if len(pre) > 0 {
		name := jobNameFor(preJobName(boot.Task.Boot.Method), s.workflow.GetName(), boot.Index)
		if !s.jobComplete(name) {
			journal.Log(ctx, "running boot job", "name", name)
			r, err := s.handleJob(ctx, hwRef, pre, name)
			if err != nil || !s.jobComplete(name) {
				return r, err
			}
		}
	}

	engine.Prepared(s.workflow, j, s.clock())
	return reconcile.Result{}, nil
}

// preJobName returns the kind of the Job that runs the operations before a Task for a boot method.
func preJobName(m v1alpha2.BootMethod) jobName {
	switch m {
	case v1alpha2.BootMethodISOBoot:
		return jobNameISOMount
	case v1alpha2.BootMethodCustomBoot:
		return jobNameCustombootPreparing
	case v1alpha2.BootMethodNetboot:
		return jobNameNetboot
	}
	return jobNameNetboot
}

// templateData holds data available for templating in customboot actions.
type templateData struct {
	// Hardware embeds HardwareSpec to expose Interfaces at the top level.
	Hardware struct {
		v1alpha1.HardwareSpec
	}
}

// templateOperations returns the customboot operations to run. In v1alpha1 compatibility mode the
// VirtualMedia URL of each is templated with the v1alpha1 Hardware, as v1alpha1 customboot
// actions were. Native Workflows render their boot options with the rest of the Workflow.
//
// Available template data in compatibility mode:
//   - {{ (index .Hardware.Interfaces 0).DHCP.MAC }}: MAC address (colon format, e.g., "52:54:00:12:34:01")
//   - {{ (index .Hardware.Interfaces 0).DHCP.MAC | replace ":" "-" }}: MAC in dash format (e.g., "52-54-00-12-34-01")
func (s *state) templateOperations(ops []bmc.Operation, hw *v1alpha2.Hardware) ([]bmc.Operation, error) {
	if !engine.Compat(s.workflow) || hw == nil {
		return ops, nil
	}
	v1 := &v1alpha1.Hardware{}
	if err := v1.ConvertFrom(hw); err != nil {
		return nil, fmt.Errorf("converting hardware to v1alpha1: %w", err)
	}
	return templateActions(ops, v1)
}

// templateActions processes BMC operations and templates any string fields that contain Go template syntax.
// Currently supports templating of the VirtualMedia URL field.
func templateActions(ops []bmc.Operation, hw *v1alpha1.Hardware) ([]bmc.Operation, error) {
	if hw == nil {
		return ops, nil
	}

	// Build template data by embedding HardwareSpec
	data := templateData{}
	data.Hardware.HardwareSpec = hw.Spec

	// Process each operation
	result := make([]bmc.Operation, len(ops))
	for i, op := range ops {
		result[i] = op

		// Template VirtualMedia.URL if present
		if op.VirtualMedia != nil && op.VirtualMedia.URL != "" {
			templated, err := templateString(op.VirtualMedia.URL, data)
			if err != nil {
				return nil, fmt.Errorf("failed to template VirtualMedia.URL: %w", err)
			}
			// Create a copy to avoid modifying the original
			vm := *op.VirtualMedia
			vm.URL = templated
			result[i].VirtualMedia = &vm
		}
	}

	return result, nil
}

// templateString executes a Go template string with the provided data.
func templateString(tmplStr string, data templateData) (string, error) {
	rendered, err := renderTemplate("action", tmplStr, data)
	if err != nil {
		return "", err
	}

	return string(rendered), nil
}
