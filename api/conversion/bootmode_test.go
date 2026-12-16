package conversion

import (
	"testing"

	bmcv1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	bmcv2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
)

// Before v1alpha2 operations, Rufio passed a v1alpha1 boot device's efiBoot to bmclib as it was: false set a
// legacy BIOS boot, whatever Hardware the Job was for. The converted operation names the mode, so that a BIOS
// boot does not become UEFI, which an operation without a mode means for a Job with no Hardware.
func TestBootDeviceModeFollowsEFIBoot(t *testing.T) {
	tests := map[string]struct {
		action bmcv1.Action
		want   bmcv2.BootDeviceMode
	}{
		"bootDevice, efiBoot true": {
			action: bmcv1.Action{BootDevice: &bmcv1.BootDeviceConfig{Device: bmcv1.PXE, EFIBoot: true}},
			want:   bmcv2.BootDeviceModeUEFI,
		},
		"bootDevice, efiBoot false": {
			action: bmcv1.Action{BootDevice: &bmcv1.BootDeviceConfig{Device: bmcv1.PXE}},
			want:   bmcv2.BootDeviceModeBIOS,
		},
		"oneTimeBootDeviceAction, efiBoot false": {
			action: bmcv1.Action{OneTimeBootDeviceAction: &bmcv1.OneTimeBootDeviceAction{Devices: []bmcv1.BootDevice{bmcv1.PXE}}},
			want:   bmcv2.BootDeviceModeBIOS,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ops := bmcv1.ActionsToV1Alpha2Operations([]bmcv1.Action{tt.action})
			if len(ops) != 1 || ops[0].BootDevice == nil {
				t.Fatalf("operations = %+v, want one boot device operation", ops)
			}
			if got := ops[0].BootDevice.Mode; got != tt.want {
				t.Errorf("mode = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestHardwareBootDeviceMode(t *testing.T) {
	bios := &v1alpha2.Hardware{Spec: v1alpha2.HardwareSpec{Platform: &v1alpha2.Platform{Firmware: v1alpha2.FirmwareInterfaceBIOS}}}
	uefi := &v1alpha2.Hardware{Spec: v1alpha2.HardwareSpec{Platform: &v1alpha2.Platform{Firmware: v1alpha2.FirmwareInterfaceUEFI}}}
	for name, tt := range map[string]struct {
		hw   *v1alpha2.Hardware
		want bmcv2.BootDeviceMode
	}{
		"nil Hardware": {nil, bmcv2.BootDeviceModeUEFI},
		"no platform":  {&v1alpha2.Hardware{}, bmcv2.BootDeviceModeUEFI},
		"UEFI":         {uefi, bmcv2.BootDeviceModeUEFI},
		"BIOS":         {bios, bmcv2.BootDeviceModeBIOS},
	} {
		t.Run(name, func(t *testing.T) {
			if got := HardwareBootDeviceMode(tt.hw); got != tt.want {
				t.Errorf("mode = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestWithBootDeviceMode(t *testing.T) {
	if got := WithBootDeviceMode(nil, bmcv2.BootDeviceModeBIOS); got != nil {
		t.Errorf("no operations = %v, want nil", got)
	}
	ops := []bmcv2.Operation{
		{BootDevice: &bmcv2.BootDeviceOperation{Name: bmcv2.BootDevicePXE}},
		{BootDevice: &bmcv2.BootDeviceOperation{Name: bmcv2.BootDeviceCDROM, Mode: bmcv2.BootDeviceModeUEFI}},
	}
	got := WithBootDeviceMode(ops, bmcv2.BootDeviceModeBIOS)
	if got[0].BootDevice.Mode != bmcv2.BootDeviceModeBIOS || got[1].BootDevice.Mode != bmcv2.BootDeviceModeUEFI {
		t.Errorf("modes = %q, %q; want BIOS filled in, UEFI kept", got[0].BootDevice.Mode, got[1].BootDevice.Mode)
	}
	if ops[0].BootDevice.Mode != "" {
		t.Error("the input operations were changed")
	}
}
