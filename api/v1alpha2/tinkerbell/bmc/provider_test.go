package bmc

import (
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestProviderString(t *testing.T) {
	tests := map[string]struct {
		provider ProviderName
		expected string
	}{
		"IPMITool":   {ProviderNameIPMITool, "IPMITool"},
		"ASRockRack": {ProviderNameASRockRack, "ASRockRack"},
		"Redfish":    {ProviderNameRedfish, "Redfish"},
		"IntelAMT":   {ProviderNameIntelAMT, "IntelAMT"},
		"Dell":       {ProviderNameDell, "Dell"},
		"Supermicro": {ProviderNameSupermicro, "Supermicro"},
		"OpenBMC":    {ProviderNameOpenBMC, "OpenBMC"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			if diff := cmp.Diff(test.expected, test.provider.String()); diff != "" {
				t.Errorf("String() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
