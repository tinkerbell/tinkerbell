package kube

import (
	"slices"
	"strings"

	"github.com/tinkerbell/tinkerbell/api/conversion"
	"github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	"github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type IndexType string

const (
	IndexTypeMACAddr         IndexType = MACAddrIndex
	IndexTypeIPAddr          IndexType = IPAddrIndex
	IndexTypeHardwareName    IndexType = "hardware.metadata.name"
	IndexTypeMachineName     IndexType = "machine.metadata.name"
	IndexTypeWorkflowAgentID IndexType = WorkflowAgentIDIndex
	IndexTypeHardwareAgentID IndexType = HardwareAgentIDIndex
	IndexTypeInstanceID      IndexType = InstanceIDIndex

	// MACAddrIndex is an index used with a controller-runtime client to lookup hardware by MAC.
	MACAddrIndex = ".Spec.Interfaces.MAC"

	// IPAddrIndex is an index used with a controller-runtime client to lookup hardware by IP.
	IPAddrIndex = ".Spec.Interfaces.DHCP.IP"

	// NameIndex is an index used with a controller-runtime client to lookup objects by name.
	NameIndex = ".metadata.name"

	// WorkflowAgentIDIndex is an index used with a controller-runtime client to lookup workflows by their status agent id.
	WorkflowAgentIDIndex = ".status.agentID"

	// HardwareAgentIDIndex is an index used with a controller-runtime client to lookup hardware by their spec agent id.
	HardwareAgentIDIndex = ".spec.agentID"

	// InstanceIDIndex is an index used with a controller-runtime client to lookup hardware by its metadata instance id.
	InstanceIDIndex = ".Spec.Metadata.Instance.ID" // #nosec G101 - This is a field path, not a credential

)

// Indexes that are currently known.
var Indexes = map[IndexType]Index{
	IndexTypeMACAddr: {
		Obj:          &tinkerbell.Hardware{},
		Field:        MACAddrIndex,
		ExtractValue: MACAddrs,
	},
	IndexTypeIPAddr: {
		Obj:          &tinkerbell.Hardware{},
		Field:        IPAddrIndex,
		ExtractValue: IPAddrs,
	},
	IndexTypeHardwareName: {
		Obj:          &tinkerbell.Hardware{},
		Field:        NameIndex,
		ExtractValue: HardwareName,
	},
	IndexTypeMachineName: {
		Obj:          &bmc.Machine{},
		Field:        NameIndex,
		ExtractValue: MachineName,
	},
	IndexTypeWorkflowAgentID: {
		Obj:          &tinkerbell.Workflow{},
		Field:        WorkflowAgentIDIndex,
		ExtractValue: WorkflowAgentID,
	},
	IndexTypeHardwareAgentID: {
		Obj:          &tinkerbell.Hardware{},
		Field:        HardwareAgentIDIndex,
		ExtractValue: HardwareAgentID,
	},
	IndexTypeInstanceID: {
		Obj:          &tinkerbell.Hardware{},
		Field:        InstanceIDIndex,
		ExtractValue: InstanceID,
	},
}

// MACAddrs returns a list of MAC addresses for a Hardware object.
func MACAddrs(obj client.Object) []string {
	hw, ok := obj.(*tinkerbell.Hardware)
	if !ok {
		return nil
	}
	return GetMACs(hw)
}

// GetMACs retrieves all MACs associated with h, in lower case.
func GetMACs(h *tinkerbell.Hardware) []string {
	macs := []string{}
	for mac := range h.Spec.NetworkInterfaces {
		if mac != "" {
			macs = append(macs, normalizeMAC(string(mac)))
		}
	}

	return sortedUnique(macs)
}

// IPAddrs returns a list of IP addresses for a Hardware object.
func IPAddrs(obj client.Object) []string {
	hw, ok := obj.(*tinkerbell.Hardware)
	if !ok {
		return nil
	}
	return GetIPs(hw)
}

// GetIPs retrieves all IPv4 and IPv6 addresses.
func GetIPs(h *tinkerbell.Hardware) []string {
	ips := []string{}
	for _, ni := range h.Spec.NetworkInterfaces {
		for _, ip := range conversion.IPConfigs(ni.IPAM) {
			if ip.Address != "" {
				ips = append(ips, conversion.NormalizeIP(ip.Address))
			}
		}
	}
	return sortedUnique(ips)
}

// HardwareName extracts the name of a Hardware object for field indexing.
func HardwareName(obj client.Object) []string {
	hw, ok := obj.(*tinkerbell.Hardware)
	if !ok {
		return nil
	}
	return []string{hw.Name}
}

// MachineName extracts the name of a BMC Machine object for field indexing.
func MachineName(obj client.Object) []string {
	m, ok := obj.(*bmc.Machine)
	if !ok {
		return nil
	}
	return []string{m.Name}
}

// WorkflowAgentID extracts, for field indexing, the Agent running a Workflow's current Task: the
// agentID of the first Task in status.tasks that has not finished. The IDs of the Agents the
// Workflow declares in spec.agents follow, so that a Workflow-scoped Agent that has no Hardware
// finds its Workflows.
func WorkflowAgentID(obj client.Object) []string {
	wf, ok := obj.(*tinkerbell.Workflow)
	if !ok {
		return nil
	}
	agents := []string{}
	for _, task := range wf.Status.Tasks {
		if task.State == tinkerbell.WorkflowTaskStateSucceeded || task.State == tinkerbell.WorkflowTaskStateFailed {
			continue
		}
		// Tasks run in order, so the first one that has not finished is the
		// current one, whether or not it has an Agent yet.
		if task.AgentID != "" {
			agents = append(agents, task.AgentID)
		}
		break
	}
	for _, agent := range wf.Spec.Agents {
		if agent.ID != "" {
			agents = append(agents, agent.ID)
		}
	}
	return sortedUnique(agents)
}

// HardwareAgentID extracts the agent ID from a Hardware's spec for field indexing.
func HardwareAgentID(obj client.Object) []string {
	hw, ok := obj.(*tinkerbell.Hardware)
	if !ok {
		return nil
	}
	if hw.Spec.Agent == nil || hw.Spec.Agent.ID == "" {
		return []string{}
	}
	return []string{hw.Spec.Agent.ID}
}

// InstanceID extracts, for field indexing, a Hardware's spec.instance.lookupID: the v1alpha2 form
// of the v1alpha1 metadata instance ID.
func InstanceID(obj client.Object) []string {
	hw, ok := obj.(*tinkerbell.Hardware)
	if !ok {
		return nil
	}
	if hw.Spec.Instance == nil || hw.Spec.Instance.LookupID == "" {
		return []string{}
	}
	return []string{hw.Spec.Instance.LookupID}
}

// normalizeMAC returns mac the way v1alpha2 keys network interfaces: in lower case.
func normalizeMAC(mac string) string { return strings.ToLower(mac) }

// sortedUnique sorts values and drops duplicates, so that index values do not
// depend on map iteration order.
func sortedUnique(values []string) []string {
	slices.Sort(values)
	return slices.Compact(values)
}
