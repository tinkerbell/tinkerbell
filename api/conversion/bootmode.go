package conversion

import (
	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	bmcv2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
)

// HardwareBootDeviceMode returns the boot device mode a BMC operation boots hw with: BIOS when its
// firmware is BIOS (see HardwareFirmwareMode), UEFI otherwise, and for no Hardware.
func HardwareBootDeviceMode(hw *v1alpha2.Hardware) bmcv2.BootDeviceMode {
	if hw != nil && v1alpha1.HardwareFirmwareMode(hw) == v1alpha2.FirmwareInterfaceBIOS {
		return bmcv2.BootDeviceModeBIOS
	}
	return bmcv2.BootDeviceModeUEFI
}

// WithBootDeviceMode returns copies of ops whose boot device operations that set no mode have mode.
// It returns nil for no operations.
func WithBootDeviceMode(ops []bmcv2.Operation, mode bmcv2.BootDeviceMode) []bmcv2.Operation {
	if len(ops) == 0 {
		return nil
	}
	out := make([]bmcv2.Operation, len(ops))
	for i := range ops {
		out[i] = *ops[i].DeepCopy()
		if bd := out[i].BootDevice; bd != nil && bd.Mode == "" {
			bd.Mode = mode
		}
	}
	return out
}
