package flag

import (
	"net/netip"
	"slices"
	"testing"

	"github.com/peterbourgon/ff/v4"
)

func TestRegisterGlobalBindAddressEnv(t *testing.T) {
	t.Setenv("TINKERBELL_BIND_ADDRESS_V4", "192.0.2.10")

	cfg := &GlobalConfig{}
	fs := ff.NewFlagSet("test")
	RegisterGlobal(&Set{FlagSet: fs}, cfg)
	cmd := &ff.Command{Name: "test", Flags: fs}

	if err := cmd.Parse(nil, ff.WithEnvVarPrefix(EnvVarPrefix)); err != nil {
		t.Fatal(err)
	}

	if got, want := cfg.BindAddr, netip.MustParseAddr("192.0.2.10"); got != want {
		t.Errorf("BindAddr = %v, want %v", got, want)
	}
}

func TestRegisterGlobalReferenceRules(t *testing.T) {
	const allow = `{"reference":{"resource":["configmaps"]}}`
	const deny = `{"reference":{"resource":["secrets"]}}`
	t.Setenv("TINKERBELL_BACKEND_KUBE_HARDWARE_REFERENCE_DENY_LIST_RULES", deny)

	cfg := &GlobalConfig{}
	fs := ff.NewFlagSet("test")
	RegisterGlobal(&Set{FlagSet: fs}, cfg)
	cmd := &ff.Command{Name: "test", Flags: fs}
	if err := cmd.Parse([]string{"--backend-kube-hardware-reference-allow-list-rules=" + allow}, ff.WithEnvVarPrefix(EnvVarPrefix)); err != nil {
		t.Fatal(err)
	}
	if got := cfg.BackendKubeOptions.HardwareReferenceAllowListRules; len(got) != 1 || got[0] != allow {
		t.Errorf("allow rules = %v, want %s", got, allow)
	}
	if got := cfg.BackendKubeOptions.HardwareReferenceDenyListRules; len(got) != 1 || got[0] != deny {
		t.Errorf("deny rules = %v, want %s", got, deny)
	}
}

// RegisterFamily hands each address flag the family its name declares, so a
// value from the wrong family is rejected at parse time rather than producing a
// listener for the other family.
func TestRegisterGlobalRejectsWrongFamily(t *testing.T) {
	for name, tt := range map[string]struct{ env, value string }{
		"IPv6 in the v4 flag": {"TINKERBELL_BIND_ADDRESS_V4", "::"},
		"IPv4 in the v6 flag": {"TINKERBELL_BIND_ADDRESS_V6", "0.0.0.0"},
		"IPv4 in public v6":   {"TINKERBELL_PUBLIC_IP_V6", "192.0.2.10"},
		"4-in-6 in public v6": {"TINKERBELL_PUBLIC_IP_V6", "::ffff:192.0.2.10"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(tt.env, tt.value)

			fs := ff.NewFlagSet("test")
			RegisterGlobal(&Set{FlagSet: fs}, &GlobalConfig{})
			cmd := &ff.Command{Name: "test", Flags: fs}

			if err := cmd.Parse(nil, ff.WithEnvVarPrefix(EnvVarPrefix)); err == nil {
				t.Fatalf("%s=%s: got nil error, want a family mismatch", tt.env, tt.value)
			}
		})
	}
}

func TestRegisterGlobalPublicIPv6Env(t *testing.T) {
	t.Setenv("TINKERBELL_PUBLIC_IP_V6", "2001:db8::15")

	cfg := &GlobalConfig{}
	fs := ff.NewFlagSet("test")
	RegisterGlobal(&Set{FlagSet: fs}, cfg)
	cmd := &ff.Command{Name: "test", Flags: fs}

	if err := cmd.Parse(nil, ff.WithEnvVarPrefix(EnvVarPrefix)); err != nil {
		t.Fatal(err)
	}

	if got, want := cfg.PublicIPv6, netip.MustParseAddr("2001:db8::15"); got != want {
		t.Errorf("PublicIPv6 = %v, want %v", got, want)
	}
}

func TestRegisterGlobalBackendKubeNamespaces(t *testing.T) {
	tests := map[string]struct {
		args    []string
		env     string
		want    []string
		wantErr bool
	}{
		"unset":                {},
		"one":                  {args: []string{"--backend-kube-namespace=tink"}, want: []string{"tink"}},
		"repeated":             {args: []string{"--backend-kube-namespace=tink-a", "--backend-kube-namespace=tink-b"}, want: []string{"tink-a", "tink-b"}},
		"comma-separated":      {args: []string{"--backend-kube-namespace=tink-a, tink-b,"}, want: []string{"tink-a", "tink-b"}},
		"repeated and deduped": {args: []string{"--backend-kube-namespace=tink-a,tink-b", "--backend-kube-namespace=tink-a"}, want: []string{"tink-a", "tink-b"}},
		"env var":              {env: "tink-a,tink-b", want: []string{"tink-a", "tink-b"}},
		"empty env var":        {env: ""},
		"invalid":              {args: []string{"--backend-kube-namespace=Tink_A"}, wantErr: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TINKERBELL_BACKEND_KUBE_NAMESPACE", tt.env)
			cfg := &GlobalConfig{}
			fs := ff.NewFlagSet("test")
			RegisterGlobal(&Set{FlagSet: fs}, cfg)
			cmd := &ff.Command{Name: "test", Flags: fs}

			err := cmd.Parse(tt.args, ff.WithEnvVarPrefix(EnvVarPrefix))
			if (err != nil) != tt.wantErr {
				t.Fatalf("Parse() error = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr && !slices.Equal(cfg.BackendKubeNamespaces, tt.want) {
				t.Errorf("BackendKubeNamespaces = %q, want %q", cfg.BackendKubeNamespaces, tt.want)
			}
		})
	}
}

func TestRegisterGlobalEnableSharedManager(t *testing.T) {
	tests := map[string]struct {
		env  string
		args []string
		want bool
	}{
		"the default":  {want: true},
		"flag":         {args: []string{"--enable-shared-manager=false"}},
		"env":          {env: "false"},
		"env, enabled": {env: "true", want: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if tt.env != "" {
				t.Setenv("TINKERBELL_ENABLE_SHARED_MANAGER", tt.env)
			}
			// The command starts from a manager that is shared.
			cfg := &GlobalConfig{EnableSharedManager: true}
			fs := ff.NewFlagSet("test")
			RegisterGlobal(&Set{FlagSet: fs}, cfg)
			cmd := &ff.Command{Name: "test", Flags: fs}

			if err := cmd.Parse(tt.args, ff.WithEnvVarPrefix(EnvVarPrefix)); err != nil {
				t.Fatalf("Parse() error = %v", err)
			}
			if cfg.EnableSharedManager != tt.want {
				t.Errorf("EnableSharedManager = %v, want %v", cfg.EnableSharedManager, tt.want)
			}
		})
	}
}

func TestRegisterGlobalEnableV1alpha1Cleanup(t *testing.T) {
	tests := map[string]struct {
		env  string
		args []string
		want bool
	}{
		"the default":  {want: true},
		"flag":         {args: []string{"--enable-v1alpha1-cleanup=false"}},
		"env":          {env: "false"},
		"env, enabled": {env: "true", want: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if tt.env != "" {
				t.Setenv("TINKERBELL_ENABLE_V1ALPHA1_CLEANUP", tt.env)
			}
			// The command starts with the cleanup enabled.
			cfg := &GlobalConfig{EnableV1alpha1Cleanup: true}
			fs := ff.NewFlagSet("test")
			RegisterGlobal(&Set{FlagSet: fs}, cfg)
			cmd := &ff.Command{Name: "test", Flags: fs}

			if err := cmd.Parse(tt.args, ff.WithEnvVarPrefix(EnvVarPrefix)); err != nil {
				t.Fatalf("Parse() error = %v", err)
			}
			if cfg.EnableV1alpha1Cleanup != tt.want {
				t.Errorf("EnableV1alpha1Cleanup = %v, want %v", cfg.EnableV1alpha1Cleanup, tt.want)
			}
		})
	}
}
