package grpc

import (
	"context"
	"encoding/json"
	"fmt"
	"net"

	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/pkg/constant"
	"github.com/tinkerbell/tinkerbell/pkg/data"
	"github.com/tinkerbell/tinkerbell/pkg/journal"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	discoveryPrefix = "discovery-"
)

// Discover will create a Hardware object for an ID if it does not already exist.
// The attrs will be used to populate the Hardware object.
// If the Hardware object already exists, it will not be modified.
// If the Hardware object is created, it will be created in the namespace defined in the AutoDiscovery configuration.
func (h *Handler) Discover(ctx context.Context, agentID string, attrs *data.AgentAttributes) (*v1alpha2.Hardware, error) {
	ns := h.AutoCapabilities.Discovery.Namespace
	hwName, err := makeValidName(agentID, discoveryPrefix)
	if err != nil {
		journal.Log(ctx, "Error making discovery ID a valid Kubernetes name", "error", err)
		return nil, fmt.Errorf("failed to make discovery ID %s a valid Kubernetes name: %w", agentID, err)
	}
	journal.Log(ctx, "Discovering hardware", "agentID", agentID, "hardwareName", hwName, "namespace", ns)

	// Check if Hardware object already exists
	// name and namespace are empty because we want to check for existing Hardware objects with the agent ID across all namespaces.
	existing, err := h.AutoCapabilities.Discovery.FilterHardware(ctx, data.HardwareFilter{ByAgentID: agentID})
	if err == nil {
		// Hardware object already exists, do not modify
		journal.Log(ctx, "Hardware object already exists, skipping creation")
		return existing, nil
	}

	if foundMultipleHardware(err) {
		journal.Log(ctx, "Multiple hardware objects found for the same agent ID", "error", err)
		return nil, fmt.Errorf("multiple hardware objects found for agent ID %s: %w", agentID, err)
	}

	if !hardwareNotFound(err) {
		// Unexpected error occurred while checking for existing hardware
		journal.Log(ctx, "Error checking for existing hardware object", "error", err)
		return nil, fmt.Errorf("failed to check for existing hardware object %s/%s: %w", ns, hwName, err)
	}

	// Hardware object does not exist, create it
	journal.Log(ctx, "Hardware object does not exist, creating new one")

	// Create new Hardware object with basic metadata
	hw := &v1alpha2.Hardware{
		ObjectMeta: metav1.ObjectMeta{
			Name:      hwName,
			Namespace: ns,
			Labels: map[string]string{
				"tinkerbell.org/auto-discovered": "true",
			},
		},
		Spec: v1alpha2.HardwareSpec{
			Agent:     &v1alpha2.Agent{ID: agentID},
			Workflows: &v1alpha2.HardwareWorkflows{EnrollmentEnabled: toPtr(h.AutoCapabilities.Discovery.EnrollmentEnabled)},
		},
	}

	if hw.Annotations == nil {
		hw.Annotations = make(map[string]string)
	}

	if attrs != nil {
		if a, err := json.Marshal(attrs); err == nil {
			if len(a) > maxAnnotationSize {
				journal.Log(ctx, "agent attributes annotation exceeds size limit", "size", len(a), "limit", maxAnnotationSize)
				h.Logger.Info("Agent attributes annotation exceeds size limit, skipping annotation", "size", len(a), "limit", maxAnnotationSize, "agentID", agentID, "hardwareName", hwName, "namespace", ns)
			} else {
				hw.Annotations[constant.AttributesAnnotation] = string(a)
			}
		}
	}

	// Populate Hardware object with discovered attributes
	updateHardware(ctx, hw, attrs)
	journal.Log(ctx, "Populated hardware object with discovered attributes", "hardware", hw)

	// Create the Hardware object in the cluster
	if err := h.AutoCapabilities.Discovery.CreateHardware(ctx, hw); err != nil {
		journal.Log(ctx, "Error creating hardware object", "error", err)
		return nil, fmt.Errorf("failed to create hardware object %s/%s: %w", ns, hwName, err)
	}

	// If we created the Hardware object we use the h.AutoCapabilities.Discovery.EnrollmentEnabled field to set
	// the enrollmentEnabled field in the Hardware spec. This is the value that gets persisted in the cluster.
	// In order to allow auto enrollment to create Workflows for this Hardware, we set this field to true here.
	// This only sets the field in memory so that auto enrollment will create a Workflow.
	// This enables a one-time auto enrollment for this Hardware object.
	// If the desired behavior is to always have auto enrollment enabled for discovered Hardware,
	// then the user should edit the Hardware object after creation.
	hw.Spec.Workflows.EnrollmentEnabled = toPtr(true)

	journal.Log(ctx, "Hardware object created successfully", "hardwareName", hwName, "namespace", ns)
	return hw, nil
}

// updateHardware fills in the storage devices and network interfaces of discovered Hardware from the Agent's
// attributes. Interfaces have DHCP and no netboot, as the v1alpha1 interfaces discovery created (with only
// a MAC address) had: no address is served until one is configured.
func updateHardware(ctx context.Context, hw *v1alpha2.Hardware, attrs *data.AgentAttributes) {
	if hw == nil || attrs == nil {
		return
	}

	// Add disks if they exist in the attributes
	for _, disk := range attrs.BlockDevices {
		if disk != nil {
			if disk.SizeBytes != nil && *disk.SizeBytes > 0 {
				hw.Spec.StorageDevices = append(hw.Spec.StorageDevices, v1alpha2.StorageDevice{
					Name: fmt.Sprintf("/dev/%s", *disk.Name),
				})
			}
		}
	}

	// Add network interfaces if they exist in the attributes
	for _, iface := range attrs.NetworkInterfaces {
		if iface != nil {
			if iface.Mac != nil && *iface.Mac != "" {
				// validate MAC address format
				mac, err := net.ParseMAC(*iface.Mac)
				if err != nil {
					journal.Log(ctx, "Invalid MAC address format", "mac", *iface.Mac)
					continue
				}
				// v1alpha2 keys interfaces by 48-bit MAC address, in lower case.
				if len(mac) != 6 {
					journal.Log(ctx, "Not a 48-bit MAC address", "mac", *iface.Mac)
					continue
				}
				if hw.Spec.NetworkInterfaces == nil {
					hw.Spec.NetworkInterfaces = v1alpha2.NetworkInterfaces{}
				}
				hw.Spec.NetworkInterfaces[v1alpha2.MAC(mac.String())] = v1alpha2.NetworkInterface{
					DHCP:    &v1alpha2.DHCP{IPv4: &v1alpha2.DHCPv4{}},
					Netboot: &v1alpha2.Netboot{Disabled: toPtr(true)},
				}
			}
		}
	}
}
