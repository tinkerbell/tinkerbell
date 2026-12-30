package kube

import (
	"context"
	"fmt"

	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"

	"github.com/tinkerbell/tinkerbell/api/conversion"
	"github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	bmcv1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"github.com/tinkerbell/tinkerbell/pkg/data"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	defaultIPMIPort        = 623
	defaultIPMICipherSuite = "17"
)

// FilterBMCMachine returns the BMC connection of the Hardware matching
// opts, see BMCConnection, with the credentials read from their Secret (in the
// Hardware's namespace), and the SSH keys that may log in to its serial console:
// spec.bmc.serialConsole.authorizedKeys, else the v1alpha1
// metadata.instance.ssh_keys of Hardware created through v1alpha1.
//
// The IPMI port and cipher suite come from the connection's ipmiTool provider
// options, as they did from the bmc Machine. The connection has no port of its
// own: the top-level port of a bmc Machine was never read and is not
// translated, so the IPMI port is the ipmiTool provider's, default 623.
func (b *Backend) FilterBMCMachine(ctx context.Context, opts data.HardwareFilter) (*data.BMCMachine, error) {
	tracer := otel.Tracer(tracerName)
	ctx, span := tracer.Start(ctx, "backend.kube.FilterBMCMachine")
	defer span.End()

	hw, err := b.RenderedReader().FilterHardware(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to filter hardware: %w", err)
	}
	response := &data.BMCMachine{SSHPublicKeys: serialConsoleKeys(hw)}

	conn, err := b.BMCConnection(ctx, hw)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}

	response.Host = conn.Host
	if conn.ProviderOptions != nil && conn.ProviderOptions.IPMITool != nil {
		response.Port = int(ternary(conn.ProviderOptions.IPMITool.Port == 0, defaultIPMIPort, conn.ProviderOptions.IPMITool.Port))
		response.CipherSuite = ternary(conn.ProviderOptions.IPMITool.CipherSuite == "", defaultIPMICipherSuite, conn.ProviderOptions.IPMITool.CipherSuite)
	}

	if conn.CredentialsSecretRef == nil {
		err := fmt.Errorf("hardware %s/%s has no BMC credentials: the connection has no credentialsSecretRef", hw.Namespace, hw.Name)
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}
	ref := conn.CredentialsSecretRef
	username, password, err := b.readCredentialsSecret(ctx, ref.Name, hw.Namespace, ref.UsernameKey, ref.PasswordKey)
	if err != nil {
		return nil, err
	}
	response.User = username
	response.Pass = password

	return response, nil
}

// serialConsoleKeys returns the public keys that may log in to the serial
// console of hw: spec.bmc.serialConsole.authorizedKeys, and the v1alpha1
// metadata.instance.ssh_keys of Hardware created through v1alpha1 when the
// serial console has none.
func serialConsoleKeys(hw *v1alpha2.Hardware) []string {
	if hw.Spec.BMC != nil && hw.Spec.BMC.SerialConsole != nil && len(hw.Spec.BMC.SerialConsole.AuthorizedKeys) > 0 {
		return hw.Spec.BMC.SerialConsole.AuthorizedKeys
	}
	if old, err := conversion.V1Alpha1View(hw); err == nil && old.Spec.Metadata != nil && old.Spec.Metadata.Instance != nil {
		return old.Spec.Metadata.Instance.SSHKeys
	}
	return nil
}

// BMCConnection returns the BMC connection of hw: spec.bmc (its host is set),
// else the connection of the deprecated bmc Machine named by the v1alpha1 bmcRef
// of Hardware created through v1alpha1 (HardwareBMCRef of the v1alpha1 API package). Like the
// bmcRef, that Machine is in the Hardware's namespace.
func (b *Backend) BMCConnection(ctx context.Context, hw *v1alpha2.Hardware) (*bmcv1alpha2.Connection, error) {
	if hw.Spec.BMC != nil && hw.Spec.BMC.Host != "" {
		return hw.Spec.BMC.Connection.DeepCopy(), nil
	}

	ref := v1alpha1.HardwareBMCRef(hw)
	if ref == nil || ref.Name == "" {
		return nil, fmt.Errorf("hardware %s/%s has no BMC connection: spec.bmc is not set and it does not reference a bmc Machine", hw.Namespace, hw.Name)
	}
	machine, err := b.filterMachine(ctx, hw.Namespace, ref.Name)
	if meta.IsNoMatchError(err) {
		return nil, fmt.Errorf("hardware %s/%s has no BMC connection: spec.bmc is not set and bmc Machines are no longer served", hw.Namespace, hw.Name)
	}
	if err != nil {
		return nil, err
	}
	// A Secret reference without a namespace refers to a Secret in the
	// Machine's namespace. Hardware's own spec.bmc.connection always names one.
	translated := &v1alpha2.HardwareBMC{}
	if err := bmc.Convert_v1alpha1_Machine_To_v1alpha2_HardwareBMC(machine, translated, nil); err != nil {
		return nil, fmt.Errorf("bmc machine %s/%s: %w", machine.Namespace, machine.Name, err)
	}

	return &translated.Connection, nil
}

// filterMachine looks up a single deprecated bmc.Machine object by namespace and
// name, for Hardware created through v1alpha1 that names one in its bmcRef.
// Exactly one result is expected; zero returns a not-found error and multiple returns a multiple-found error.
func (b *Backend) filterMachine(ctx context.Context, namespace, name string) (*bmc.Machine, error) {
	tracer := otel.Tracer(tracerName)
	ctx, span := tracer.Start(ctx, "backend.kube.filterMachine")
	defer span.End()

	if name == "" {
		return nil, fmt.Errorf("BMC Machine name is required")
	}

	bmcList := &bmc.MachineList{}
	if err := b.cluster.GetClient().List(ctx, bmcList, client.InNamespace(namespace), &client.MatchingFields{NameIndex: name}); err != nil {
		return nil, fmt.Errorf("failed listing bmc machine for (%v/%v): %w", namespace, name, err)
	}

	if len(bmcList.Items) == 0 {
		err := fmt.Errorf("bmc machine not found: %s/%s", namespace, name)
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}

	if len(bmcList.Items) > 1 {
		err := fmt.Errorf("got %d bmc machine objects for name: %s, expected only 1", len(bmcList.Items), name)
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}

	return &bmcList.Items[0], nil
}

// ReadAuthSecret looks up a Secret by name and namespace using a direct Get.
// It expects the Secret to contain "username" and "password" keys in its data.
func (b *Backend) ReadAuthSecret(ctx context.Context, name, namespace string) (string, string, error) {
	return b.readCredentialsSecret(ctx, name, namespace, "", "")
}

// readCredentialsSecret is ReadAuthSecret with the keys that hold the username and the
// password; unset ones are "username" and "password".
func (b *Backend) readCredentialsSecret(ctx context.Context, name, namespace, usernameKey, passwordKey string) (string, string, error) {
	tracer := otel.Tracer(tracerName)
	ctx, span := tracer.Start(ctx, "backend.kube.ReadAuthSecret")
	defer span.End()

	secret := &v1.Secret{}
	if err := b.cluster.GetClient().Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, secret); err != nil {
		span.SetStatus(codes.Error, err.Error())
		return "", "", fmt.Errorf("failed to get secret %s/%s: %w", namespace, name, err)
	}

	usernameKey, passwordKey = ternary(usernameKey == "", "username", usernameKey), ternary(passwordKey == "", "password", passwordKey)
	username, ok := secret.Data[usernameKey]
	if !ok {
		return "", "", fmt.Errorf("%q required in BMC credentials secret %s/%s", usernameKey, namespace, name)
	}

	password, ok := secret.Data[passwordKey]
	if !ok {
		return "", "", fmt.Errorf("%q required in BMC credentials secret %s/%s", passwordKey, namespace, name)
	}

	return string(username), string(password), nil
}
