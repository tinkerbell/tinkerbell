package bmc

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/tinkerbell/tinkerbell/api/internal/convert"
	"sigs.k8s.io/controller-runtime/pkg/conversion"

	bmcv2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
)

// AnnotationMachine names, as "namespace/name", the deprecated
// bmc.tinkerbell.org/v1alpha1 Machine a Job converted from v1alpha1 runs
// against. v1alpha2 Jobs carry the BMC connection or a Hardware reference
// instead, so Rufio uses this to find the BMC of such Jobs.
const AnnotationMachine = "bmc.tinkerbell.org/machine"

// ConvertTo converts the Job to the hub version, v1alpha2.
func (j *Job) ConvertTo(dstRaw conversion.Hub) error {
	src := j
	dst, ok := dstRaw.(*bmcv2.Job)
	if !ok {
		return fmt.Errorf("converting Job to the hub: got %T, want *bmc.Job", dstRaw)
	}
	dst.ObjectMeta = *src.ObjectMeta.DeepCopy()
	dst.SetGroupVersionKind(bmcv2.GroupVersion.WithKind("Job"))

	var hub convert.Stash[bmcv2.JobSpec, struct{}]
	found, err := convert.TakeStash(src, dst, convert.AnnotationV1Alpha2, &hub)
	if err != nil {
		return err
	}
	convert.DropAnnotation(dst, convert.AnnotationV1Alpha1)
	convert.DropAnnotation(dst, AnnotationMachine)

	mapped := bmcv2.JobSpec{Operations: ActionsToV1Alpha2Operations(src.Spec.Tasks)}
	dst.Spec = mapped
	if found {
		h, err := convert.HashOf(src.Spec)
		if err != nil {
			return err
		}
		if h == hub.SpecHash {
			dst.Spec = hub.Spec
		} else {
			dst.Spec.HardwareRef = hub.Spec.HardwareRef
			dst.Spec.Connection = hub.Spec.Connection
		}
	}
	if ref := src.Spec.MachineRef; ref.Name != "" && dst.Spec.HardwareRef == nil && dst.Spec.Connection == nil {
		ann := dst.GetAnnotations()
		if ann == nil {
			ann = map[string]string{}
		}
		ann[AnnotationMachine] = ref.Namespace + "/" + ref.Name
		dst.SetAnnotations(ann)
	}

	dst.Status = bmcv2.JobStatus{StartTime: src.Status.StartTime, CompletionTime: src.Status.CompletionTime}
	for _, c := range src.Status.Conditions {
		dst.Status.Conditions = append(dst.Status.Conditions, bmcv2.Condition{
			Type: bmcv2.ConditionType(c.Type), Status: bmcv2.ConditionStatus(c.Status), Message: c.Message,
		})
	}

	h, err := convert.HashOf(dst.Spec)
	if err != nil {
		return err
	}
	return convert.PutStash(dst, convert.AnnotationV1Alpha1, convert.NewStash(src.Spec, h, struct{}{}))
}

// ConvertFrom converts the hub version, v1alpha2, to this Job.
func (j *Job) ConvertFrom(srcRaw conversion.Hub) error {
	dst := j
	src, ok := srcRaw.(*bmcv2.Job)
	if !ok {
		return fmt.Errorf("converting Job from the hub: got %T, want *bmc.Job", srcRaw)
	}
	dst.ObjectMeta = *src.ObjectMeta.DeepCopy()
	dst.SetGroupVersionKind(GroupVersion.WithKind("Job"))

	var spoke convert.Stash[JobSpec, struct{}]
	found, err := convert.TakeStash(src, dst, convert.AnnotationV1Alpha1, &spoke)
	if err != nil {
		return err
	}
	convert.DropAnnotation(dst, convert.AnnotationV1Alpha2)
	convert.DropAnnotation(dst, AnnotationMachine)

	mapped := JobSpec{Tasks: OperationsToV1Alpha1Actions(src.Spec.Operations)}
	if ns, name, ok := strings.Cut(src.Annotations[AnnotationMachine], "/"); ok {
		mapped.MachineRef = MachineRef{Namespace: ns, Name: name}
	} else if src.Spec.HardwareRef != nil {
		// Closest v1alpha1 equivalent: Hardware and its Machine usually share a name, and v1alpha2
		// references are in the Job's namespace.
		mapped.MachineRef = MachineRef{Namespace: src.Namespace, Name: src.Spec.HardwareRef.Name}
	}
	dst.Spec = mapped
	if found {
		h, err := convert.HashOf(src.Spec)
		if err != nil {
			return err
		}
		if h == spoke.SpecHash {
			dst.Spec = spoke.Spec
		} else if mapped.MachineRef.Name == "" {
			dst.Spec.MachineRef = spoke.Spec.MachineRef
		}
	}

	dst.Status = JobStatus{StartTime: src.Status.StartTime, CompletionTime: src.Status.CompletionTime}
	for _, c := range src.Status.Conditions {
		dst.Status.Conditions = append(dst.Status.Conditions, JobCondition{
			Type: JobConditionType(c.Type), Status: ConditionStatus(c.Status), Message: c.Message,
		})
	}

	h, err := convert.HashOf(dst.Spec)
	if err != nil {
		return err
	}
	return convert.PutStash(dst, convert.AnnotationV1Alpha2, convert.NewStash(src.Spec, h, struct{}{}))
}

// powerActions maps v1alpha1 power actions to v1alpha2 power operations. "status" has no v1alpha2
// operation: it only read the power state, which Hardware conditions report.
var powerActions = map[PowerAction]bmcv2.PowerOperation{
	PowerOn:      bmcv2.PowerOperationOn,
	PowerHardOff: bmcv2.PowerOperationOff,
	PowerSoftOff: bmcv2.PowerOperationGracefulShutdown,
	PowerCycle:   bmcv2.PowerOperationPowerCycle,
	PowerReset:   bmcv2.PowerOperationForceRestart,
}

// bootDevices maps v1alpha1 boot devices to v1alpha2 ones. The v1alpha1 enum is open: a value that is
// not here has no v1alpha2 operation.
var bootDevices = map[BootDevice]bmcv2.BootDevice{
	PXE:         bmcv2.BootDevicePXE,
	Disk:        bmcv2.BootDeviceDisk,
	BIOS:        bmcv2.BootDeviceBIOS,
	CDROM:       bmcv2.BootDeviceCDROM,
	Safe:        bmcv2.BootDeviceSafe,
	USB:         bmcv2.BootDeviceUSB,
	USBCDROM:    bmcv2.BootDeviceUSBCDROM,
	"uefi_http": bmcv2.BootDeviceUEFIHTTP,
}

// ActionsToV1Alpha2Operations converts v1alpha1 BMC actions to v1alpha2 operations. A
// v1alpha2 operation does one thing, so an action with several fields becomes
// several operations, in the order Rufio applies them. What has no v1alpha2
// operation (a power "status", an unknown boot device) is left out.
// ActionsToV1Alpha2Operations converts v1alpha1 BMC actions to v1alpha2 operations, one action
// possibly becoming several operations (see Job.ConvertTo). An action or a part of one that has no
// v1alpha2 operation (a power "status", an unknown boot device) is left out.
func ActionsToV1Alpha2Operations(actions []Action) []bmcv2.Operation {
	var out []bmcv2.Operation
	for _, a := range actions {
		if a.PowerAction != nil {
			if p, ok := powerActions[*a.PowerAction]; ok {
				out = append(out, bmcv2.Operation{Power: convert.Ptr(p)})
			}
		}
		if o := a.OneTimeBootDeviceAction; o != nil && len(o.Devices) > 0 {
			if op, ok := bootDeviceOperation(o.Devices[0], false, o.EFIBoot); ok {
				out = append(out, op)
			}
		}
		if b := a.BootDevice; b != nil {
			if op, ok := bootDeviceOperation(b.Device, b.Persistent, b.EFIBoot); ok {
				out = append(out, op)
			}
		}
		if v := a.VirtualMediaAction; v != nil {
			vm := &bmcv2.VirtualMediaOperation{Kind: bmcv2.VirtualMediaKind(v.Kind), State: bmcv2.VirtualMediaStateEjected}
			if v.MediaURL != "" {
				vm.State, vm.URL = bmcv2.VirtualMediaStateInserted, v.MediaURL
			}
			out = append(out, bmcv2.Operation{VirtualMedia: vm})
		}
		if n := a.NetworkBootConfig; n != nil {
			out = append(out, bmcv2.Operation{NetworkBootConfig: networkBootConfigToV2(n)})
		}
		if sb := a.SecureBoot; sb != nil {
			if sb.ResetKeys != nil && sb.DatabaseResetKeys != nil {
				// One v1alpha2 operation resets keys once: all databases, or one.
				rest := *sb
				rest.DatabaseResetKeys = nil
				out = append(out, bmcv2.Operation{SecureBoot: SecureBootToV1Alpha2(&rest)})
				sb = &SecureBootAction{DatabaseResetKeys: sb.DatabaseResetKeys}
			}
			out = append(out, bmcv2.Operation{SecureBoot: SecureBootToV1Alpha2(sb)})
		}
	}
	return out
}

func bootDeviceOperation(dev BootDevice, persistent, efi bool) (bmcv2.Operation, bool) {
	name, ok := bootDevices[BootDevice(strings.ToLower(string(dev)))]
	if !ok {
		return bmcv2.Operation{}, false
	}
	op := &bmcv2.BootDeviceOperation{Name: name}
	if persistent {
		op.Override = bmcv2.BootOverridePersistent
	}
	// Rufio passed efiBoot to bmclib as it was, so false meant a legacy BIOS boot; v1alpha2 says so explicitly,
	// because an operation without a mode boots UEFI on a Job with no Hardware.
	op.Mode = bmcv2.BootDeviceModeBIOS
	if efi {
		op.Mode = bmcv2.BootDeviceModeUEFI
	}
	return bmcv2.Operation{BootDevice: op}, true
}

func networkBootConfigToV2(n *NetworkBootConfig) *bmcv2.NetworkBootConfigOperation {
	out := &bmcv2.NetworkBootConfigOperation{}
	if n.PXEBootEnabled != nil {
		out.PXE = &bmcv2.PXEBootConfig{Enabled: convert.CopyPtr(n.PXEBootEnabled)}
	}
	if n.HTTPBootEnabled != nil || n.HTTPBootURL != nil || n.HTTPBootTLSMode != nil {
		h := &bmcv2.HTTPBootConfig{Enabled: convert.CopyPtr(n.HTTPBootEnabled), URL: convert.CopyPtr(n.HTTPBootURL)}
		if n.HTTPBootTLSMode != nil {
			h.TLSMode = convert.Ptr(bmcv2.HTTPBootTLSMode(*n.HTTPBootTLSMode))
		}
		out.HTTP = h
	}
	return out
}

func networkBootConfigToV1(n *bmcv2.NetworkBootConfigOperation) *NetworkBootConfig {
	out := &NetworkBootConfig{}
	if n.PXE != nil {
		out.PXEBootEnabled = convert.CopyPtr(n.PXE.Enabled)
	}
	if h := n.HTTP; h != nil {
		out.HTTPBootEnabled, out.HTTPBootURL = convert.CopyPtr(h.Enabled), convert.CopyPtr(h.URL)
		if h.TLSMode != nil {
			out.HTTPBootTLSMode = convert.Ptr(string(*h.TLSMode))
		}
	}
	return out
}

// OperationsToV1Alpha1Actions converts v1alpha2 operations to v1alpha1 actions, one each.
func OperationsToV1Alpha1Actions(ops []bmcv2.Operation) []Action {
	var out []Action
	for _, o := range ops {
		a := Action{}
		if o.Power != nil {
			for k, v := range powerActions {
				if v == *o.Power {
					a.PowerAction = convert.Ptr(k)
				}
			}
		}
		if b := o.BootDevice; b != nil {
			cfg := &BootDeviceConfig{Persistent: b.Override == bmcv2.BootOverridePersistent, EFIBoot: b.Mode == bmcv2.BootDeviceModeUEFI}
			for k, v := range bootDevices {
				if v == b.Name {
					cfg.Device = k
				}
			}
			a.BootDevice = cfg
		}
		if v := o.VirtualMedia; v != nil {
			a.VirtualMediaAction = &VirtualMediaAction{Kind: VirtualMediaKind(v.Kind)}
			if v.State == bmcv2.VirtualMediaStateInserted {
				a.VirtualMediaAction.MediaURL = v.URL
			}
		}
		if n := o.NetworkBootConfig; n != nil {
			a.NetworkBootConfig = networkBootConfigToV1(n)
		}
		if sb := o.SecureBoot; sb != nil {
			a.SecureBoot = secureBootToV1Alpha1(sb)
		}
		if !reflect.DeepEqual(a, Action{}) {
			out = append(out, a)
		}
	}
	return out
}

// SecureBootToV1Alpha2 converts a v1alpha1 Secure Boot action to v1alpha2. It is the one operation of
// the Job or Task that holds the action.
func SecureBootToV1Alpha2(in *SecureBootAction) *bmcv2.SecureBootOperation {
	out := &bmcv2.SecureBootOperation{Enabled: convert.CopyPtr(in.Enable)}
	if in.AllowCustomKeys != nil {
		out.Policy = bmcv2.SecureBootPolicyStandard
		if *in.AllowCustomKeys {
			out.Policy = bmcv2.SecureBootPolicyCustom
		}
	}
	// v1alpha1's resetKeys resets every database, the platform key included, and its databaseResetKeys
	// one database: v1alpha2's resetKeys without and with a database.
	if r := in.ResetKeys; r != nil {
		out.ResetKeys = &bmcv2.SecureBootResetKeys{ResetType: r.ResetType}
	}
	if d := in.DatabaseResetKeys; d != nil {
		out.ResetKeys = &bmcv2.SecureBootResetKeys{Database: d.Database, ResetType: d.ResetType}
	}
	if c := in.CertificateImport; c != nil {
		out.CertificateImport = &bmcv2.SecureBootCertificateImport{
			Database:                   c.Database,
			CertificatePEMConfigMapRef: bmcv2.ConfigMapKeyReference{Name: c.CertificatePEMConfigMapRef.Name, Key: c.CertificatePEMConfigMapRef.Key},
		}
	}
	return out
}

// secureBootToV1Alpha1 converts a v1alpha2 Secure Boot operation to v1alpha1.
func secureBootToV1Alpha1(in *bmcv2.SecureBootOperation) *SecureBootAction {
	out := &SecureBootAction{Enable: convert.CopyPtr(in.Enabled)}
	switch in.Policy {
	case bmcv2.SecureBootPolicyCustom:
		out.AllowCustomKeys = convert.Ptr(true)
	case bmcv2.SecureBootPolicyStandard:
		out.AllowCustomKeys = convert.Ptr(false)
	}
	if r := in.ResetKeys; r != nil {
		if r.Database == "" {
			out.ResetKeys = &SecureBootResetKeysAction{ResetType: r.ResetType}
		} else {
			out.DatabaseResetKeys = &SecureBootDatabaseResetKeysAction{Database: r.Database, ResetType: r.ResetType}
		}
	}
	if c := in.CertificateImport; c != nil {
		out.CertificateImport = &SecureBootCertificateImportAction{
			Database:                   c.Database,
			CertificatePEMConfigMapRef: ConfigMapKeyReference{Name: c.CertificatePEMConfigMapRef.Name, Key: c.CertificatePEMConfigMapRef.Key},
		}
	}
	return out
}
