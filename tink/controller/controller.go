package controller

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-logr/logr"
	"github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	"github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	bmcv1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"github.com/tinkerbell/tinkerbell/tink/controller/internal/translate"
	"github.com/tinkerbell/tinkerbell/tink/controller/internal/workflow"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	controllerruntime "sigs.k8s.io/controller-runtime"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
)

var schemeBuilder = runtime.NewSchemeBuilder(
	clientgoscheme.AddToScheme,
	tinkerbell.AddToScheme,
	bmc.AddToScheme,
	v1alpha2.AddToScheme,
	bmcv1alpha2.AddToScheme,
)

type Config struct {
	// EnableLeaderElection makes the Tink controllers wait until the manager they are registered
	// with is elected leader.
	EnableLeaderElection bool
	// LeaderElectionNamespace is the namespace of the manager's leader election Lease.
	LeaderElectionNamespace string
	ReferenceResolver       referenceResolver
	MaxConcurrentReconciles int
}

// referenceResolver renders Hardware and resolves the references of the objects the Workflow engine
// renders, as the kube backend does.
type referenceResolver interface {
	// RenderedHardwareV1Alpha1 is for Workflows run in v1alpha1 compatibility mode, which render
	// Templates with the v1alpha1 Hardware.
	RenderedHardwareV1Alpha1(ctx context.Context, hw *tinkerbell.Hardware) (*tinkerbell.Hardware, error)
	RenderedHardware(ctx context.Context, hw *v1alpha2.Hardware) (*v1alpha2.Hardware, error)
	ResolveReferencesFor(ctx context.Context, src types.NamespacedName, refs map[string]v1alpha2.Reference) (map[string]any, error)
}

type Option func(*Config)

func WithReferenceResolver(r referenceResolver) Option {
	return func(c *Config) {
		c.ReferenceResolver = r
	}
}

func WithEnableLeaderElection(enableLeaderElection bool) Option {
	return func(c *Config) {
		c.EnableLeaderElection = enableLeaderElection
	}
}

func WithLeaderElectionNamespace(namespace string) Option {
	return func(c *Config) {
		c.LeaderElectionNamespace = namespace
	}
}

func NewConfig(opts ...Option) *Config {
	defatuls := &Config{
		EnableLeaderElection:    true,
		MaxConcurrentReconciles: 1,
	}

	for _, opt := range opts {
		opt(defatuls)
	}

	return defatuls
}

// AddToScheme adds the types the Tink controllers read and write to s.
func AddToScheme(s *runtime.Scheme) error {
	return schemeBuilder.AddToScheme(s)
}

// SetupWithManager registers the Tink controllers with mgr, a manager whose scheme went through
// AddToScheme. The manager is the one the other controllers of Tinkerbell are registered with: it is
// the caller's to start, and its cache and its leader election are shared.
//
// The Tink controller therefore does not decide whether a leader is elected. It decides whether its
// controllers wait for one: with EnableLeaderElection they run in the replica that leads, and without
// it in every replica. log is the logger of the controllers.
func (c *Config) SetupWithManager(mgr controllerruntime.Manager, log logr.Logger) error {
	if c.ReferenceResolver == nil {
		return errors.New("reference resolver is required")
	}
	opts := ctrlcontroller.Options{NeedLeaderElection: &c.EnableLeaderElection, Logger: log}

	workflows := opts
	workflows.MaxConcurrentReconciles = c.MaxConcurrentReconciles
	if err := workflow.NewReconciler(mgr.GetClient(), c.ReferenceResolver).SetupWithManager(mgr, workflows); err != nil {
		return fmt.Errorf("setup workflow reconciler: %w", err)
	}

	// The v1alpha2 translations of the kinds only v1alpha1 has. Rule sets are translated with their
	// Template. A kind whose CRD is not installed has nothing to translate, so the Tink controller runs
	// without the two.
	legacy, err := translate.InstalledLegacyKinds(mgr.GetRESTMapper())
	if err != nil {
		return err
	}
	recorder := mgr.GetEventRecorder("tink-controller")
	if legacy.Templates {
		if err := translate.NewTemplateReconciler(mgr.GetClient(), recorder).SetupWithManager(mgr, opts); err != nil {
			return fmt.Errorf("setup template translation reconciler: %w", err)
		}
	}
	if legacy.RuleSets {
		if err := translate.NewRuleSetReconciler(mgr.GetClient(), recorder).SetupWithManager(mgr, opts, legacy.Templates); err != nil {
			return fmt.Errorf("setup workflowruleset translation reconciler: %w", err)
		}
	}

	return nil
}
