package kube

import (
	"context"
	"fmt"
	"testing"

	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/pkg/data"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
)

// readers is a cluster whose cached client and API reader see different objects.
type readers struct {
	cluster.Cluster
	cached client.Client
	live   client.Reader
}

func (r readers) GetClient() client.Client    { return r.cached }
func (r readers) GetAPIReader() client.Reader { return r.live }

// TestReadWorkflow verifies reads come from the API server, not a cache
// that hasn't caught up, and stay within the backend namespace.
func TestReadWorkflow(t *testing.T) {
	rs := runtime.NewScheme()
	if err := v1alpha2.AddToScheme(rs); err != nil {
		t.Fatal(err)
	}
	meta := metav1.ObjectMeta{Name: "wf", Namespace: "tink"}
	// The cache has the Workflow before the Tink Controller wrote its Task status.
	stale := &v1alpha2.Workflow{ObjectMeta: meta}
	current := &v1alpha2.Workflow{
		ObjectMeta: meta,
		Status:     v1alpha2.WorkflowStatus{Tasks: []v1alpha2.WorkflowTaskStatus{{Name: "task-1"}}},
	}

	tests := map[string]struct {
		backendNamespaces []string
		cached, live      client.Client
		wantNotFound      bool
	}{
		"stale cache": {
			cached: fake.NewClientBuilder().WithScheme(rs).WithObjects(stale).Build(),
			live:   fake.NewClientBuilder().WithScheme(rs).WithObjects(current).Build(),
		},
		"missing from cache": {
			cached: fake.NewClientBuilder().WithScheme(rs).Build(),
			live:   fake.NewClientBuilder().WithScheme(rs).WithObjects(current).Build(),
		},
		"outside the backend namespace": {
			backendNamespaces: []string{"other"},
			cached:            fake.NewClientBuilder().WithScheme(rs).Build(),
			live:              fake.NewClientBuilder().WithScheme(rs).WithObjects(current).Build(),
			wantNotFound:      true,
		},
		"inside the backend namespace": {
			backendNamespaces: []string{"tink"},
			cached:            fake.NewClientBuilder().WithScheme(rs).Build(),
			live:              fake.NewClientBuilder().WithScheme(rs).WithObjects(current).Build(),
		},
		"inside one of several backend namespaces": {
			backendNamespaces: []string{"other", "tink"},
			cached:            fake.NewClientBuilder().WithScheme(rs).Build(),
			live:              fake.NewClientBuilder().WithScheme(rs).WithObjects(current).Build(),
		},
		"deleted": {
			cached:       fake.NewClientBuilder().WithScheme(rs).WithObjects(stale).Build(),
			live:         fake.NewClientBuilder().WithScheme(rs).Build(),
			wantNotFound: true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			b := &Backend{Namespaces: tt.backendNamespaces, cluster: readers{cached: tt.cached, live: tt.live}}
			got, err := b.ReadWorkflow(context.Background(), "wf", "tink")
			if tt.wantNotFound {
				if !apierrors.IsNotFound(err) {
					t.Fatalf("expected a not found error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Status.Tasks) != 1 {
				t.Fatalf("got status Tasks %+v, want the API server's version", got.Status.Tasks)
			}
		})
	}
}

func TestListWorkflows(t *testing.T) {
	// workflow is a Workflow whose Tasks target taskAgents, running a Task on
	// agent (none when empty).
	workflow := func(name, namespace, agent string, taskAgents ...string) *v1alpha2.Workflow {
		wf := &v1alpha2.Workflow{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
		if agent != "" {
			wf.Status.Tasks = []v1alpha2.WorkflowTaskStatus{{Name: "current", AgentID: agent, State: v1alpha2.WorkflowTaskStateRunning}}
		}
		for i, a := range taskAgents {
			wf.Spec.Tasks = append(wf.Spec.Tasks, v1alpha2.WorkflowTask{Name: fmt.Sprintf("t%d", i), Target: v1alpha2.WorkflowTaskTarget{AgentID: a}})
		}
		return wf
	}
	onHardware := workflow("wf5", "tink", "")
	onHardware.Spec.Tasks = []v1alpha2.WorkflowTask{{Name: "t", Target: v1alpha2.WorkflowTaskTarget{HardwareRef: &v1alpha2.SimpleReference{Name: "hw1"}}}}
	scoped := workflow("wf6", "other", "")
	scoped.Spec.Agents = []v1alpha2.WorkflowAgent{{ID: "scoped1"}}
	b := newFakeBackend(t, Backend{},
		workflow("wf1", "tink", "agent1", "agent1", "agent2"),
		workflow("wf2", "tink", "agent2", "agent2"),
		workflow("wf3", "other", "agent1"),
		workflow("wf4", "other", "", "agent2"),
		onHardware,
		scoped,
	)
	tests := map[string]struct {
		filter data.WorkflowFilter
		want   int
	}{
		"all":                         {want: 6},
		"namespace":                   {filter: data.WorkflowFilter{InNamespace: "tink"}, want: 3},
		"current agent":               {filter: data.WorkflowFilter{ByAgentID: "agent1"}, want: 2},
		"agent in namespace":          {filter: data.WorkflowFilter{ByAgentID: "agent1", InNamespace: "other"}, want: 1},
		"agent without workflow":      {filter: data.WorkflowFilter{ByAgentID: "agent3"}},
		"agent the Workflow declares": {filter: data.WorkflowFilter{ByAgentID: "scoped1"}, want: 1},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := b.ListWorkflows(context.Background(), tt.filter)
			if err != nil || len(got) != tt.want {
				t.Fatalf("listed %d Workflows, %v; want %d", len(got), err, tt.want)
			}
		})
	}
}

func TestCreateAndUpdateWorkflow(t *testing.T) {
	ctx := context.Background()
	b := newFakeBackend(t, Backend{})
	wf := &v1alpha2.Workflow{
		ObjectMeta: metav1.ObjectMeta{Name: "wf", Namespace: "tink"},
		Spec:       v1alpha2.WorkflowSpec{Tasks: []v1alpha2.WorkflowTask{{Name: "task-1", Target: v1alpha2.WorkflowTaskTarget{AgentID: "agent1"}}}},
	}
	if err := b.CreateWorkflow(ctx, wf); err != nil {
		t.Fatal(err)
	}
	if err := b.CreateWorkflow(ctx, &v1alpha2.Workflow{ObjectMeta: metav1.ObjectMeta{Name: "wf", Namespace: "tink"}}); !apierrors.IsAlreadyExists(err) {
		t.Fatalf("err = %v, want already exists", err)
	}
	read := func() *v1alpha2.Workflow {
		t.Helper()
		got := &v1alpha2.Workflow{}
		if err := b.cluster.GetClient().Get(ctx, client.ObjectKeyFromObject(wf), got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	updated := read()
	updated.Spec.Vars = map[string]string{"a": "b"}
	if err := b.UpdateWorkflow(ctx, updated, data.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	status := read()
	status.Status.Tasks = []v1alpha2.WorkflowTaskStatus{{Name: "task-1", AgentID: "agent1", State: v1alpha2.WorkflowTaskStateRunning}}
	if err := b.UpdateWorkflow(ctx, status, data.UpdateOptions{StatusOnly: true}); err != nil {
		t.Fatal(err)
	}
	original := read()
	patched := original.DeepCopy()
	patched.Status.Tasks[0].Message = "patched"
	if err := b.UpdateWorkflow(ctx, patched, data.UpdateOptions{StatusOnly: true, PatchFrom: original}); err != nil {
		t.Fatal(err)
	}
	original = read()
	patched = original.DeepCopy()
	patched.Spec.Vars["c"] = "d"
	if err := b.UpdateWorkflow(ctx, patched, data.UpdateOptions{PatchFrom: original}); err != nil {
		t.Fatal(err)
	}
	got := read()
	if got.Spec.Vars["a"] != "b" || got.Spec.Vars["c"] != "d" || len(got.Status.Tasks) != 1 || got.Status.Tasks[0].AgentID != "agent1" || got.Status.Tasks[0].Message != "patched" {
		t.Fatalf("got spec %+v status %+v; want every update and patch", got.Spec, got.Status.Tasks)
	}
	if listed, err := b.ListWorkflows(ctx, data.WorkflowFilter{ByAgentID: "agent1"}); err != nil || len(listed) != 1 {
		t.Fatalf("listed %v, %v; want the Workflow by its current agent", listed, err)
	}

	missing := &v1alpha2.Workflow{ObjectMeta: metav1.ObjectMeta{Name: "missing", Namespace: "tink"}}
	for name, opts := range map[string]data.UpdateOptions{
		"update":       {},
		"status":       {StatusOnly: true},
		"patch":        {PatchFrom: missing.DeepCopy()},
		"status patch": {StatusOnly: true, PatchFrom: missing.DeepCopy()},
	} {
		if err := b.UpdateWorkflow(ctx, missing, opts); !apierrors.IsNotFound(err) {
			t.Errorf("%s: err = %v, want not found", name, err)
		}
	}
	if err := b.UpdateWorkflow(ctx, missing, data.UpdateOptions{RawPatch: []byte("{}")}); err == nil {
		t.Fatal("want an error for a raw patch without a type")
	}
}
