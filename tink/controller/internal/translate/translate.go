// Package translate keeps the v1alpha2 translations of the kinds only v1alpha1
// has: the Tasks of each Template and the Policy of each WorkflowRuleSet. A
// translation follows what it was translated from while an annotation on it says
// so, and is not owned by it. Once the translation is there it replaces what it
// was translated from, which is deleted: v1alpha2 has no Template and no
// WorkflowRuleSet. What names a Template that is gone, a v1alpha1 Workflow or a
// WorkflowRuleSet, uses the Tasks that replaced it (TemplateFromTasks).
package translate

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/tinkerbell/tinkerbell/api/conversion"
	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/pkg/template/funcmap"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// AnnotationTranslation is set on a Template or WorkflowRuleSet that has no
// v1alpha2 translation, to the reason why (see conversion.AnnotationTranslation).
const AnnotationTranslation = conversion.AnnotationTranslation

// LegacyKinds says which of the kinds that only v1alpha1 has are installed in the cluster.
type LegacyKinds struct {
	Templates bool
	RuleSets  bool
}

// InstalledLegacyKinds asks the API server, through mapper, which of the kinds that only v1alpha1 has
// it serves. A kind whose CRD was removed, as it can be once nothing of the kind is left, has nothing
// to translate and cannot be watched: a controller that watches it would keep the manager from
// starting.
//
// The answer is the one at startup. A CRD that is installed later is seen when the controller starts
// again.
func InstalledLegacyKinds(mapper meta.RESTMapper) (LegacyKinds, error) {
	var out LegacyKinds
	for kind, installed := range map[string]*bool{"Template": &out.Templates, "WorkflowRuleSet": &out.RuleSets} {
		gvk := v1alpha1.GroupVersion.WithKind(kind)
		switch _, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version); {
		case err == nil:
			*installed = true
		case !meta.IsNoMatchError(err):
			return LegacyKinds{}, fmt.Errorf("finding out whether the kind %s is installed: %w", gvk, err)
		}
	}
	return out, nil
}

// reasonTranslationFailed is the reason of the Warning event emitted when an
// object stops translating, or first fails to.
const reasonTranslationFailed = "TranslationFailed"

// NotTranslatedError is a reason an object has no v1alpha2 translation. The
// reason is recorded on the object; other errors are retried.
type NotTranslatedError struct{ Reason string }

func (e NotTranslatedError) Error() string { return e.Reason }

func notTranslated(format string, args ...any) error {
	return NotTranslatedError{Reason: fmt.Sprintf(format, args...)}
}

// IsNotTranslated reports whether err says why an object has no translation,
// rather than that translating it failed.
func IsNotTranslated(err error) bool {
	var nt NotTranslatedError
	return errors.As(err, &nt) || conversion.IsNotConvertible(err)
}

// ConvertTemplate converts the data of tpl to v1alpha2 Tasks, with the
// template functions Templates are rendered with.
func ConvertTemplate(tpl *v1alpha1.Template) (*conversion.TemplateConversion, error) {
	if tpl.Spec.Data == nil {
		return nil, notTranslated("template has no data")
	}
	return conversion.ConvertTemplate(*tpl.Spec.Data, funcmap.New())
}

// EnsureTemplateTasks makes the Tasks that follow tpl match conv, its conversion: it creates the Tasks
// conversion.TemplateTasks describes, updates those that follow tpl, and deletes the Tasks that follow
// tpl and that conv no longer has. With a nil conv, for a Template that does not translate, it deletes
// all of them.
//
// A Task follows the Template its conversion.AnnotationTemplate annotation names, and nothing else
// ties the two: the Template does not own the Task, so the Task stays when the Template is deleted,
// which is how a Template is replaced by its Tasks. A Task of the name of a translation that does not
// follow tpl is somebody's, who wrote it or took it over by removing the annotation, and is left as it
// is. This is what the bmc Machine of a Hardware does with its spec.bmc.
//
// It returns the name of such a Task, if there is one: the Tasks that follow tpl are then not all of
// its tasks, and do not replace it.
func EnsureTemplateTasks(ctx context.Context, c client.Client, tpl *v1alpha1.Template, conv *conversion.TemplateConversion) (string, error) {
	follows := func(task *v1alpha2.Task) bool { return conversion.TaskTemplate(task) == tpl.Name }
	wanted := map[string]bool{}
	inTheWay := ""
	if conv != nil {
		for _, task := range conversion.TemplateTasks(tpl, conv) {
			wanted[task.Name] = true
			followed, err := ensureFollowing(ctx, c, &task, &v1alpha2.Task{}, follows, func(existing, want *v1alpha2.Task) bool {
				// A Task translated before Tasks followed by annotation is owned by its Template.
				changed := conversion.DropTemplateOwner(existing)
				if !equality.Semantic.DeepEqual(existing.Spec, want.Spec) {
					existing.Spec = want.Spec
					changed = true
				}
				if !hasAnnotations(existing, want.Annotations) {
					existing.Annotations = mergeAnnotations(existing.Annotations, want.Annotations)
					changed = true
				}
				return changed
			})
			if err != nil {
				return "", err
			}
			if !followed && inTheWay == "" {
				inTheWay = task.Name
			}
		}
	}

	tasks := &v1alpha2.TaskList{}
	if err := c.List(ctx, tasks, client.InNamespace(tpl.Namespace)); err != nil {
		return "", fmt.Errorf("listing tasks of template %s/%s: %w", tpl.Namespace, tpl.Name, err)
	}
	for i := range tasks.Items {
		task := &tasks.Items[i]
		if wanted[task.Name] || !follows(task) {
			continue
		}
		if err := c.Delete(ctx, task); client.IgnoreNotFound(err) != nil {
			return "", fmt.Errorf("deleting task %s/%s that template %s no longer has: %w", task.Namespace, task.Name, tpl.Name, err)
		}
	}
	return inTheWay, nil
}

// TemplateFromTasks returns the conversion of the Template name as the Tasks that replaced it hold it
// (see conversion.TemplateFromTasks), and the names of those Tasks. It returns nil when no Task follows
// the Template, and an error that IsNotTranslated when its Tasks are no longer all there.
func TemplateFromTasks(ctx context.Context, c client.Reader, namespace, name string) (*conversion.TemplateConversion, []string, error) {
	tasks := &v1alpha2.TaskList{}
	if err := c.List(ctx, tasks, client.InNamespace(namespace)); err != nil {
		return nil, nil, fmt.Errorf("listing the tasks that replaced template %s/%s: %w", namespace, name, err)
	}
	return conversion.TemplateFromTasks(name, tasks.Items)
}

// deleteReplaced deletes obj, a Template or WorkflowRuleSet that its translation has replaced.
//
// What obj owns must outlive it, and is released first (see release). The deletion itself does not ask
// the API server to orphan what obj owns: that leaves obj in place, marked as being deleted, until a
// garbage collector has done so, and Tinkerbell runs where there is none.
func deleteReplaced(ctx context.Context, c client.Client, obj client.Object) error {
	// The UID keeps this from deleting an object that was created again since it was read.
	uid := obj.GetUID()
	err := c.Delete(ctx, obj,
		client.PropagationPolicy(metav1.DeletePropagationBackground),
		client.Preconditions{UID: &uid})
	if client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("deleting %T %s/%s, which its translation replaced: %w", obj, obj.GetNamespace(), obj.GetName(), err)
	}
	return nil
}

// release removes owner from the owners of the objects in owned, a list of the objects of one kind in
// the namespace of owner, so that deleting owner does not delete them. An object that changed since it
// was listed is not written: the error has the caller start over.
func release(ctx context.Context, c client.Client, owner client.Object, owned client.ObjectList) error {
	if err := c.List(ctx, owned, client.InNamespace(owner.GetNamespace())); err != nil {
		return fmt.Errorf("listing what %T %s/%s owns: %w", owner, owner.GetNamespace(), owner.GetName(), err)
	}
	return meta.EachListItem(owned, func(item runtime.Object) error {
		obj, ok := item.(client.Object)
		if !ok {
			return fmt.Errorf("%T is not an object", item)
		}
		refs := obj.GetOwnerReferences()
		kept := slices.DeleteFunc(slices.Clone(refs), func(ref metav1.OwnerReference) bool { return ref.UID == owner.GetUID() })
		if len(kept) == len(refs) {
			return nil
		}
		original, ok := obj.DeepCopyObject().(client.Object)
		if !ok {
			return fmt.Errorf("copying %T", obj)
		}
		obj.SetOwnerReferences(kept)
		if err := c.Patch(ctx, obj, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
			return fmt.Errorf("releasing %T %s/%s from %T %s, which is deleted: %w", obj, obj.GetNamespace(), obj.GetName(), owner, owner.GetName(), err)
		}
		return nil
	})
}

// ensureFollowing creates want, or updates the existing object of its name with update when that
// reports a change. existing is an empty object of want's type. An existing object that does not
// follow what want is a translation of is not changed, and ensureFollowing then returns false: the
// object of want's name is not the translation.
func ensureFollowing[T client.Object](ctx context.Context, c client.Client, want, existing T, follows func(T) bool, update func(existing, want T) bool) (bool, error) {
	key := client.ObjectKeyFromObject(want)
	kind := fmt.Sprintf("%T", want)
	err := c.Get(ctx, key, existing)
	if apierrors.IsNotFound(err) {
		err = c.Create(ctx, want)
		if err == nil {
			return true, nil
		}
		if !apierrors.IsAlreadyExists(err) {
			return false, fmt.Errorf("creating %s %s: %w", kind, key, err)
		}
		// Created meanwhile, e.g. by the other user of a Template's Tasks: once the cache has it, it is
		// checked like any existing object.
		if werr := wait.PollUntilContextTimeout(ctx, 50*time.Millisecond, 2*time.Second, true, func(ctx context.Context) (bool, error) {
			return c.Get(ctx, key, existing) == nil, nil
		}); werr != nil {
			return false, fmt.Errorf("creating %s %s: %w", kind, key, err)
		}
		err = nil
	}
	if err != nil {
		return false, fmt.Errorf("getting %s %s: %w", kind, key, err)
	}
	if !follows(existing) {
		return false, nil
	}
	if !update(existing, want) {
		return true, nil
	}
	if err := c.Update(ctx, existing); err != nil {
		return false, fmt.Errorf("updating %s %s: %w", kind, key, err)
	}
	return true, nil
}

func hasAnnotations(obj metav1.Object, want map[string]string) bool {
	have := obj.GetAnnotations()
	for k, v := range want {
		if got, ok := have[k]; !ok || got != v {
			return false
		}
	}
	return true
}

func mergeAnnotations(have, want map[string]string) map[string]string {
	out := maps.Clone(have)
	if out == nil {
		out = map[string]string{}
	}
	maps.Copy(out, want)
	return out
}

// setTranslationAnnotation records reason on obj, or removes the record when
// reason is empty. It reports whether the record changed.
func setTranslationAnnotation(ctx context.Context, c client.Client, obj client.Object, reason string) (bool, error) {
	current, has := obj.GetAnnotations()[AnnotationTranslation]
	if (reason == "" && !has) || (reason != "" && has && current == reason) {
		return false, nil
	}
	original, ok := obj.DeepCopyObject().(client.Object)
	if !ok {
		return false, fmt.Errorf("copying %T", obj)
	}
	ann := maps.Clone(obj.GetAnnotations())
	if reason == "" {
		delete(ann, AnnotationTranslation)
	} else {
		if ann == nil {
			ann = map[string]string{}
		}
		ann[AnnotationTranslation] = reason
	}
	obj.SetAnnotations(ann)
	if err := c.Patch(ctx, obj, client.MergeFrom(original)); err != nil {
		return false, fmt.Errorf("recording the v1alpha2 translation of %s/%s: %w", obj.GetNamespace(), obj.GetName(), err)
	}
	return true, nil
}
