package controller

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bmc-toolbox/bmclib/v2"
	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	bmcv1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	"github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// selfSignedRedfish is a TLS Redfish service whose certificate no CA signed.
func selfSignedRedfish(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	body := func(w http.ResponseWriter, s string) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(s))
	}
	mux.HandleFunc("GET /redfish/v1/", func(w http.ResponseWriter, _ *http.Request) {
		body(w, `{"@odata.id": "/redfish/v1/", "RedfishVersion": "1.17.0", "Systems": {"@odata.id": "/redfish/v1/Systems"}}`)
	})
	mux.HandleFunc("GET /redfish/v1/Systems", func(w http.ResponseWriter, _ *http.Request) {
		body(w, `{"@odata.id": "/redfish/v1/Systems", "Members": [{"@odata.id": "/redfish/v1/Systems/System_0"}], "Members@odata.count": 1}`)
	})
	mux.HandleFunc("GET /redfish/v1/Systems/System_0", func(w http.ResponseWriter, _ *http.Request) {
		body(w, `{"@odata.id": "/redfish/v1/Systems/System_0", "Id": "System_0", "Name": "System_0", "PowerState": "On"}`)
	})
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)

	return srv
}

// redfishConnection is a connection to srv that only tries the Redfish provider.
func redfishConnection(t *testing.T, srv *httptest.Server, tls *bmc.TLS) *bmc.Connection {
	t.Helper()
	host, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	basic := true

	return &bmc.Connection{
		Host:              host,
		TLS:               tls,
		ProviderSelection: &bmc.ProviderSelection{Policy: bmc.ProviderSelectionPolicyOnly, Providers: []bmc.ProviderName{bmc.ProviderNameRedfish}},
		ProviderOptions:   &bmc.ProviderOptions{Redfish: &bmc.RedfishOptions{Port: int32(port), UseBasicAuth: &basic}},
	}
}

// newBMCClient opens a session for conn as Rufio's ClientFunc does.
func newBMCClient(ctx context.Context, conn *bmc.Connection, creds Credentials) (*bmclib.Client, error) {
	return NewClientFunc(10*time.Second)(ctx, logr.Discard(), conn, creds)
}

func ptrTo[T any](v T) *T { return &v }

// A BMC's certificate is verified unless its connection sets tls.verificationDisabled: a BMC with
// a self-signed certificate is refused without it.
func TestTLSVerification(t *testing.T) {
	srv := selfSignedRedfish(t)
	creds := Credentials{Username: "user", Password: "pass"}

	tests := map[string]struct {
		tls      *bmc.TLS
		wantX509 bool
	}{
		"unset":                      {wantX509: true},
		"empty tls":                  {tls: &bmc.TLS{}, wantX509: true},
		"verificationDisabled":       {tls: &bmc.TLS{VerificationDisabled: ptrTo(true)}},
		"verificationDisabled false": {tls: &bmc.TLS{VerificationDisabled: ptrTo(false)}, wantX509: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cl, err := newBMCClient(context.Background(), redfishConnection(t, srv, tt.tls), creds)
			if cl != nil {
				_ = cl.Close(context.Background())
			}
			switch {
			case tt.wantX509 && (err == nil || !strings.Contains(err.Error(), "x509")):
				t.Errorf("newBMCClient() error = %v, want an x509 verification error", err)
			case !tt.wantX509 && err != nil:
				t.Errorf("newBMCClient() error = %v, want a connection", err)
			}
		})
	}
}

// fakeIpmitool returns the path of an empty file, so bmclib registers its ipmitool provider
// without the ipmitool binary installed. It is never run.
func fakeIpmitool(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ipmitool")
	if err := os.WriteFile(path, nil, 0o755); err != nil {
		t.Fatal(err)
	}

	return path
}

func registeredProviders(cl *bmclib.Client) []string {
	var got []string
	for _, d := range cl.Registry.Drivers {
		got = append(got, d.Name)
	}

	return got
}

// The providers a connection selects are the ones bmclib registers (Only) or tries first (Prefer),
// checked against the names bmclib itself lists.
func TestProviderSelectionOnly(t *testing.T) {
	tests := map[string]struct {
		selection *bmc.ProviderSelection
		want      []string
	}{
		"no selection registers every provider": {want: bmclib.ProviderNames()},
		"Only IPMITool": {
			selection: &bmc.ProviderSelection{Policy: bmc.ProviderSelectionPolicyOnly, Providers: []bmc.ProviderName{bmc.ProviderNameIPMITool}},
			want:      []string{"ipmitool"},
		},
		"Only Redfish and IntelAMT": {
			selection: &bmc.ProviderSelection{Policy: bmc.ProviderSelectionPolicyOnly, Providers: []bmc.ProviderName{bmc.ProviderNameRedfish, bmc.ProviderNameIntelAMT}},
			want:      []string{"gofish", "IntelAMT"},
		},
		"Only keeps the listed order": {
			selection: &bmc.ProviderSelection{Policy: bmc.ProviderSelectionPolicyOnly, Providers: []bmc.ProviderName{bmc.ProviderNameRedfish, bmc.ProviderNameIPMITool}},
			want:      []string{"gofish", "ipmitool"},
		},
		"Prefer puts the named providers first, in order": {
			selection: &bmc.ProviderSelection{Policy: bmc.ProviderSelectionPolicyPrefer, Providers: []bmc.ProviderName{bmc.ProviderNameRedfish, bmc.ProviderNameIPMITool}},
			want:      slices.Concat([]string{"gofish", "ipmitool"}, slices.DeleteFunc(bmclib.ProviderNames(), func(n string) bool { return n == "gofish" || n == "ipmitool" })),
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			conn := &bmc.Connection{Host: "127.0.0.1", ProviderSelection: tt.selection}
			cl := buildBMCClient(logr.Discard(), conn, Credentials{Username: "u", Password: "p"}, bmclib.WithIpmitoolPath(fakeIpmitool(t)))
			if diff := cmp.Diff(tt.want, registeredProviders(cl)); diff != "" {
				t.Errorf("registered providers (-want +got):\n%s", diff)
			}
		})
	}
}

// #1229: a v1alpha1 Machine's providerOptions.providers limits its providers, through the
// v1alpha2 conversion (policy Only).
func TestMachineProvidersLimitTheClient(t *testing.T) {
	tests := map[string]struct {
		providers []bmcv1.ProviderName
		want      []string
	}{
		"no providers uses every provider": {want: bmclib.ProviderNames()},
		"gofish only":                      {providers: []bmcv1.ProviderName{"gofish"}, want: []string{"gofish"}},
		"names are case insensitive":       {providers: []bmcv1.ProviderName{"GoFish", "intelamt"}, want: []string{"gofish", "IntelAMT"}},
		"ipmi names both IPMI providers":   {providers: []bmcv1.ProviderName{"ipmi"}, want: []string{"ipmi", "ipmitool"}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			v1 := bmcv1.Connection{Host: "127.0.0.1", ProviderOptions: &bmcv1.ProviderOptions{Providers: tt.providers}}
			conn, err := connectionOf(&bmcv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "ns"}, Spec: bmcv1.MachineSpec{Connection: v1}})
			if err != nil {
				t.Fatal(err)
			}
			cl := buildBMCClient(logr.Discard(), conn, Credentials{Username: "u", Password: "p"}, bmclib.WithIpmitoolPath(fakeIpmitool(t)))
			got := registeredProviders(cl)
			slices.Sort(got)
			want := slices.Clone(tt.want)
			slices.Sort(want)
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("registered providers (-want +got):\n%s", diff)
			}
		})
	}
}

// caBundle returns a ConfigMap, in namespace ns, holding the certificate of srv.
func caBundle(srv *httptest.Server, ns string) *corev1.ConfigMap {
	data := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))

	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "bmc-ca"}, Data: map[string]string{"ca.crt": data}}
}

// unrelatedCABundle returns a ConfigMap, in namespace ns, holding a certificate that signed no BMC.
// (httptest TLS servers all share one certificate, so another one cannot stand in for it.)
func unrelatedCABundle(t *testing.T, ns string) *corev1.ConfigMap {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "unrelated"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}

	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "bmc-ca"}, Data: map[string]string{"ca.crt": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))}}
}

// tls.caBundleConfigMapRef is read from the connection's namespace and its certificates verify the
// BMC: the connection opens with the bundle and fails with x509 without it.
func TestCABundleConfigMap(t *testing.T) {
	srv := selfSignedRedfish(t)
	ref := &bmc.ConfigMapKeyReference{Name: "bmc-ca", Key: "ca.crt"}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "creds"},
		Data:       map[string][]byte{"username": []byte("user"), "password": []byte("pass")},
	}

	open := func(t *testing.T, tls *bmc.TLS, objs ...*corev1.ConfigMap) error {
		t.Helper()
		b := fake.NewClientBuilder().WithObjects(secret)
		for _, o := range objs {
			b = b.WithObjects(o)
		}
		conn := redfishConnection(t, srv, tls)
		conn.CredentialsSecretRef = &bmc.CredentialsSecretReference{Name: "creds"}
		creds, err := resolveCredentials(context.Background(), b.Build(), "ns", conn)
		if err != nil {
			return err
		}
		cl, err := newBMCClient(context.Background(), conn, creds)
		if cl != nil {
			_ = cl.Close(context.Background())
		}

		return err
	}

	t.Run("verifies with the bundle", func(t *testing.T) {
		if err := open(t, &bmc.TLS{VerificationDisabled: ptrTo(false), CABundleConfigMapRef: ref}, caBundle(srv, "ns")); err != nil {
			t.Errorf("error = %v, want a connection verified against the bundle", err)
		}
	})
	t.Run("verifies with the bundle and tls.verificationDisabled unset", func(t *testing.T) {
		if err := open(t, &bmc.TLS{CABundleConfigMapRef: ref}, caBundle(srv, "ns")); err != nil {
			t.Errorf("error = %v, want a connection verified against the bundle", err)
		}
	})
	t.Run("fails without the bundle", func(t *testing.T) {
		if err := open(t, &bmc.TLS{VerificationDisabled: ptrTo(false)}); err == nil || !strings.Contains(err.Error(), "x509") {
			t.Errorf("error = %v, want an x509 error", err)
		}
	})
	t.Run("a bundle that does not hold the certificate fails with x509", func(t *testing.T) {
		if err := open(t, &bmc.TLS{VerificationDisabled: ptrTo(false), CABundleConfigMapRef: ref}, unrelatedCABundle(t, "ns")); err == nil || !strings.Contains(err.Error(), "x509") {
			t.Errorf("error = %v, want an x509 error", err)
		}
	})
	t.Run("the ConfigMap is read from the connection's namespace", func(t *testing.T) {
		err := open(t, &bmc.TLS{VerificationDisabled: ptrTo(false), CABundleConfigMapRef: ref}, caBundle(srv, "elsewhere"))
		if err == nil || !strings.Contains(err.Error(), "not found") {
			t.Errorf("error = %v, want the ConfigMap not found in the connection's namespace", err)
		}
	})
}
