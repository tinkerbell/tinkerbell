package controller

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"

	"github.com/bmc-toolbox/bmclib/v2/providers/rpc"
	"github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// resolveCredentials returns what a ClientFunc needs to open a session to the BMC of conn, which
// belongs to an object in namespace: the username and password from its credentials Secret or, for
// the RPC provider, which needs no credentials, its HMAC secrets; and the CA bundle of tls. They
// are all read in namespace: a v1alpha2 connection cannot refer to anything in another.
func resolveCredentials(ctx context.Context, c client.Client, namespace string, conn *bmc.Connection) (Credentials, error) {
	var creds Credentials

	if ref := conn.TLS; ref != nil && ref.CABundleConfigMapRef != nil {
		bundle, err := resolveCABundle(ctx, c, namespace, *ref.CABundleConfigMapRef)
		if err != nil {
			return Credentials{}, err
		}
		creds.CABundle = bundle
	}

	if po := conn.ProviderOptions; po != nil && po.RPC != nil {
		if po.RPC.HMAC != nil && len(po.RPC.HMAC.SecretRefs) > 0 {
			se, err := retrieveHMACSecrets(ctx, c, namespace, po.RPC.HMAC.SecretRefs)
			if err != nil {
				return Credentials{}, fmt.Errorf("unable to get hmac secrets: %w", err)
			}
			creds.RPCSecrets = se
		}
		return creds, nil
	}

	var err error
	creds.Username, creds.Password, err = resolveAuthSecretRef(ctx, c, namespace, conn.CredentialsSecretRef)
	if err != nil {
		return Credentials{}, err
	}

	return creds, nil
}

// resolveAuthSecretRef reads the Secret ref names, in namespace, and returns the username and password
// in the keys the reference names, or "username" and "password".
func resolveAuthSecretRef(ctx context.Context, c client.Client, namespace string, ref *bmc.CredentialsSecretReference) (string, string, error) {
	if ref == nil {
		return "", "", errors.New("the connection has no credentialsSecretRef")
	}
	secret := &v1.Secret{}
	key := types.NamespacedName{Namespace: namespace, Name: ref.Name}

	if err := c.Get(ctx, key, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return "", "", fmt.Errorf("secret %s not found: %w", key, err)
		}

		return "", "", fmt.Errorf("failed to retrieve secret %s : %w", key, err)
	}

	usernameKey, passwordKey := ref.UsernameKey, ref.PasswordKey
	if usernameKey == "" {
		usernameKey = "username"
	}
	if passwordKey == "" {
		passwordKey = "password"
	}

	username, ok := secret.Data[usernameKey]
	if !ok {
		return "", "", fmt.Errorf("%q required in secret %s", usernameKey, key)
	}

	password, ok := secret.Data[passwordKey]
	if !ok {
		return "", "", fmt.Errorf("%q required in secret %s", passwordKey, key)
	}

	return string(username), string(password), nil
}

func retrieveHMACSecrets(ctx context.Context, c client.Client, namespace string, hmacSecrets bmc.HMACSecretRefs) (map[rpc.Algorithm][]string, error) {
	sec := map[rpc.Algorithm][]string{}
	for k, v := range hmacSecrets {
		for _, s := range v {
			secret := &v1.Secret{}
			key := types.NamespacedName{Namespace: namespace, Name: s.Name}

			if err := c.Get(ctx, key, secret); err != nil {
				if apierrors.IsNotFound(err) {
					return nil, fmt.Errorf("secret %s not found: %w", key, err)
				}

				return nil, fmt.Errorf("failed to retrieve secret %s : %w", key, err)
			}

			sec[rpc.Algorithm(k)] = append(sec[rpc.Algorithm(k)], string(secret.Data[s.Key]))
		}
	}

	return sec, nil
}

// resolveCABundle returns the PEM-encoded certificates stored at ref in the ConfigMap in namespace.
// It fails if the ConfigMap or key is missing, or the value holds no PEM certificate, so a bad
// reference is retried rather than silently verifying against nothing.
func resolveCABundle(ctx context.Context, c client.Client, namespace string, ref bmc.ConfigMapKeyReference) ([]byte, error) {
	cm := &v1.ConfigMap{}
	key := types.NamespacedName{Namespace: namespace, Name: ref.Name}

	if err := c.Get(ctx, key, cm); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("configmap %s not found: %w", key, err)
		}

		return nil, fmt.Errorf("failed to retrieve configmap %s: %w", key, err)
	}

	value, ok := cm.Data[ref.Key]
	if !ok {
		return nil, fmt.Errorf("key %q not found in the data of configmap %s", ref.Key, key)
	}
	if !x509.NewCertPool().AppendCertsFromPEM([]byte(value)) {
		return nil, fmt.Errorf("key %q of configmap %s holds no PEM-encoded certificate", ref.Key, key)
	}

	return []byte(value), nil
}

// resolveCertificatePEM returns the PEM-encoded certificate stored at ref in the ConfigMap in
// namespace. It fails if the ConfigMap or key is missing, or the value isn't a PEM-encoded X.509
// certificate, so a bad reference is caught before anything is sent to a BMC.
func resolveCertificatePEM(ctx context.Context, c client.Client, namespace string, ref bmc.ConfigMapKeyReference) (string, error) {
	cm := &v1.ConfigMap{}
	key := types.NamespacedName{Namespace: namespace, Name: ref.Name}

	if err := c.Get(ctx, key, cm); err != nil {
		if apierrors.IsNotFound(err) {
			return "", fmt.Errorf("configmap %s not found: %w", key, err)
		}

		return "", fmt.Errorf("failed to retrieve configmap %s: %w", key, err)
	}

	value, ok := cm.Data[ref.Key]
	if !ok {
		return "", fmt.Errorf("key %q not found in the data of configmap %s", ref.Key, key)
	}

	block, _ := pem.Decode([]byte(value))
	if block == nil || block.Type != "CERTIFICATE" {
		return "", fmt.Errorf("key %q of configmap %s does not hold a PEM-encoded certificate", ref.Key, key)
	}
	if _, err := x509.ParseCertificate(block.Bytes); err != nil {
		return "", fmt.Errorf("key %q of configmap %s does not hold a valid certificate: %w", ref.Key, key, err)
	}

	return value, nil
}
