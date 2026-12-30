package controller_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	bmclib "github.com/bmc-toolbox/bmclib/v2"
	"github.com/go-logr/logr"
	"github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	bmcv2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"github.com/tinkerbell/tinkerbell/rufio/internal/controller"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// The rpc provider talks to its consumer through bmclib's shared HTTP client, so it shows
// whether Connection.InsecureTLS reaches that client. httptest's certificate is not in the
// system trust store, so it can only be accepted when verification is skipped.
func TestTranslateInsecureTLS(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	tests := map[string]struct {
		insecureTLS bool
		wantErr     string
	}{
		"insecureTLS true skips verification":        {insecureTLS: true},
		"insecureTLS false verifies the certificate": {insecureTLS: false, wantErr: "certificate"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			conn := v2Connection(t, bmc.Connection{
				Host:            "127.0.0.1",
				ProviderOptions: &bmc.ProviderOptions{RPC: &bmc.RPCOptions{ConsumerURL: srv.URL}},
				InsecureTLS:     tt.insecureTLS,
			})
			cl := bmclib.NewClient("127.0.0.1", "", "", controller.Translate(conn, controller.Credentials{})...)
			cl.Registry.Drivers = cl.Registry.For("rpc")

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err := cl.Open(ctx)
			if tt.wantErr == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("want an error containing %q, got %v", tt.wantErr, err)
			}
		})
	}
}

// gofish goes through bmclib's Redfish wrapper, which turned verification back off before
// bmc-toolbox/bmclib#488. A request reaches the server only after a completed TLS handshake,
// and httptest's certificate is not in the system trust store.
func TestTranslateInsecureTLSGofish(t *testing.T) {
	for name, insecureTLS := range map[string]bool{
		"insecureTLS true skips verification":        true,
		"insecureTLS false verifies the certificate": false,
	} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.WriteHeader(http.StatusNotFound)
			}))
			defer srv.Close()
			u, err := url.Parse(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			port, err := strconv.Atoi(u.Port())
			if err != nil {
				t.Fatal(err)
			}
			conn := v2Connection(t, bmc.Connection{
				Host:            u.Hostname(),
				ProviderOptions: &bmc.ProviderOptions{Redfish: &bmc.RedfishOptions{Port: port}},
				InsecureTLS:     insecureTLS,
			})
			cl := bmclib.NewClient(u.Hostname(), "user", "pass", controller.Translate(conn, controller.Credentials{})...)
			cl.Registry.Drivers = cl.Registry.For("gofish")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err = cl.Open(ctx) // fails either way, since the server answers 404
			if insecureTLS && requests.Load() == 0 {
				t.Fatal("expected the TLS handshake to complete")
			}
			if !insecureTLS && requests.Load() != 0 {
				t.Fatalf("%d request(s) completed against an untrusted certificate", requests.Load())
			}
			if !insecureTLS && (err == nil || !strings.Contains(err.Error(), "certificate")) {
				t.Fatalf("want a certificate error, got %v", err)
			}
		})
	}
}

// recordInsecureTLS returns a ClientFunc that records whether every connection it is given
// skips TLS verification, then fails to connect, so the reconcilers stop before talking to a BMC.
func recordInsecureTLS(got *[]bool) controller.ClientFunc {
	return func(_ context.Context, _ logr.Logger, conn *bmcv2.Connection, _ controller.Credentials) (*bmclib.Client, error) {
		*got = append(*got, conn.TLS != nil && conn.TLS.VerificationDisabled != nil && *conn.TLS.VerificationDisabled)
		return nil, errors.New("not connecting in this test")
	}
}

func TestMachineReconcileInsecureTLS(t *testing.T) {
	for _, insecureTLS := range []bool{true, false} {
		t.Run(fmt.Sprintf("insecureTLS %v", insecureTLS), func(t *testing.T) {
			bm := createMachine()
			bm.Spec.Connection.InsecureTLS = insecureTLS
			cluster := newClientBuilder().WithObjects(bm, createSecret()).Build()

			var got []bool
			r := controller.NewMachineReconciler(cluster, events.NewFakeRecorder(2), recordInsecureTLS(&got), 0, 0, false)
			_, _ = r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: bm.Namespace, Name: bm.Name}})

			if len(got) != 1 || got[0] != insecureTLS {
				t.Fatalf("want one client built with InsecureTLS %v, got %v", insecureTLS, got)
			}
		})
	}
}

func TestTaskReconcileInsecureTLS(t *testing.T) {
	for _, insecureTLS := range []bool{true, false} {
		t.Run(fmt.Sprintf("insecureTLS %v", insecureTLS), func(t *testing.T) {
			secret := createSecret()
			secret.Namespace = "default" // a connection reads its Secret from its own namespace
			task := createTask("PowerOn", getAction("PowerOn"), secret)
			task.Spec.Connection.InsecureTLS = insecureTLS
			cluster := newClientBuilder().WithObjects(task, secret).Build()

			var got []bool
			r := controller.NewTaskReconciler(cluster, recordInsecureTLS(&got))
			_, _ = r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: task.Namespace, Name: task.Name}})

			if len(got) != 1 || got[0] != insecureTLS {
				t.Fatalf("want one client built with InsecureTLS %v, got %v", insecureTLS, got)
			}
		})
	}
}

// v2Connection returns the v1alpha2 form of the connection of a bmc Machine in the default namespace.
func v2Connection(t *testing.T, c bmc.Connection) *bmcv2.Connection {
	t.Helper()
	return machineConnection(t, &bmc.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "default"}, Spec: bmc.MachineSpec{Connection: c}})
}
