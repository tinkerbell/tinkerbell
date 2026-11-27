package bmc

import (
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestString(t *testing.T) {
	tests := map[string]struct {
		value    string
		expected string
	}{
		"PowerOn":         {PowerActionOn.String(), "On"},
		"PowerHardOff":    {PowerActionHardOff.String(), "HardOff"},
		"PowerSoftOff":    {PowerActionSoftOff.String(), "SoftOff"},
		"PowerCycle":      {PowerActionCycle.String(), "Cycle"},
		"PowerReset":      {PowerActionReset.String(), "Reset"},
		"PowerStatus":     {PowerActionStatus.String(), "Status"},
		"BootDevicePXE":   {BootDevicePXE.String(), "PXE"},
		"BootDeviceDisk":  {BootDeviceDisk.String(), "Disk"},
		"BootDeviceBIOS":  {BootDeviceBIOS.String(), "BIOS"},
		"BootDeviceCDROM": {BootDeviceCDROM.String(), "CDROM"},
		"BootDeviceSafe":  {BootDeviceSafe.String(), "Safe"},
		"VirtualMediaCD":  {VirtualMediaCD.String(), "CD"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			if diff := cmp.Diff(test.expected, test.value); diff != "" {
				t.Errorf("String() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
