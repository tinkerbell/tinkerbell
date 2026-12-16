package controller

import (
	"testing"

	bmcv1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
)

func TestPowerStateEdges(t *testing.T) {
	tests := []struct {
		state   powerState
		machine bmcv1.PowerState
	}{
		{powerOn, bmcv1.On},
		{powerOff, bmcv1.Off},
		{powerUnknown, bmcv1.Unknown},
		{powerState("anything else"), bmcv1.Unknown},
	}
	for _, tt := range tests {
		if got := tt.state.machineStatus(); got != tt.machine {
			t.Errorf("%q.machineStatus() = %q, want %q", tt.state, got, tt.machine)
		}
	}

	// The round trip through a Machine's status keeps the state.
	for _, s := range []powerState{powerOn, powerOff, powerUnknown} {
		if got := powerStateOfMachine(s.machineStatus()); got != s {
			t.Errorf("powerStateOfMachine(%q.machineStatus()) = %q, want %q", s, got, s)
		}
	}
	if got := powerStateOfMachine(bmcv1.PowerState("")); got != powerUnknown {
		t.Errorf("powerStateOfMachine(empty) = %q, want %q", got, powerUnknown)
	}
}
