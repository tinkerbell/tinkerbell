package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	bmclib "github.com/bmc-toolbox/bmclib/v2"
	bmclibbmc "github.com/bmc-toolbox/bmclib/v2/bmc"
	"github.com/go-logr/logr"
	"github.com/tinkerbell/tinkerbell/api/conversion"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// powerActionRequeueAfter is how long to wait before checking again whether a
	// power action reached the power state it asked for.
	powerActionRequeueAfter = 3 * time.Second

	// defaultOperationTimeout bounds how long a started operation may keep being
	// checked (status checks, transient BMC connection errors) before it is failed,
	// when it does not set its own timeout. It is the timeout bmc Tasks always had.
	defaultOperationTimeout = 10 * time.Minute
)

// operationTimeout returns how long op may run.
func operationTimeout(op bmc.Operation) time.Duration {
	if op.TimeoutSeconds != nil && *op.TimeoutSeconds > 0 {
		return time.Duration(*op.TimeoutSeconds) * time.Second
	}
	return defaultOperationTimeout
}

// describeOperation names op for conditions and logs.
func describeOperation(op bmc.Operation) string {
	switch {
	case op.Power != nil:
		return "power " + op.Power.String()
	case op.BootDevice != nil:
		return "bootDevice " + op.BootDevice.Name.String()
	case op.VirtualMedia != nil:
		return "virtualMedia " + op.VirtualMedia.Kind.String() + " " + string(op.VirtualMedia.State)
	case op.NetworkBootConfig != nil:
		return "networkBootConfig"
	case op.SecureBoot != nil:
		return "secureBoot " + secureBootOperation(op.SecureBoot)
	default:
		return "no operation"
	}
}

// bmclibPower is what bmclib calls the power operations.
var bmclibPower = map[bmc.PowerOperation]string{
	bmc.PowerOperationOn:               "on",
	bmc.PowerOperationOff:              "off",
	bmc.PowerOperationGracefulShutdown: "soft",
	bmc.PowerOperationPowerCycle:       "cycle",
	bmc.PowerOperationForceRestart:     "reset",
}

// bmclibBootDevices is what bmclib calls the boot devices.
var bmclibBootDevices = map[bmc.BootDevice]string{
	bmc.BootDevicePXE:      "pxe",
	bmc.BootDeviceDisk:     "disk",
	bmc.BootDeviceBIOS:     "bios",
	bmc.BootDeviceCDROM:    "cdrom",
	bmc.BootDeviceSafe:     "safe",
	bmc.BootDeviceUSB:      "usb",
	bmc.BootDeviceUSBCDROM: "usb_cdrom",
	bmc.BootDeviceUEFIHTTP: "uefi_http",
}

// certificateImport returns the Secure Boot certificate import in op, or nil if it has none.
func certificateImport(op bmc.Operation) *bmc.SecureBootCertificateImport {
	if op.SecureBoot == nil {
		return nil
	}

	return op.SecureBoot.CertificateImport
}

// resolveCertificates returns the certificate each Secure Boot certificateImport operation among
// ops[from:] imports, read from its ConfigMap in namespace, by the index of the operation in ops. It
// fails before anything is sent to a BMC if a certificate cannot be read, so that a bad reference
// is retried instead of failing a Job after earlier operations already changed the machine.
func resolveCertificates(ctx context.Context, c client.Client, namespace string, ops []bmc.Operation, from int) (map[int]string, error) {
	var certs map[int]string
	for i := from; i < len(ops); i++ {
		ci := certificateImport(ops[i])
		if ci == nil {
			continue
		}
		pem, err := resolveCertificatePEM(ctx, c, namespace, ci.CertificatePEMConfigMapRef)
		if err != nil {
			return nil, fmt.Errorf("operation %d: resolving certificatePEMConfigMapRef: %w", i+1, err)
		}
		if certs == nil {
			certs = map[int]string{}
		}
		certs[i] = pem
	}

	return certs, nil
}

// bootTarget is what an operation that leaves a choice open is run with: the Hardware it is for,
// or nothing when there is none.
type bootTarget struct {
	// hardware is the Hardware the operations are for, or nil.
	hardware *v1alpha2.Hardware
}

// resolveOperations returns ops with what they leave to the Hardware filled in, so that the
// operation at an index is the same before and after, and a Job can resume at completedOperations.
//   - A boot device with no mode gets the Hardware's firmware (UEFI without a Hardware).
//   - A boot device CDROM that follows virtual media that was inserted, in a Job for a Hardware that says
//     what its BMC presents virtual media as (spec.bmc.virtualMediaDevice), boots that device: it is
//     the same virtual CD, as the BMC presents it.
func resolveOperations(ops []bmc.Operation, t bootTarget) []bmc.Operation {
	out := conversion.WithBootDeviceMode(ops, conversion.HardwareBootDeviceMode(t.hardware))
	if out == nil {
		out = []bmc.Operation{}
	}

	inserted := false
	for i := range out {
		if vm := out[i].VirtualMedia; vm != nil {
			inserted = vm.State == bmc.VirtualMediaStateInserted
		}
		if bd := out[i].BootDevice; bd != nil && inserted && bd.Name == bmc.BootDeviceCDROM && t.hardware != nil && t.hardware.Spec.BMC != nil && t.hardware.Spec.BMC.VirtualMediaDevice != "" {
			bd.Name = bmc.BootDevice(t.hardware.Spec.BMC.VirtualMediaDevice)
		}
	}

	return out
}

// runOperation performs op on the BMC. These are the bmclib calls bmc Tasks have
// always made for the equivalent v1alpha1 action. certificatePEM is the certificate a
// Secure Boot certificateImport operation imports, already resolved by the caller.
func runOperation(ctx context.Context, logger logr.Logger, op bmc.Operation, bmcClient *bmclib.Client, certificatePEM string) error {
	if op.Power != nil {
		state, ok := bmclibPower[*op.Power]
		if !ok {
			return fmt.Errorf("unknown power operation %q", *op.Power)
		}
		ok, err := bmcClient.SetPowerState(ctx, state)
		if err != nil {
			return fmt.Errorf("failed to perform power operation: %w", err)
		}
		md := bmcClient.GetMetadata()
		logger.Info("power state set successfully", "providersAttempted", md.ProvidersAttempted, "successfulProvider", md.SuccessfulProvider, "ok", ok)

		return nil
	}

	if op.BootDevice != nil {
		device, ok := bmclibBootDevices[op.BootDevice.Name]
		if !ok {
			return fmt.Errorf("unknown boot device %q", op.BootDevice.Name)
		}
		persistent := op.BootDevice.Override == bmc.BootOverridePersistent
		efi := op.BootDevice.Mode != bmc.BootDeviceModeBIOS
		ok, err := bmcClient.SetBootDevice(ctx, device, persistent, efi)
		if err != nil || !ok {
			return fmt.Errorf("failed to set BootDevice, ok: %v, err: %w", ok, err)
		}
		md := bmcClient.GetMetadata()
		logger.Info("boot device set successfully", "providersAttempted", md.ProvidersAttempted, "successfulProvider", md.SuccessfulProvider, "ok", ok)

		return nil
	}

	if op.VirtualMedia != nil {
		url := ""
		if op.VirtualMedia.State == bmc.VirtualMediaStateInserted {
			url = op.VirtualMedia.URL
		}
		ok, err := bmcClient.SetVirtualMedia(ctx, op.VirtualMedia.Kind.String(), url)
		if err != nil {
			return fmt.Errorf("failed to perform SetVirtualMedia: %w", err)
		}
		md := bmcClient.GetMetadata()
		logger.Info("virtual media set successfully", "providersAttempted", md.ProvidersAttempted, "successfulProvider", md.SuccessfulProvider, "ok", ok)

		return nil
	}

	if op.NetworkBootConfig != nil {
		return runNetworkBootConfig(ctx, logger, op.NetworkBootConfig, bmcClient)
	}

	if op.SecureBoot != nil {
		return runSecureBoot(ctx, logger, op.SecureBoot, bmcClient, certificatePEM)
	}

	logger.Info("no action specified, nothing to do", "operation", op)

	return errors.New("no action specified, nothing to do")
}

// runNetworkBootConfig applies the independent, individually-optional fields of a
// NetworkBootConfig operation: any combination of http.enabled, pxe.enabled, http.url, and
// http.tlsMode may be set at once. http.tlsMode is applied before http.url so that
// relaxing TLS (e.g. Dell's default "OneWay" mode) takes effect before a plain-HTTP URL is set -
// setting the URL first would have the BMC reject it under the still-active stricter mode.
func runNetworkBootConfig(ctx context.Context, logger logr.Logger, cfg *bmc.NetworkBootConfigOperation, bmcClient *bmclib.Client) error {
	var httpEnabled, pxeEnabled *bool
	var httpURL *string
	var tlsMode *bmc.HTTPBootTLSMode
	if cfg.HTTP != nil {
		httpEnabled, httpURL, tlsMode = cfg.HTTP.Enabled, cfg.HTTP.URL, cfg.HTTP.TLSMode
	}
	if cfg.PXE != nil {
		pxeEnabled = cfg.PXE.Enabled
	}

	if httpEnabled != nil || pxeEnabled != nil {
		ok, err := bmcClient.SetNetworkBootEnabled(ctx, httpEnabled, pxeEnabled)
		if err != nil || !ok {
			return fmt.Errorf("failed to set network boot enabled state, ok: %v, err: %w", ok, err)
		}
		md := bmcClient.GetMetadata()
		logger.Info("network boot enabled state set successfully",
			"httpBootEnabled", boolPtrValue(httpEnabled),
			"pxeBootEnabled", boolPtrValue(pxeEnabled),
			"providersAttempted", md.ProvidersAttempted, "successfulProvider", md.SuccessfulProvider)
	}

	if tlsMode != nil {
		ok, err := bmcClient.SetHTTPBootTLSMode(ctx, bmclibbmc.HTTPBootTLSMode(*tlsMode))
		if err != nil || !ok {
			return fmt.Errorf("failed to set HTTP boot TLS mode, ok: %v, err: %w", ok, err)
		}
		md := bmcClient.GetMetadata()
		logger.Info("http boot tls mode set successfully", "httpBootTLSMode", *tlsMode, "providersAttempted", md.ProvidersAttempted, "successfulProvider", md.SuccessfulProvider)
	}

	if httpURL != nil {
		ok, err := bmcClient.SetHTTPBootURI(ctx, *httpURL)
		if err != nil || !ok {
			return fmt.Errorf("failed to set HTTP boot URL, ok: %v, err: %w", ok, err)
		}
		md := bmcClient.GetMetadata()
		logger.Info("http boot url set successfully", "providersAttempted", md.ProvidersAttempted, "successfulProvider", md.SuccessfulProvider, "ok", ok)
	}

	return nil
}

// secureBootOperation names the one change a SecureBootOperation makes.
func secureBootOperation(sb *bmc.SecureBootOperation) string {
	switch {
	case sb.Enabled != nil:
		return "enabled"
	case sb.Policy != "":
		return "policy"
	case sb.ResetKeys != nil && sb.ResetKeys.Database != "":
		return "resetKeys " + sb.ResetKeys.Database
	case sb.ResetKeys != nil:
		return "resetKeys"
	case sb.CertificateImport != nil:
		return "certificateImport"
	default:
		return "no operation"
	}
}

// runSecureBoot performs the single UEFI Secure Boot change set in a SecureBootOperation.
func runSecureBoot(ctx context.Context, logger logr.Logger, sb *bmc.SecureBootOperation, bmcClient *bmclib.Client, certificatePEM string) error {
	switch {
	case sb.Enabled != nil:
		if err := bmcClient.SetSecureBoot(ctx, *sb.Enabled); err != nil {
			return fmt.Errorf("failed to perform SetSecureBoot: %w", err)
		}
		md := bmcClient.GetMetadata()
		logger.Info("secure boot state set successfully", "providersAttempted", md.ProvidersAttempted, "successfulProvider", md.SuccessfulProvider, "enable", *sb.Enabled)
	case sb.Policy != "":
		custom := sb.Policy == bmc.SecureBootPolicyCustom
		rebootRequired, err := bmcClient.AllowCustomSecureBootKeys(ctx, custom)
		if err != nil {
			return fmt.Errorf("failed to perform AllowCustomSecureBootKeys: %w", err)
		}
		md := bmcClient.GetMetadata()
		logger.Info("custom secure boot keys acceptance set successfully", "providersAttempted", md.ProvidersAttempted, "successfulProvider", md.SuccessfulProvider, "allowCustomKeys", custom, "rebootRequired", rebootRequired)
	case sb.ResetKeys != nil && sb.ResetKeys.Database == "":
		if err := bmcClient.ResetSecureBootKeys(ctx, bmclibbmc.ResetSecureBootKeysType(sb.ResetKeys.ResetType)); err != nil {
			return fmt.Errorf("failed to perform ResetSecureBootKeys: %w", err)
		}
		md := bmcClient.GetMetadata()
		logger.Info("secure boot keys reset successfully", "providersAttempted", md.ProvidersAttempted, "successfulProvider", md.SuccessfulProvider, "resetType", sb.ResetKeys.ResetType)
	case sb.ResetKeys != nil:
		if err := bmcClient.ResetSecureBootDatabaseKeys(ctx, bmclibbmc.SecureBootDatabase(sb.ResetKeys.Database), bmclibbmc.ResetSecureBootDatabaseKeysType(sb.ResetKeys.ResetType)); err != nil {
			return fmt.Errorf("failed to perform ResetSecureBootDatabaseKeys: %w", err)
		}
		md := bmcClient.GetMetadata()
		logger.Info("secure boot database keys reset successfully", "providersAttempted", md.ProvidersAttempted, "successfulProvider", md.SuccessfulProvider, "database", sb.ResetKeys.Database, "resetType", sb.ResetKeys.ResetType)
	case sb.CertificateImport != nil:
		if err := bmcClient.ImportSecureBootCertificate(ctx, bmclibbmc.SecureBootDatabase(sb.CertificateImport.Database), certificatePEM); err != nil {
			return fmt.Errorf("failed to perform ImportSecureBootCertificate: %w", err)
		}
		md := bmcClient.GetMetadata()
		logger.Info("secure boot certificate imported successfully", "providersAttempted", md.ProvidersAttempted, "successfulProvider", md.SuccessfulProvider, "database", sb.CertificateImport.Database)
	default:
		return errors.New("no secure boot operation specified, nothing to do")
	}

	return nil
}

// boolPtrValue returns the pointed-to value for logging, or nil if b is nil, so log lines show
// "true"/"false"/"<nil>" instead of a pointer address.
func boolPtrValue(b *bool) any {
	if b == nil {
		return nil
	}
	return *b
}

// operationDone reports whether op, already performed, has taken effect. Only
// powering on and off can be checked: they are done once the BMC reports the
// power state they asked for. Every other operation is done once performed.
func operationDone(ctx context.Context, logger logr.Logger, op bmc.Operation, bmcClient *bmclib.Client) (bool, error) {
	if op.Power == nil {
		return true, nil
	}
	var want powerState
	switch *op.Power {
	case bmc.PowerOperationOn:
		want = powerOn
	case bmc.PowerOperationOff, bmc.PowerOperationGracefulShutdown:
		want = powerOff
	default:
		return true, nil
	}

	state, rawState, err := readPowerState(ctx, bmcClient)
	if err != nil {
		return false, fmt.Errorf("failed to %w", err)
	}
	logger.Info("power state check", "currentPowerState", rawState)

	return state == want, nil
}
