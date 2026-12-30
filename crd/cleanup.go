package crd

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	apiv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
)

const (
	// DeprecatedVersion is the API version that v1alpha2 replaces.
	DeprecatedVersion = "v1alpha1"

	// DefaultCleanupGrace is how long the kinds only the deprecated version has must have been without
	// an object before their CRDs are deleted, and how old a CRD must be to be deleted when Tinkerbell
	// starts. Whoever installs Tinkerbell may apply objects of these kinds right after its CRDs, and
	// they are replaced and deleted within moments: without a pause the CRDs would be gone between two
	// objects of one set of manifests, or before the first.
	DefaultCleanupGrace = 2 * time.Minute
	// DefaultCleanupInterval is how often the CRDs are looked at.
	DefaultCleanupInterval = 30 * time.Second

	// cleanupFieldManager is the field manager the cleanup writes CRDs as. It gives up what it wrote
	// (see Cleanup.release), so the name is on a CRD only between two requests.
	cleanupFieldManager = "tinkerbell-cleanup"
)

// Cleanup takes the deprecated API version, v1alpha1, out of the CRDs of a cluster once nothing of it
// is left, so that an upgrade ends with a cluster that has v1alpha2 alone:
//
//   - the CRDs of the kinds only v1alpha1 has (Template, WorkflowRuleSet, bmc Machine and bmc Task)
//     are deleted once none of them has had an object for the grace period. The controllers that
//     replace these objects with their v1alpha2 form delete each one they replaced, so that is when
//     the migration of these kinds is over. An object that cannot be replaced stays, and keeps all
//     four CRDs;
//   - the CRDs of the kinds both versions have (Hardware, Workflow and bmc Job) then stop serving
//     v1alpha1. The version stays in the CRD, unserved: objects written as v1alpha1 are still stored
//     that way until something writes them, and the API server reads them through the version that is
//     listed.
//
// Nothing is put back: a CRD that is installed again is cleaned up again.
type Cleanup struct {
	crds    clientset.Interface
	objects metadata.Interface
	logger  logr.Logger
	// Grace and Interval are DefaultCleanupGrace and DefaultCleanupInterval unless set.
	Grace    time.Duration
	Interval time.Duration
	// Now is the clock, time.Now unless set.
	Now func() time.Time

	// emptySince is when the kinds only v1alpha1 has were first seen without an object, zero while
	// one of them has one.
	emptySince time.Time
	// reported is what was last logged about the state of the cleanup, which is logged when it changes.
	reported string
}

// NewCleanup returns a Cleanup of the cluster cfg is for.
func NewCleanup(cfg *rest.Config, logger logr.Logger) (*Cleanup, error) {
	crds, err := clientset.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create the CRD client: %w", err)
	}
	objects, err := metadata.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create the metadata client: %w", err)
	}
	return NewCleanupFor(crds, objects, logger), nil
}

// NewCleanupFor returns a Cleanup that uses the given clients.
func NewCleanupFor(crds clientset.Interface, objects metadata.Interface, logger logr.Logger) *Cleanup {
	return &Cleanup{crds: crds, objects: objects, logger: logger, Grace: DefaultCleanupGrace, Interval: DefaultCleanupInterval, Now: time.Now}
}

// DeprecatedCRDs returns the names of the CRDs that have the deprecated version: of the kinds only it
// has, and of the kinds the current version has too.
func DeprecatedCRDs() (only, shared []string) {
	for name := range CRDsByVersion[DeprecatedVersion] {
		current := false
		for version, crds := range CRDsByVersion {
			if _, ok := crds[name]; ok && version != DeprecatedVersion {
				current = true
			}
		}
		if current {
			shared = append(shared, name)
		} else {
			only = append(only, name)
		}
	}
	slices.Sort(only)
	slices.Sort(shared)
	return only, shared
}

// Run looks at the CRDs every interval until ctx is done. It returns early, without an error, when
// its credential may not read or write CRDs: a namespaced credential, with which there is nothing
// for it to do.
func (c *Cleanup) Run(ctx context.Context) error {
	ticker := time.NewTicker(c.Interval)
	defer ticker.Stop()
	for {
		if err := c.Step(ctx); err != nil {
			if apierrors.IsForbidden(err) {
				c.logger.Info("not cleaning up the v1alpha1 CRDs: not permitted to", "error", err.Error())
				return nil
			}
			if ctx.Err() != nil {
				return nil
			}
			c.logger.Error(err, "cleaning up the v1alpha1 CRDs failed, trying again")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// Settle does at once all that needs no waiting, and returns when it is done or timeout has passed:
// it deletes the CRDs of the kinds only v1alpha1 has when none of them has an object now, waits for
// them to be gone, and stops serving v1alpha1.
//
// It is for the start of Tinkerbell, which decides then which kinds it has controllers for. Kinds
// that have no object when it starts are not in use, unless their CRDs were installed within the
// grace period: whoever installed those may be about to create objects, so they are left to Run,
// which deletes them when they have stayed empty.
//
// It reports whether nothing of v1alpha1 is installed or served any more.
func (c *Cleanup) Settle(ctx context.Context, timeout time.Duration) (bool, error) {
	// The time of the wait is the time that passes, whatever clock the grace period is told by.
	deadline := time.Now().Add(timeout)
	for {
		state, err := c.pass(ctx, true)
		if err != nil {
			return false, err
		}
		if state != cleanupDeleting || !time.Now().Before(deadline) {
			return state == cleanupDone, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(settlePoll):
		}
	}
}

// Step does what can be done now, and leaves the rest to the next call.
func (c *Cleanup) Step(ctx context.Context) error {
	_, err := c.pass(ctx, false)
	return err
}

// cleanupState is how far the cleanup is.
type cleanupState int

const (
	// cleanupWaiting: objects of the kinds only v1alpha1 has remain, or the grace period is not over.
	cleanupWaiting cleanupState = iota
	// cleanupDeleting: the CRDs of those kinds are being deleted.
	cleanupDeleting
	// cleanupDone: nothing of v1alpha1 is installed or served.
	cleanupDone

	// settlePoll is how often Settle looks whether the CRDs it deleted are gone.
	settlePoll = 250 * time.Millisecond
)

// pass looks at the CRDs once and does what can be done now. When settling, the pause before the CRDs of the kinds only v1alpha1 has are
// deleted is told by the age of the CRDs, and not by how long they were seen empty.
func (c *Cleanup) pass(ctx context.Context, settling bool) (cleanupState, error) {
	only, shared := DeprecatedCRDs()

	var installed []*apiv1.CustomResourceDefinition
	var inUse, deleting []string
	for _, name := range only {
		def, err := c.crds.ApiextensionsV1().CustomResourceDefinitions().Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return cleanupWaiting, fmt.Errorf("failed to get CRD %s: %w", name, err)
		}
		if !def.DeletionTimestamp.IsZero() {
			deleting = append(deleting, name)
			continue
		}
		version, served := servedVersion(def)
		if !served {
			// Whoever stopped serving it retired the kind that way. What it still stores cannot be
			// seen, so it is not deleted, and nothing can be written to it, so it is not waited for.
			continue
		}
		used, err := c.hasObjects(ctx, def, version)
		if err != nil {
			return cleanupWaiting, err
		}
		if used {
			inUse = append(inUse, name)
		}
		installed = append(installed, def)
	}

	switch {
	case len(inUse) > 0:
		c.emptySince = time.Time{}
		c.report("v1alpha1 objects that were not replaced remain: keeping the v1alpha1 CRDs", "kinds", strings.Join(inUse, ","))
		return cleanupWaiting, nil
	case len(installed) > 0:
		if c.emptySince.IsZero() {
			c.emptySince = c.Now()
		}
		if settling && c.installedSince(installed) < c.Grace {
			c.report("the CRDs of the kinds only v1alpha1 has were installed a moment ago: they are deleted when they have had no object for the grace period", "grace", c.Grace.String())
			return cleanupWaiting, nil
		}
		if !settling && c.Now().Sub(c.emptySince) < c.Grace {
			c.report("nothing of the kinds only v1alpha1 has is left: their CRDs are deleted when that has been so for the grace period", "grace", c.Grace.String())
			return cleanupWaiting, nil
		}
		return c.delete(ctx, installed)
	case len(deleting) > 0:
		return cleanupDeleting, nil
	}

	unserved := false
	for _, name := range shared {
		changed, err := c.unserve(ctx, name)
		if err != nil {
			return cleanupWaiting, err
		}
		unserved = unserved || changed
	}
	if unserved {
		// The garbage collector knows an object by the version it first saw it as.
		c.logger.Info("v1alpha1 is no longer served: the cluster has the v1alpha2 API alone. " +
			"Restart kube-controller-manager if it has been running since before v1alpha2 was installed: " +
			"until then the garbage collector may not collect the Hardware, Workflows and Jobs it first saw as v1alpha1")
	}
	c.report("nothing of v1alpha1 is installed or served")

	return cleanupDone, nil
}

// installedSince returns how long ago the newest of defs was installed.
func (c *Cleanup) installedSince(defs []*apiv1.CustomResourceDefinition) time.Duration {
	var newest time.Time
	for _, def := range defs {
		if def.CreationTimestamp.After(newest) {
			newest = def.CreationTimestamp.Time
		}
	}
	return c.Now().Sub(newest)
}

// report logs msg when it is not what was logged last.
func (c *Cleanup) report(msg string, keysAndValues ...any) {
	state := fmt.Sprint(msg, keysAndValues)
	if state == c.reported {
		return
	}
	c.reported = state
	c.logger.Info(msg, keysAndValues...)
}

// servedVersion returns the version objects of def are listed as: the one that is stored, when it is
// served, or else any that is.
func servedVersion(def *apiv1.CustomResourceDefinition) (string, bool) {
	name := ""
	for _, v := range def.Spec.Versions {
		if v.Served && (v.Storage || name == "") {
			name = v.Name
		}
	}
	return name, name != ""
}

// hasObjects reports whether there is an object of the kind of def, in any namespace.
func (c *Cleanup) hasObjects(ctx context.Context, def *apiv1.CustomResourceDefinition, version string) (bool, error) {
	gvr := schema.GroupVersionResource{Group: def.Spec.Group, Version: version, Resource: def.Spec.Names.Plural}
	list, err := c.objects.Resource(gvr).List(ctx, metav1.ListOptions{Limit: 1})
	if apierrors.IsNotFound(err) {
		// A CRD that is not served yet: it was installed a moment ago.
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to list %s: %w", gvr.GroupResource(), err)
	}
	return len(list.Items) > 0, nil
}

// delete deletes the CRDs of the kinds only v1alpha1 has, none of which has an object. The API server
// deletes the objects of a CRD with it, so each is looked at once more right before, and nothing is
// deleted when one of them has an object after all.
func (c *Cleanup) delete(ctx context.Context, defs []*apiv1.CustomResourceDefinition) (cleanupState, error) {
	for _, def := range defs {
		version, _ := servedVersion(def)
		used, err := c.hasObjects(ctx, def, version)
		if err != nil {
			return cleanupWaiting, err
		}
		if used {
			c.emptySince = time.Time{}
			return cleanupWaiting, nil
		}
	}
	for _, def := range defs {
		// The UID keeps this from deleting a CRD that was installed again since it was read.
		err := c.crds.ApiextensionsV1().CustomResourceDefinitions().Delete(ctx, def.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &def.UID}})
		if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
			continue
		}
		if err != nil {
			return cleanupWaiting, fmt.Errorf("failed to delete CRD %s: %w", def.Name, err)
		}
		c.logger.Info("deleted the CRD of a kind only v1alpha1 has: nothing of the kind is left", "crd", def.Name)
	}
	return cleanupDeleting, nil
}

// unserve stops the CRD name from serving v1alpha1, and reports whether it changed the CRD. A CRD
// that has no other version that is served and stored is left as it is.
func (c *Cleanup) unserve(ctx context.Context, name string) (bool, error) {
	defs := c.crds.ApiextensionsV1().CustomResourceDefinitions()
	def, err := defs.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to get CRD %s: %w", name, err)
	}
	deprecated, current := -1, false
	for i, v := range def.Spec.Versions {
		switch {
		case v.Name == DeprecatedVersion:
			deprecated = i
		case v.Served && v.Storage:
			current = true
		}
	}
	changed := false
	if deprecated >= 0 && def.Spec.Versions[deprecated].Served && current {
		def.Spec.Versions[deprecated].Served = false
		// The resource version of def keeps this from undoing a change made since it was read.
		def, err = defs.Update(ctx, def, metav1.UpdateOptions{FieldManager: cleanupFieldManager})
		if apierrors.IsConflict(err) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("failed to stop serving %s of CRD %s: %w", DeprecatedVersion, name, err)
		}
		changed = true
		c.logger.Info("stopped serving v1alpha1 of a CRD: nothing of the kinds only v1alpha1 has is left", "crd", name)
	}

	return changed, c.release(ctx, def)
}

// release gives up the fields of def that the cleanup wrote. A field belongs to the field manager that
// last wrote it, and whoever installs the CRDs by server-side apply, as Helm does, is refused a change
// to a field that belongs to another. With the cleanup's entry gone the versions of the CRD belong to
// the installer alone again, which can change them, and bring v1alpha1 back, without forcing.
func (c *Cleanup) release(ctx context.Context, def *apiv1.CustomResourceDefinition) error {
	kept := slices.DeleteFunc(slices.Clone(def.ManagedFields), func(e metav1.ManagedFieldsEntry) bool { return e.Manager == cleanupFieldManager })
	if len(kept) == len(def.ManagedFields) {
		return nil
	}
	if len(kept) == 0 {
		// An empty list means no change, and a list of one empty entry means none.
		kept = []metav1.ManagedFieldsEntry{{}}
	}
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"resourceVersion": def.ResourceVersion, "managedFields": kept}})
	if err != nil {
		return fmt.Errorf("failed to encode the managed fields of CRD %s: %w", def.Name, err)
	}
	_, err = c.crds.ApiextensionsV1().CustomResourceDefinitions().Patch(ctx, def.Name, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: cleanupFieldManager})
	if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
		// It changed since: the next step looks at it again.
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to give up the fields of CRD %s: %w", def.Name, err)
	}
	return nil
}
