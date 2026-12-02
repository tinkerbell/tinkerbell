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
		"PowerOn":               {PowerOperationOn.String(), "On"},
		"PowerOff":              {PowerOperationOff.String(), "Off"},
		"PowerGracefulShutdown": {PowerOperationGracefulShutdown.String(), "GracefulShutdown"},
		"PowerForceRestart":     {PowerOperationForceRestart.String(), "ForceRestart"},
		"PowerPowerCycle":       {PowerOperationPowerCycle.String(), "PowerCycle"},
		"BootDevicePXE":         {BootDevicePXE.String(), "PXE"},
		"BootDeviceDisk":        {BootDeviceDisk.String(), "Disk"},
		"BootDeviceBIOS":        {BootDeviceBIOS.String(), "BIOS"},
		"BootDeviceCDROM":       {BootDeviceCDROM.String(), "CDROM"},
		"BootDeviceSafe":        {BootDeviceSafe.String(), "Safe"},
		"VirtualMediaCD":        {VirtualMediaCD.String(), "CD"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			if diff := cmp.Diff(test.expected, test.value); diff != "" {
				t.Errorf("String() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
