package bmc

const (
	// PowerOperationOn turns the machine on.
	PowerOperationOn PowerOperation = "On"
	// PowerOperationOff turns the machine off immediately, without shutting down its operating system.
	PowerOperationOff PowerOperation = "Off"
	// PowerOperationGracefulShutdown asks the machine's operating system to shut down. Not every
	// BMC supports it (IntelAMT and Home Assistant don't).
	PowerOperationGracefulShutdown PowerOperation = "GracefulShutdown"
	// PowerOperationForceRestart restarts the machine immediately, without shutting down its
	// operating system. Not every BMC supports it (IntelAMT and Home Assistant don't).
	PowerOperationForceRestart PowerOperation = "ForceRestart"
	// PowerOperationPowerCycle turns the machine off and then on again. Not every BMC supports it
	// (Home Assistant doesn't).
	PowerOperationPowerCycle PowerOperation = "PowerCycle"

	BootDevicePXE   BootDevice = "PXE"
	BootDeviceDisk  BootDevice = "Disk"
	BootDeviceBIOS  BootDevice = "BIOS"
	BootDeviceCDROM BootDevice = "CDROM"
	BootDeviceSafe  BootDevice = "Safe"
	BootDeviceUSB   BootDevice = "USB"
	// BootDeviceUSBCDROM is the BMC's virtual CD as a USB CD: Redfish UsbCd, IPMI boot device selector 8.
	BootDeviceUSBCDROM BootDevice = "USBCDROM"
	// BootDeviceUEFIHTTP is UEFI HTTP Boot.
	BootDeviceUEFIHTTP BootDevice = "UEFIHTTP"

	// BootOverrideOnce sets the boot device for the next boot only.
	BootOverrideOnce BootOverride = "Once"
	// BootOverridePersistent sets the boot device for every boot until it is changed.
	BootOverridePersistent BootOverride = "Persistent"

	// BootDeviceModeUEFI boots the device with UEFI.
	BootDeviceModeUEFI BootDeviceMode = "UEFI"
	// BootDeviceModeBIOS boots the device with legacy BIOS.
	BootDeviceModeBIOS BootDeviceMode = "BIOS"

	// VirtualMediaCD represents a virtual CD-ROM.
	VirtualMediaCD VirtualMediaKind = "CD"

	// VirtualMediaStateInserted means the virtual media holds an image.
	VirtualMediaStateInserted VirtualMediaState = "Inserted"
	// VirtualMediaStateEjected means the virtual media holds no image.
	VirtualMediaStateEjected VirtualMediaState = "Ejected"

	// HTTPBootTLSModeNone allows fetching the boot image over plain HTTP.
	HTTPBootTLSModeNone HTTPBootTLSMode = "None"
	// HTTPBootTLSModeOneWay requires HTTPS, with the server authenticated by the client.
	HTTPBootTLSModeOneWay HTTPBootTLSMode = "OneWay"
)

// BootDevice represents boot device of the Machine.
// +kubebuilder:validation:Enum=PXE;Disk;BIOS;CDROM;Safe;USB;USBCDROM;UEFIHTTP
type BootDevice string

// BootOverride is how long a boot device setting lasts.
// +kubebuilder:validation:Enum=Once;Persistent
type BootOverride string

// BootDeviceMode is the firmware interface a boot device is booted with.
// +kubebuilder:validation:Enum=UEFI;BIOS
type BootDeviceMode string

// VirtualMediaKind represents the kind of virtual media.
type VirtualMediaKind string

// VirtualMediaState is whether virtual media holds an image.
// +kubebuilder:validation:Enum=Inserted;Ejected
type VirtualMediaState string

// HTTPBootTLSMode is the TLS authentication mode UEFI HTTP Boot uses to connect to its boot server.
// +kubebuilder:validation:Enum=None;OneWay
type HTTPBootTLSMode string

// PowerOperation changes the power state of a machine.
// +kubebuilder:validation:Enum=On;Off;GracefulShutdown;ForceRestart;PowerCycle
type PowerOperation string

// VirtualMediaOperation sets what a machine's virtual media holds.
// +kubebuilder:validation:XValidation:rule="self.state == 'Inserted' ? has(self.url) : !has(self.url)",message="url is required when state is Inserted and not allowed when state is Ejected"
type VirtualMediaOperation struct {
	// Kind is the kind of virtual media.
	// +required
	Kind VirtualMediaKind `json:"kind"`

	// State is whether the virtual media holds an image.
	// +required
	State VirtualMediaState `json:"state"`

	// URL is the image the virtual media holds when State is Inserted.
	// +kubebuilder:validation:Format=uri
	// +optional
	URL string `json:"url,omitempty"`
}

// BootDeviceOperation sets a machine's first boot device.
type BootDeviceOperation struct {
	// Name is the device to set as the first boot device. To boot virtual media, use the device the
	// BMC presents it as, for example USBCDROM on some Supermicro, USB on NVIDIA's OpenBMC (GB200)
	// and CDROM where it is an optical device.
	// +required
	Name BootDevice `json:"name"`

	// Override is how long the setting lasts. Unset means Once.
	// +optional
	Override BootOverride `json:"override,omitempty"`

	// Mode is the firmware interface the device is booted with. Unset means the boot mode of the
	// Hardware the operation is for, or UEFI when there is no Hardware.
	// +optional
	Mode BootDeviceMode `json:"mode,omitempty"`
}

// NetworkBootConfigOperation configures a machine's network boot protocols. These are firmware
// settings; they take effect at the machine's next reset.
// +kubebuilder:validation:MinProperties:=1
type NetworkBootConfigOperation struct {
	// PXE configures legacy PXE boot. Unset leaves it as it is.
	// +optional
	PXE *PXEBootConfig `json:"pxe,omitempty"`

	// HTTP configures UEFI HTTP Boot. Unset leaves it as it is.
	// +optional
	HTTP *HTTPBootConfig `json:"http,omitempty"`
}

// PXEBootConfig configures legacy PXE boot.
type PXEBootConfig struct {
	// Enabled turns PXE boot on (true) or off (false).
	// +required
	Enabled *bool `json:"enabled"`
}

// HTTPBootConfig configures UEFI HTTP Boot. Unset fields leave their setting as it is.
// +kubebuilder:validation:MinProperties:=1
type HTTPBootConfig struct {
	// Enabled turns UEFI HTTP Boot, IPv4 and IPv6 both, on (true) or off (false).
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// URL is where UEFI HTTP Boot fetches its boot image from. Setting it doesn't turn HTTP Boot on.
	// +kubebuilder:validation:Format=uri
	// +kubebuilder:validation:XValidation:rule="self.startsWith('http://') || self.startsWith('https://')",message="url must be an http or https URL"
	// +optional
	URL *string `json:"url,omitempty"`

	// TLSMode is the TLS authentication mode UEFI HTTP Boot uses to connect to its boot server.
	// Some hardware defaults to OneWay, which rejects a URL that isn't HTTPS. Not every BMC
	// supports it (Dell does); the operation fails with the provider's error if the BMC doesn't.
	// +optional
	TLSMode *HTTPBootTLSMode `json:"tlsMode,omitempty"`
}

// SecureBootOperation changes a machine's UEFI Secure Boot. Exactly one field must be set; to
// make several changes, use one operation per change. Operations are sent to the BMC in the
// order they are listed, but when the BMC applies them (typically on the next reboot) is up to
// the BMC.
// +kubebuilder:validation:MinProperties:=1
// +kubebuilder:validation:MaxProperties:=1
type SecureBootOperation struct {
	// Enabled turns UEFI Secure Boot on (true) or off (false).
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// Policy is which Secure Boot keys the platform uses: Standard uses the platform's default
	// keys, Custom lets the keys be changed through the BMC. This is distinct from enabling
	// Secure Boot itself and from the standardized Setup/Audit/User/Deployed platform mode. Not
	// every BMC supports it; the operation fails with the provider's error if the BMC doesn't.
	// +optional
	Policy SecureBootPolicy `json:"policy,omitempty"`

	// ResetKeys resets or deletes Secure Boot keys, in all key databases or in one.
	// +optional
	ResetKeys *SecureBootResetKeys `json:"resetKeys,omitempty"`

	// CertificateImport imports a certificate into a single Secure Boot key database.
	// +optional
	CertificateImport *SecureBootCertificateImport `json:"certificateImport,omitempty"`
}

// SecureBootPolicy is which Secure Boot keys a platform uses.
// +kubebuilder:validation:Enum=Standard;Custom
type SecureBootPolicy string

const (
	// SecureBootPolicyStandard uses the platform's default Secure Boot keys.
	SecureBootPolicyStandard SecureBootPolicy = "Standard"

	// SecureBootPolicyCustom lets the Secure Boot keys be changed through the BMC.
	SecureBootPolicyCustom SecureBootPolicy = "Custom"
)

// SecureBootResetKeys is a reset of UEFI Secure Boot keys.
// +kubebuilder:validation:XValidation:rule="!has(self.database) || self.resetType != 'DeletePK'",message="DeletePK can't be used with a database; it applies to PK only"
type SecureBootResetKeys struct {
	// Database is the UEFI Secure Boot key database to reset. Unset means every database, PK
	// included. PK is not offered; use DeletePK, without a database, to clear it.
	// +kubebuilder:validation:Enum=KEK;db;dbx
	// +optional
	Database string `json:"database,omitempty"`

	// ResetType is the type of key reset: ResetAllKeysToDefault restores the keys to their
	// platform defaults, DeleteAllKeys deletes them, and DeletePK deletes only PK. DeleteAllKeys
	// on every database and DeletePK both put the firmware in Setup Mode.
	// +kubebuilder:validation:Enum=ResetAllKeysToDefault;DeleteAllKeys;DeletePK
	// +required
	ResetType string `json:"resetType"`
}

// ConfigMapKeyReference references a specific key within a ConfigMap in the same namespace as
// the object that holds the reference.
type ConfigMapKeyReference struct {
	// Name of the ConfigMap.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Key within the ConfigMap's data.
	// +kubebuilder:validation:MinLength=1
	Key string `json:"key"`
}

// SecretKeyReference references a specific key within a Secret in the same namespace as the
// object that holds the reference.
type SecretKeyReference struct {
	// Name of the Secret.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Key within the Secret's data.
	// +kubebuilder:validation:MinLength=1
	Key string `json:"key"`
}

// SecureBootCertificateImport is an import of a certificate into a single UEFI Secure Boot key
// database, without touching any other database (e.g. leaving PK, and therefore Setup Mode,
// untouched).
type SecureBootCertificateImport struct {
	// Database is the UEFI Secure Boot key database to import the certificate into.
	// +kubebuilder:validation:Enum=PK;KEK;db;dbx
	Database string `json:"database"`

	// CertificatePEMConfigMapRef references the key of a ConfigMap, in the namespace of the
	// Workflow, Job or Task, that holds the PEM-encoded certificate to import. A certificate
	// isn't secret, but is typically too large and too reused across Workflows to inline
	// directly into an Action.
	CertificatePEMConfigMapRef ConfigMapKeyReference `json:"certificatePEMConfigMapRef"`
}

func (b BootDevice) String() string {
	return string(b)
}

func (v VirtualMediaKind) String() string {
	return string(v)
}

func (p PowerOperation) String() string {
	return string(p)
}

// Operation is a single operation against a BMC. Exactly one of its operation fields must be set.
// +kubebuilder:validation:XValidation:rule="(has(self.power) ? 1 : 0) + (has(self.bootDevice) ? 1 : 0) + (has(self.virtualMedia) ? 1 : 0) + (has(self.networkBootConfig) ? 1 : 0) + (has(self.secureBoot) ? 1 : 0) == 1",message="exactly one of power, bootDevice, virtualMedia, networkBootConfig, or secureBoot must be specified"
type Operation struct {
	// Power changes the machine's power state.
	// +optional
	Power *PowerOperation `json:"power,omitempty"`

	// BootDevice sets the machine's first boot device.
	// +optional
	BootDevice *BootDeviceOperation `json:"bootDevice,omitempty"`

	// VirtualMedia sets what the machine's virtual media holds.
	// +optional
	VirtualMedia *VirtualMediaOperation `json:"virtualMedia,omitempty"`

	// NetworkBootConfig configures the machine's network boot protocols, PXE and UEFI HTTP Boot.
	// +optional
	NetworkBootConfig *NetworkBootConfigOperation `json:"networkBootConfig,omitempty"`

	// SecureBoot changes the machine's UEFI Secure Boot: turning it on or off, setting its key
	// policy, resetting its keys, or importing a certificate.
	// +optional
	SecureBoot *SecureBootOperation `json:"secureBoot,omitempty"`

	// TimeoutSeconds is how long the operation may run before it fails.
	// Unset means the runtime's default.
	// +kubebuilder:validation:Minimum=1
	// +optional
	TimeoutSeconds *int64 `json:"timeoutSeconds,omitempty"`
}
