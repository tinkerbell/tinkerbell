package webhooks

import (
	"context"
	"fmt"
	"slices"

	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/pkg/backend/kube"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// HardwareMACIndex is the index of Hardware by the MAC addresses of its network interfaces, in
// lower case, that the Hardware validation reads.
const HardwareMACIndex = ".spec.networkInterfaces.mac"

// IndexHardware adds HardwareMACIndex to indexer, which is that of the cache Hardware.Reader reads.
func IndexHardware(ctx context.Context, indexer client.FieldIndexer) error {
	if err := indexer.IndexField(ctx, &v1alpha2.Hardware{}, HardwareMACIndex, kube.MACAddrs); err != nil {
		return fmt.Errorf("indexing Hardware by MAC address: %w", err)
	}
	return nil
}

// Hardware validates Hardware: a MAC address belongs to one Hardware.
//
// Tinkerbell finds the Hardware of a machine by its MAC address, and finds none when two have it:
// neither machine then boots, and neither Hardware says why. A Hardware is rejected when it takes a
// MAC address that another Hardware has, in any namespace Tinkerbell reads.
//
// The check reads a cache, so it is not a guarantee: two Hardware created at the same moment can
// both be admitted. On an update only the MAC addresses the update adds are checked, so that
// Hardware that shared one before this validation existed can still be written.
type Hardware struct {
	// Reader lists Hardware by HardwareMACIndex (see IndexHardware).
	Reader client.Reader
}

var _ admission.Validator[*v1alpha2.Hardware] = &Hardware{}

// +kubebuilder:webhook:verbs=create;update,path=/validate-tinkerbell-org-v1alpha2-hardware,mutating=false,failurePolicy=fail,matchPolicy=Equivalent,groups=tinkerbell.org,resources=hardware,versions=v1alpha2,name=validation.hardware.tinkerbell.org,sideEffects=None,admissionReviewVersions=v1

// ValidateCreate implements admission.Validator.
func (w *Hardware) ValidateCreate(ctx context.Context, hw *v1alpha2.Hardware) (admission.Warnings, error) {
	return nil, w.validate(ctx, hw, kube.GetMACs(hw))
}

// ValidateUpdate implements admission.Validator.
func (w *Hardware) ValidateUpdate(ctx context.Context, oldHW, newHW *v1alpha2.Hardware) (admission.Warnings, error) {
	had := kube.GetMACs(oldHW)
	var added []string
	for _, mac := range kube.GetMACs(newHW) {
		if !slices.Contains(had, mac) {
			added = append(added, mac)
		}
	}
	return nil, w.validate(ctx, newHW, added)
}

// ValidateDelete implements admission.Validator.
func (w *Hardware) ValidateDelete(context.Context, *v1alpha2.Hardware) (admission.Warnings, error) {
	return nil, nil
}

// validate rejects hw when another Hardware has one of macs.
func (w *Hardware) validate(ctx context.Context, hw *v1alpha2.Hardware, macs []string) error {
	var errs field.ErrorList
	for _, mac := range macs {
		others := &v1alpha2.HardwareList{}
		if err := w.Reader.List(ctx, others, client.MatchingFields{HardwareMACIndex: mac}); err != nil {
			return fmt.Errorf("listing the Hardware with MAC address %s: %w", mac, err)
		}
		for i := range others.Items {
			other := &others.Items[i]
			if other.Namespace == hw.Namespace && other.Name == hw.Name {
				continue
			}
			errs = append(errs, field.Duplicate(field.NewPath("spec", "networkInterfaces").Key(mac),
				fmt.Sprintf("%s: Hardware %s/%s has it", mac, other.Namespace, other.Name)))
		}
	}
	return invalid(v1alpha2.GroupVersion.WithKind("Hardware").GroupKind(), hw.Name, errs)
}
