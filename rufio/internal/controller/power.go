package controller

import (
	"context"
	"fmt"
	"strings"

	bmclib "github.com/bmc-toolbox/bmclib/v2"
	bmcv1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
)

// powerState is the power state of a machine as Rufio understands it, whatever the
// API version it reports it in. The v1alpha1 Machine status and the v1alpha2 Hardware
// conditions each take it at their own edge.
type powerState string

const (
	powerOn      powerState = "on"
	powerOff     powerState = "off"
	powerUnknown powerState = "unknown"
)

// toPowerState takes a raw BMC power state response and converts it to a powerState.
func toPowerState(state string) powerState {
	// The IPMI providers report "Chassis Power is on"/"Chassis Power is off", and
	// the ipmitool provider returns ipmitool's combined stdout and stderr, so the
	// state line can follow warning lines. Redfish and the others report the bare
	// state. Check each line on its own.
	//
	// Only terminal states map to On/Off. Transition states such as Redfish's
	// "PoweringOff" and "PoweringOn" must stay Unknown so callers keep waiting.
	for line := range strings.Lines(state) {
		line = strings.TrimSpace(strings.ToLower(line))
		line = strings.TrimPrefix(line, "chassis power is ")
		switch line {
		case "on":
			return powerOn
		case "off":
			return powerOff
		}
	}

	return powerUnknown
}

// machineStatus is p as the status of a v1alpha1 Machine.
func (p powerState) machineStatus() bmcv1.PowerState {
	switch p {
	case powerOn:
		return bmcv1.On
	case powerOff:
		return bmcv1.Off
	default:
		return bmcv1.Unknown
	}
}

// powerStateOfMachine is the power state a v1alpha1 Machine reports in its status.
func powerStateOfMachine(p bmcv1.PowerState) powerState {
	switch p {
	case bmcv1.On:
		return powerOn
	case bmcv1.Off:
		return powerOff
	default:
		return powerUnknown
	}
}

// readPowerState asks the BMC for its power state.
func readPowerState(ctx context.Context, bmcClient *bmclib.Client) (powerState, string, error) {
	raw, err := bmcClient.GetPowerState(ctx)
	if err != nil {
		return powerUnknown, "", fmt.Errorf("get power state: %w", err)
	}

	return toPowerState(raw), raw, nil
}
