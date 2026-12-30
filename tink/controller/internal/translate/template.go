package translate

import (
	"context"
	"fmt"

	"github.com/tinkerbell/tinkerbell/api/conversion"
	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// TemplateReconciler replaces each Template with Tasks: the Template's tasks
// translated to v1alpha2, when its data allows it. The Tasks are annotated with
// the Template's name and with what else it said about them (see
// EnsureTemplateTasks), so that what names the Template, a v1alpha1 Workflow or a
// WorkflowRuleSet, runs them in its place. Once they are all there the Template is
// deleted.
//
// A Template that cannot be replaced stays, annotated with the reason, and
// Workflows render it as before: one that does not translate, or one a task of
// which would be a Task whose name somebody else's Task has. A Template that is
// created again, e.g. by the manifests it came from, is translated into the Tasks
// that follow it and deleted again.
type TemplateReconciler struct {
	client   client.Client
	recorder events.EventRecorder
}

// NewTemplateReconciler returns a TemplateReconciler.
func NewTemplateReconciler(c client.Client, recorder events.EventRecorder) *TemplateReconciler {
	return &TemplateReconciler{client: c, recorder: recorder}
}

// SetupWithManager registers the reconciler, for Templates and the Tasks that follow them.
func (r *TemplateReconciler) SetupWithManager(mgr ctrl.Manager, opts controller.Options) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("template-translation").
		WithOptions(opts).
		For(&v1alpha1.Template{}).
		Watches(&v1alpha2.Task{}, handler.EnqueueRequestsFromMapFunc(templateOfTask)).
		Complete(r)
}

// templateOfTask returns the Template that the Task obj follows.
func templateOfTask(_ context.Context, obj client.Object) []reconcile.Request {
	task, ok := obj.(*v1alpha2.Task)
	if !ok || conversion.TaskTemplate(task) == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: task.Namespace, Name: conversion.TaskTemplate(task)}}}
}

// +kubebuilder:rbac:groups=tinkerbell.org,resources=templates,verbs=get;list;watch;patch;delete
// +kubebuilder:rbac:groups=tinkerbell.org,resources=tasks,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile translates a Template to Tasks and then deletes the Template. A
// Template that does not translate is annotated with the reason, and no Task
// follows it.
func (r *TemplateReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	tpl := &v1alpha1.Template{}
	if err := r.client.Get(ctx, req.NamespacedName, tpl); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	if !tpl.DeletionTimestamp.IsZero() {
		// Its Tasks stay: they are what replaces it.
		return reconcile.Result{}, nil
	}

	conv, err := ConvertTemplate(tpl)
	inTheWay := ""
	if err == nil {
		inTheWay, err = EnsureTemplateTasks(ctx, r.client, tpl, conv)
	}
	if err != nil && !IsNotTranslated(err) {
		return reconcile.Result{}, err
	}
	var reason string
	switch {
	case err != nil:
		reason = err.Error()
		if _, derr := EnsureTemplateTasks(ctx, r.client, tpl, nil); derr != nil {
			return reconcile.Result{}, derr
		}
	case inTheWay != "":
		// Somebody's Task: with it in place of the translation, what runs the Template's Tasks
		// would run theirs. The Tasks that do follow the Template stay.
		reason = fmt.Sprintf("task %q already exists and was not translated from this template; delete the task, or annotate it %s=%s to have the translation replace it",
			inTheWay, conversion.AnnotationTemplate, tpl.Name)
	default:
		if err := deleteReplaced(ctx, r.client, tpl); err != nil {
			return reconcile.Result{}, err
		}
		ctrl.LoggerFrom(ctx).Info("deleted Template, replaced by the v1alpha2 Tasks translated from it")
		return reconcile.Result{}, nil
	}
	changed, perr := setTranslationAnnotation(ctx, r.client, tpl, reason)
	if perr != nil {
		return reconcile.Result{}, perr
	}
	if changed {
		ctrl.LoggerFrom(ctx).Info("template is not replaced by v1alpha2 Tasks and is kept; Workflows using it run in v1alpha1 compatibility mode", "reason", reason)
		r.recorder.Eventf(tpl, nil, corev1.EventTypeWarning, reasonTranslationFailed, "TranslateToTasks", "not translated to v1alpha2 Tasks: %s", reason)
	}
	return reconcile.Result{}, nil
}
