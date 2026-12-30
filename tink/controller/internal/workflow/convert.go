package workflow

import (
	"maps"
	"slices"

	"github.com/oklog/ulid/v2"
	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/pkg/proto"
	"k8s.io/apimachinery/pkg/types"
)

// YAMLToStatus returns the status of a Workflow that runs the parsed v1alpha1
// Template wf: its tasks and actions, as the v1alpha1 engine rendered them,
// in their v1alpha2 form, all Pending. The Template's global_timeout is not part of
// the status; the caller reads it from wf.
func YAMLToStatus(wf *Workflow) *v1alpha2.WorkflowStatus {
	if wf == nil {
		return nil
	}
	tasks := []v1alpha2.WorkflowTaskStatus{}
	for _, task := range wf.Tasks {
		actions := []v1alpha2.ActionStatus{}
		for _, action := range task.Actions {
			a := v1alpha1.Action{
				ID:          ulid.Make().String(),
				Name:        action.Name,
				Image:       action.Image,
				Timeout:     action.Timeout,
				Command:     action.Command,
				Volumes:     action.Volumes,
				State:       v1alpha1.WorkflowState(proto.ActionStatusRequest_PENDING.String()),
				Environment: action.Environment,
				Pid:         action.Pid, //nolint:staticcheck // SA1019: deprecated field still propagated for backward compatibility.
			}
			if action.Namespaces.Network != "" || action.Namespaces.PID != "" {
				a.Namespaces = &v1alpha1.ActionNamespaces{
					Network: action.Namespaces.Network,
					PID:     action.Namespaces.PID,
				}
			}
			as := v1alpha1.ActionToV1Alpha2(a)
			as.State = v1alpha2.ActionStatePending
			actions = append(actions, as)
		}
		var volumes []v1alpha2.Volume
		for _, v := range task.Volumes {
			volumes = append(volumes, v1alpha2.Volume(v))
		}
		// The volumes and environment of a v1alpha1 task apply to each of its actions.
		for k := range actions {
			actions[k].Env = mergeActionEnv(task.Environment, actions[k].Env)
			actions[k].Volumes = append(slices.Clone(volumes), actions[k].Volumes...)
		}
		tasks = append(tasks, v1alpha2.WorkflowTaskStatus{
			Name:    task.Name,
			ID:      types.UID(ulid.Make().String()),
			AgentID: task.WorkerAddr,
			State:   v1alpha2.WorkflowTaskStatePending,
			Actions: actions,
		})
	}
	return &v1alpha2.WorkflowStatus{Tasks: tasks}
}

// mergeActionEnv returns the environment of a task with that of one of its actions on top.
func mergeActionEnv(task, action map[string]string) map[string]string {
	if len(task) == 0 && len(action) == 0 {
		return nil
	}
	out := maps.Clone(task)
	if out == nil {
		out = map[string]string{}
	}
	maps.Copy(out, action)
	return out
}
