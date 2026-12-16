package webhttp

import (
	"strings"

	bmcv1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"github.com/tinkerbell/tinkerbell/ui/templates"
)

// jobTarget returns what a Job runs against: the Hardware whose BMC it uses,
// as "namespace/name" with the UI path of the Hardware, or the host of the BMC
// connection the Job carries, with no path.
func jobTarget(job *bmcv1alpha2.Job) (target, path string) {
	if ref := job.Spec.HardwareRef; ref != nil && ref.Name != "" {
		target = job.Namespace + "/" + ref.Name
		return target, "/hardware/" + target
	}
	if c := job.Spec.Connection; c != nil {
		return c.Host, ""
	}
	return "", ""
}

// describeOperation returns the kind of a Job operation and what it does.
func describeOperation(op bmcv1alpha2.Operation) (kind, details string) {
	switch {
	case op.Power != nil:
		return "Power", string(*op.Power)
	case op.BootDevice != nil:
		b := op.BootDevice
		override := b.Override
		if override == "" {
			override = bmcv1alpha2.BootOverrideOnce
		}
		flags := []string{string(override)}
		if b.Mode != "" {
			flags = append(flags, string(b.Mode))
		}
		return "Boot Device", string(b.Name) + " (" + strings.Join(flags, ", ") + ")"
	case op.VirtualMedia != nil:
		v := op.VirtualMedia
		details = string(v.Kind) + " " + string(v.State)
		if v.URL != "" {
			details += ": " + v.URL
		}
		return "Virtual Media", details
	case op.NetworkBootConfig != nil:
		return "Network Boot", describeNetworkBoot(op.NetworkBootConfig)
	case op.SecureBoot != nil:
		return "Secure Boot", describeSecureBoot(op.SecureBoot)
	}
	return "Unknown", ""
}

// describeNetworkBoot names what a NetworkBootConfig operation changes.
func describeNetworkBoot(n *bmcv1alpha2.NetworkBootConfigOperation) string {
	var parts []string
	if n.PXE != nil && n.PXE.Enabled != nil {
		parts = append(parts, "PXE boot "+onOff(*n.PXE.Enabled))
	}
	if h := n.HTTP; h != nil {
		if h.Enabled != nil {
			parts = append(parts, "HTTP boot "+onOff(*h.Enabled))
		}
		if h.URL != nil {
			parts = append(parts, "HTTP boot URL "+*h.URL)
		}
		if h.TLSMode != nil {
			parts = append(parts, "HTTP boot TLS "+string(*h.TLSMode))
		}
	}
	return strings.Join(parts, ", ")
}

// describeSecureBoot names what a SecureBoot operation changes.
func describeSecureBoot(s *bmcv1alpha2.SecureBootOperation) string {
	var parts []string
	if s.Enabled != nil {
		parts = append(parts, onOff(*s.Enabled))
	}
	if s.Policy != "" {
		parts = append(parts, "policy "+string(s.Policy))
	}
	if r := s.ResetKeys; r != nil {
		if r.Database == "" {
			parts = append(parts, "reset keys "+r.ResetType)
		} else {
			parts = append(parts, "reset "+r.Database+" keys "+r.ResetType)
		}
	}
	if s.CertificateImport != nil {
		parts = append(parts, "import certificate into "+s.CertificateImport.Database)
	}
	return strings.Join(parts, ", ")
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// operationsSummary summarizes a Job's operations, e.g. "power off, boot device pxe".
func operationsSummary(ops []bmcv1alpha2.Operation) string {
	parts := make([]string, 0, len(ops))
	for _, op := range ops {
		kind, details := describeOperation(op)
		parts = append(parts, strings.TrimSpace(strings.ToLower(kind)+" "+details))
	}
	return strings.Join(parts, ", ")
}

// toBMCJobRow converts a Job into its list-view representation.
func toBMCJobRow(job *bmcv1alpha2.Job) templates.BMCJob {
	completedAt := ""
	if job.Status.CompletionTime != nil {
		completedAt = job.Status.CompletionTime.Format("2006-01-02 15:04:05")
	}
	target, targetPath := jobTarget(job)
	return templates.BMCJob{
		Name:        job.Name,
		Namespace:   job.Namespace,
		Target:      target,
		TargetPath:  targetPath,
		Operations:  operationsSummary(job.Spec.Operations),
		Status:      GetBMCJobStatus(job.Status.Conditions),
		CompletedAt: completedAt,
		CreatedAt:   job.GetCreationTimestamp().Format("2006-01-02 15:04:05"),
	}
}
