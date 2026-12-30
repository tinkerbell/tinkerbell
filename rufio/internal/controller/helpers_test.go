package controller_test

import (
	"context"
	"fmt"
	"sync"

	bmclib "github.com/bmc-toolbox/bmclib/v2"
	bmclibbmc "github.com/bmc-toolbox/bmclib/v2/bmc"
	"github.com/bmc-toolbox/bmclib/v2/providers"
	common "github.com/bmc-toolbox/common"
	"github.com/go-logr/logr"
	"github.com/jacobweinstock/registrar"
	"github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	bmcv2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"github.com/tinkerbell/tinkerbell/rufio/internal/controller"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// This source file is currently a bucket of stuff. If it grows too big, consider breaking it
// into more granular helper sources.

// newScheme returns a scheme with the types Rufio reads and writes.
func newScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	if err := bmc.AddToScheme(scheme); err != nil {
		panic(err)
	}
	if err := bmcv2.AddToScheme(scheme); err != nil {
		panic(err)
	}
	if err := v1alpha2.AddToScheme(scheme); err != nil {
		panic(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		panic(err)
	}
	return scheme
}

// newClientBuilder creates a fake kube client builder loaded with Rufio's and Kubernetes'
// corev1 schemes, with a status subresource for each kind Rufio writes the status of, so status
// patches behave as they do against an API server.
func newClientBuilder() *fake.ClientBuilder {
	return fake.NewClientBuilder().
		WithScheme(newScheme()).
		WithStatusSubresource(&bmc.Job{}, &bmc.Machine{}, &bmc.Task{}, &bmcv2.Job{}, &v1alpha2.Hardware{}).
		WithIndex(&v1alpha2.Hardware{}, controller.HardwareBMCRefIndexKey, controller.HardwareBMCRefIndexFunc).
		WithIndex(&v1alpha2.Hardware{}, controller.HardwareMachineIndexKey, controller.HardwareMachineIndexFunc).
		WithIndex(&bmc.Task{}, controller.TaskJobIndexKey, controller.TaskJobIndexFunc)
}

type testProvider struct {
	PName                          string
	Proto                          string
	Powerstate                     string
	PowerSetOK                     bool
	BootdeviceOK                   bool
	VirtualMediaOK                 bool
	SecureBootEnabled              bool
	ErrOpen                        error
	ErrClose                       error
	ErrPowerStateGet               error
	ErrPowerStateSet               error
	ErrBootDeviceSet               error
	ErrVirtualMediaInsert          error
	ErrSetSecureBoot               error
	ErrResetSecureBootKeys         error
	ErrResetSecureBootDatabaseKeys error
	ErrImportSecureBootCertificate error
	ErrAllowCustomSecureBootKeys   error

	// AllowCustomSecureBootKeysCalledWith records the value passed to the last
	// AllowCustomSecureBootKeys call, or nil if it wasn't called.
	AllowCustomSecureBootKeysCalledWith *bool

	// ResetSecureBootKeysCalledWith records the resetType passed to the last
	// ResetSecureBootKeys call, so tests can assert it was forwarded correctly.
	ResetSecureBootKeysCalledWith string

	// ResetSecureBootDatabaseKeysCalledWith records the database/resetType passed
	// to the last ResetSecureBootDatabaseKeys call.
	ResetSecureBootDatabaseKeysCalledWith [2]string

	// ImportSecureBootCertificateCalledWith records the database/certificatePEM
	// passed to the last ImportSecureBootCertificate call.
	ImportSecureBootCertificateCalledWith [2]string

	// InventoryDevice and ErrInventory control the Inventory() implementation
	// below, used to test BMC inventory collection without a live BMC or a
	// Redfish simulator. InventoryCalls counts how many times Inventory() was
	// called, used to assert on reconcile cadence (e.g. once per 24h, not once
	// per 3-minute power-poll reconcile).
	InventoryDevice *common.Device
	ErrInventory    error
	InventoryCalls  int

	// NetworkBootEnabledOK and ErrSetNetworkBootEnabled control the
	// SetNetworkBootEnabled implementation below, used to test HTTPBootEnabled/PXEBootEnabled
	// without a live BMC.
	NetworkBootEnabledOK     bool
	ErrSetNetworkBootEnabled error

	// HTTPBootURIOK, ErrHTTPBootURISet, and SetHTTPBootURICalls control the
	// SetHTTPBootURI implementation below, used to test HTTPBootURL without a
	// live BMC.
	HTTPBootURIOK       bool
	ErrHTTPBootURISet   error
	SetHTTPBootURICalls []string

	// HTTPBootTLSModeOK, ErrHTTPBootTLSModeSet, and SetHTTPBootTLSModeCalls control the
	// SetHTTPBootTLSMode implementation below, used to test HTTPBootTLSMode without a
	// live BMC.
	HTTPBootTLSModeOK       bool
	ErrHTTPBootTLSModeSet   error
	SetHTTPBootTLSModeCalls []string

	// NetworkBootCallOrder records, across a single runNetworkBootConfig call, the order
	// SetHTTPBootTLSMode and SetHTTPBootURI were invoked in - used to assert TLS mode is set
	// before the URL, since a BMC that still has the stricter TLS mode active can reject a
	// plain-HTTP URL.
	NetworkBootCallOrder []string

	// FollowPowerSet makes PowerSet change the power state PowerStateGet reports,
	// as a BMC does once the power action took effect.
	FollowPowerSet bool

	// mu guards the fields below and Powerstate, which tests running controllers
	// concurrently read and change.
	mu sync.Mutex
	// Calls records every BMC call made through this provider, with its
	// arguments, in order. Opens counts the BMC sessions opened.
	Calls []string
	Opens int
}

func (t *testProvider) recordf(format string, args ...any) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.Calls = append(t.Calls, fmt.Sprintf(format, args...))
}

// recorded returns a copy of the BMC calls made so far and the number of sessions opened.
func (t *testProvider) recorded() ([]string, int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.Calls...), t.Opens
}

// setPowerState changes the power state the provider reports.
func (t *testProvider) setPowerState(s string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.Powerstate = s
}

func (t *testProvider) Name() string {
	if t.PName != "" {
		return t.PName
	}
	return "tester"
}

func (t *testProvider) Protocol() string {
	if t.Proto != "" {
		return t.Proto
	}
	return "redfish"
}

func (t *testProvider) Features() registrar.Features {
	return registrar.Features{
		providers.FeaturePowerState,
		providers.FeaturePowerSet,
		providers.FeatureBootDeviceSet,
		providers.FeatureVirtualMedia,
		providers.FeatureInventoryRead,
		providers.FeatureSetHTTPBootURI,
		providers.FeatureSetNetworkBootEnabled,
		providers.FeatureSetHTTPBootTLSMode,
		providers.FeatureSetSecureBoot,
		providers.FeatureResetSecureBootKeys,
		providers.FeatureResetSecureBootDatabaseKeys,
		providers.FeatureImportSecureBootCertificate,
		providers.FeatureAllowCustomSecureBootKeys,
	}
}

// Inventory implements bmc.InventoryGetter, so this fake provider can also serve
// bmclib.Client.Inventory() calls in tests — no live BMC or Redfish simulator
// needed.
func (t *testProvider) Inventory(_ context.Context) (*common.Device, error) {
	t.recordf("Inventory")
	t.mu.Lock()
	defer t.mu.Unlock()
	t.InventoryCalls++
	return t.InventoryDevice, t.ErrInventory
}

func (t *testProvider) Open(_ context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.Opens++
	return t.ErrOpen
}

func (t *testProvider) Close(_ context.Context) error {
	return t.ErrClose
}

func (t *testProvider) PowerStateGet(_ context.Context) (string, error) {
	t.recordf("PowerStateGet")
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.Powerstate, t.ErrPowerStateGet
}

func (t *testProvider) PowerSet(_ context.Context, state string) (ok bool, err error) {
	t.recordf("PowerSet(%s)", state)
	if t.FollowPowerSet && t.ErrPowerStateSet == nil {
		switch state {
		case "on":
			t.setPowerState("on")
		case "off", "soft":
			t.setPowerState("off")
		}
	}
	return t.PowerSetOK, t.ErrPowerStateSet
}

func (t *testProvider) BootDeviceSet(_ context.Context, device string, persistent, efiBoot bool) (ok bool, err error) {
	t.recordf("BootDeviceSet(%s, persistent=%v, efi=%v)", device, persistent, efiBoot)
	return t.BootdeviceOK, t.ErrBootDeviceSet
}

func (t *testProvider) SetVirtualMedia(_ context.Context, kind string, mediaURL string) (ok bool, err error) {
	t.recordf("SetVirtualMedia(%s, %s)", kind, mediaURL)
	return t.VirtualMediaOK, t.ErrVirtualMediaInsert
}

func (t *testProvider) SetNetworkBootEnabled(_ context.Context, httpBoot, pxeBoot *bool) (ok bool, err error) {
	t.recordf("SetNetworkBootEnabled(%v, %v)", fmtBoolPtr(httpBoot), fmtBoolPtr(pxeBoot))
	return t.NetworkBootEnabledOK, t.ErrSetNetworkBootEnabled
}

func (t *testProvider) SetHTTPBootURI(_ context.Context, uri string) (ok bool, err error) {
	t.recordf("SetHTTPBootURI(%s)", uri)
	t.SetHTTPBootURICalls = append(t.SetHTTPBootURICalls, uri)
	t.NetworkBootCallOrder = append(t.NetworkBootCallOrder, "SetHTTPBootURI")
	return t.HTTPBootURIOK, t.ErrHTTPBootURISet
}

func (t *testProvider) SetHTTPBootTLSMode(_ context.Context, mode bmclibbmc.HTTPBootTLSMode) (ok bool, err error) {
	t.recordf("SetHTTPBootTLSMode(%s)", mode)
	t.SetHTTPBootTLSModeCalls = append(t.SetHTTPBootTLSModeCalls, string(mode))
	t.NetworkBootCallOrder = append(t.NetworkBootCallOrder, "SetHTTPBootTLSMode")
	return t.HTTPBootTLSModeOK, t.ErrHTTPBootTLSModeSet
}

func fmtBoolPtr(b *bool) string {
	if b == nil {
		return "nil"
	}
	return fmt.Sprint(*b)
}

func (t *testProvider) SetSecureBoot(_ context.Context, enable bool) error {
	if t.ErrSetSecureBoot == nil {
		t.SecureBootEnabled = enable
	}
	return t.ErrSetSecureBoot
}

func (t *testProvider) AllowCustomSecureBootKeys(_ context.Context, enable bool) (rebootRequired bool, err error) {
	t.AllowCustomSecureBootKeysCalledWith = &enable
	return false, t.ErrAllowCustomSecureBootKeys
}

func (t *testProvider) ResetSecureBootKeys(_ context.Context, resetType bmclibbmc.ResetSecureBootKeysType) error {
	t.ResetSecureBootKeysCalledWith = string(resetType)
	return t.ErrResetSecureBootKeys
}

func (t *testProvider) ResetSecureBootDatabaseKeys(_ context.Context, database bmclibbmc.SecureBootDatabase, resetType bmclibbmc.ResetSecureBootDatabaseKeysType) error {
	t.ResetSecureBootDatabaseKeysCalledWith = [2]string{string(database), string(resetType)}
	return t.ErrResetSecureBootDatabaseKeys
}

func (t *testProvider) ImportSecureBootCertificate(_ context.Context, database bmclibbmc.SecureBootDatabase, certificatePEM string) error {
	t.ImportSecureBootCertificateCalledWith = [2]string{string(database), certificatePEM}
	return t.ErrImportSecureBootCertificate
}

// newMockBMCClientFactoryFunc returns a new BMCClientFactoryFunc.
func newTestClient(provider *testProvider) controller.ClientFunc {
	return func(ctx context.Context, log logr.Logger, conn *bmcv2.Connection, creds controller.Credentials) (*bmclib.Client, error) {
		o := controller.Translate(conn, creds)
		reg := registrar.NewRegistry(registrar.WithLogger(log))
		reg.Register(provider.Name(), provider.Protocol(), provider.Features(), nil, provider)
		o = append(o, bmclib.WithLogger(log), bmclib.WithRegistry(reg))
		cl := bmclib.NewClient(conn.Host, creds.Username, creds.Password, o...)
		return cl, cl.Open(ctx)
	}
}

// mustCalls returns the provider calls recorded so far.
func mustCalls(p *testProvider) []string {
	calls, _ := p.recorded()
	return calls
}
