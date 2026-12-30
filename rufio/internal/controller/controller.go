package controller

import (
	"context"
	"fmt"
	"time"

	"github.com/cenkalti/backoff/v5"
	"github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	bmcv2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
)

const (
	trueString = "true"

	// defaultBMCConnectTimeout is used when the caller leaves the BMC connect timeout unset.
	defaultBMCConnectTimeout = time.Minute
)

var schemeBuilder = runtime.NewSchemeBuilder(
	scheme.AddToScheme,
	// The deprecated bmc Machine and Task, which only exist in v1alpha1.
	bmc.AddToScheme,
	// Jobs.
	bmcv2.AddToScheme,
	// Hardware: its BMC connection, conditions and status.attributes.outOfBand.
	v1alpha2.AddToScheme,
)

// AddToScheme adds the types the Rufio controllers read and write to s.
func AddToScheme(s *runtime.Scheme) error {
	return schemeBuilder.AddToScheme(s)
}

// DefaultScheme returns a scheme with all the types necessary for the Rufio controller.
func DefaultScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = schemeBuilder.AddToScheme(s)
	return s
}

// Reconciler is a type for managing Workflows.
type Reconciler struct {
	client  client.Client
	nowFunc func() time.Time
	backoff *backoff.ExponentialBackOff
}

// DisableConfigMapCache makes the manager's client read ConfigMaps straight from the API server.
// ConfigMaps are read rarely and one at a time (a Secure Boot certificate), and a cached read
// would need list and watch on every ConfigMap in the cluster and would block until the informer
// syncs, hanging the Task reconciler when that access isn't granted. A direct read only needs get
// on the referenced ConfigMap.
func DisableConfigMapCache(opts *ctrl.Options) {
	if opts.Client.Cache == nil {
		opts.Client.Cache = &client.CacheOptions{}
	}
	opts.Client.Cache.DisableFor = append(opts.Client.Cache.DisableFor, &corev1.ConfigMap{})
}

// SetupWithManager registers the Rufio controllers with mgr, a manager whose scheme has the types
// of AddToScheme and whose options went through DisableConfigMapCache. opts applies to each of the
// controllers: how many reconciles it runs at once, whether it waits for the manager to be elected
// leader, and its logger.
func SetupWithManager(ctx context.Context, mgr ctrl.Manager, bmcConnectTimeout, powerCheckInterval, inventoryRefreshInterval time.Duration, inventoryCollectionEnabled bool, opts ctrlcontroller.Options) error {
	if bmcConnectTimeout <= 0 {
		bmcConnectTimeout = defaultBMCConnectTimeout
	}

	if err := NewReconciler(mgr.GetClient()).SetupWithManager(ctx, mgr, NewClientFunc(bmcConnectTimeout), powerCheckInterval, inventoryRefreshInterval, inventoryCollectionEnabled, opts); err != nil {
		return fmt.Errorf("unable to create reconciler: %w", err)
	}

	return nil
}

// TODO(jacobweinstock): add functional arguments to the signature.
// TODO(jacobweinstock): write functional argument for customizing the backoff.
func NewReconciler(c client.Client) *Reconciler {
	bo := backoff.NewExponentialBackOff()
	bo.MaxInterval = 5 * time.Second
	return &Reconciler{
		client:  c,
		nowFunc: time.Now,
		backoff: bo,
	}
}

// SetupWithManager sets up the Rufio controllers with the Manager:
//   - Jobs, which run BMC operations;
//   - Hardware with a BMC connection of its own, polled for its power state and inventory;
//   - the bmc Tasks, each of which runs one BMC action;
//   - the bmc Machines, polled like Hardware;
//   - the migrations of the Tasks of a Job into the Job, and of the Machine of a Hardware into the
//     Hardware (see migration.go).
//
// bmc Tasks and Machines only exist in v1alpha1. What is for a kind whose CRD is not installed is left
// out, so Rufio runs without the two.
func (r *Reconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager, bmcClient ClientFunc, powerCheckInterval, inventoryRefreshInterval time.Duration, inventoryCollectionEnabled bool, opts ctrlcontroller.Options) error {
	legacy, err := installedLegacyKinds(mgr.GetRESTMapper())
	if err != nil {
		return err
	}

	indexer := mgr.GetFieldIndexer()
	if err := indexer.IndexField(ctx, &v1alpha2.Hardware{}, hardwareBMCRefIndexKey, hardwareBMCRefIndexFunc); err != nil {
		return fmt.Errorf("unable to index Hardware by bmcRef: %w", err)
	}
	if err := indexer.IndexField(ctx, &v1alpha2.Hardware{}, hardwareMachineIndexKey, hardwareMachineIndexFunc); err != nil {
		return fmt.Errorf("unable to index Hardware by translated Machine: %w", err)
	}
	if legacy.tasks {
		if err := indexer.IndexField(ctx, &bmc.Task{}, taskJobIndexKey, taskJobIndexFunc); err != nil {
			return fmt.Errorf("unable to index Tasks by Job: %w", err)
		}
	}

	if legacy.machines {
		if err := NewMachineReconciler(mgr.GetClient(), mgr.GetEventRecorder("machine-controller"), bmcClient, powerCheckInterval, inventoryRefreshInterval, inventoryCollectionEnabled).SetupWithManager(ctx, mgr, opts); err != nil {
			return fmt.Errorf("unable to create Machines controller: %w", err)
		}
	}

	if err := NewHardwareReconciler(mgr.GetClient(), mgr.GetEventRecorder("hardware-controller"), bmcClient, powerCheckInterval, inventoryRefreshInterval, inventoryCollectionEnabled).SetupWithManager(mgr, opts, legacy.machines); err != nil {
		return fmt.Errorf("unable to create Hardware controller: %w", err)
	}

	if err := NewJobReconciler(mgr.GetClient(), mgr.GetAPIReader(), bmcClient).SetupWithManager(ctx, mgr, opts, legacy.tasks); err != nil {
		return fmt.Errorf("unable to create Jobs controller: %w", err)
	}

	if legacy.tasks {
		if err := NewTaskReconciler(mgr.GetClient(), bmcClient).SetupWithManager(mgr, opts); err != nil {
			return fmt.Errorf("unable to create Tasks controller: %w", err)
		}
	}

	return setupMigrations(mgr, legacy, opts)
}
