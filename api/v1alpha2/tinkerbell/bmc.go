package tinkerbell

import "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"

// BMC contains connection and configuration data for a BMC (Baseboard Management Controller).
type BMC struct {
	// Connection contains connection data for a Baseboard Management Controller.
	// +optional
	Connection *bmc.Connection `json:"connection,omitempty"`
}
