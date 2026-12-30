package crd

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	v1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	k8syaml "sigs.k8s.io/yaml"
)

func decodeCRD(t *testing.T, raw []byte) *v1.CustomResourceDefinition {
	t.Helper()
	crd := &v1.CustomResourceDefinition{}
	if err := k8syaml.UnmarshalStrict(raw, crd); err != nil {
		t.Fatalf("failed to decode CRD: %v", err)
	}
	return crd
}

func TestMerge(t *testing.T) {
	merged, err := Merge(TinkerbellDefaults, TinkerbellV1Alpha2)
	if err != nil {
		t.Fatalf("failed to merge the CRDs: %v", err)
	}

	want := []string{
		"hardware.tinkerbell.org",
		"jobs.bmc.tinkerbell.org",
		"machines.bmc.tinkerbell.org",
		"policies.tinkerbell.org",
		"tasks.bmc.tinkerbell.org",
		"tasks.tinkerbell.org",
		"templates.tinkerbell.org",
		"workflowrulesets.tinkerbell.org",
		"workflows.tinkerbell.org",
	}
	if diff := cmp.Diff(want, slices.Sorted(maps.Keys(merged))); diff != "" {
		t.Fatalf("merged CRDs (-want +got):\n%s", diff)
	}

	for name, raw := range merged {
		t.Run(name, func(t *testing.T) {
			old, inOld := TinkerbellDefaults[name]
			cur, inNew := TinkerbellV1Alpha2[name]
			switch {
			case inOld && !inNew:
				if string(raw) != string(old) {
					t.Error("a CRD of v1alpha1 alone was changed")
				}
			case inNew && !inOld:
				if string(raw) != string(cur) {
					t.Error("a CRD of v1alpha2 alone was changed")
				}
			default:
				got := decodeCRD(t, raw)
				v1alpha1, v1alpha2 := decodeCRD(t, old), decodeCRD(t, cur)

				// Each version is the one of its own CRD, and only the newest is stored.
				v1alpha1.Spec.Versions[0].Storage = false
				wantVersions := []v1.CustomResourceDefinitionVersion{v1alpha1.Spec.Versions[0], v1alpha2.Spec.Versions[0]}
				if diff := cmp.Diff(wantVersions, got.Spec.Versions); diff != "" {
					t.Errorf("versions (-want +got):\n%s", diff)
				}
				// Everything else is the CRD of the newest version.
				got.Spec.Versions = v1alpha2.Spec.Versions
				if diff := cmp.Diff(v1alpha2, got); diff != "" {
					t.Errorf("CRD apart from its versions (-want +got):\n%s", diff)
				}
			}
		})
	}

	t.Run("in any order", func(t *testing.T) {
		reversed, err := Merge(TinkerbellV1Alpha2, TinkerbellDefaults)
		if err != nil {
			t.Fatalf("failed to merge the CRDs: %v", err)
		}
		for name, raw := range merged {
			if string(raw) != string(reversed[name]) {
				t.Errorf("CRD %s depends on the order of the sets", name)
			}
		}
	})
}

func TestMergeRejects(t *testing.T) {
	const name = "hardware.tinkerbell.org"
	edit := func(raw []byte, old, replacement string) []byte {
		t.Helper()
		if !strings.Contains(string(raw), old) {
			t.Fatalf("the CRD has no %q to replace", old)
		}
		return []byte(strings.Replace(string(raw), old, replacement, 1))
	}
	v1alpha1, v1alpha2 := TinkerbellDefaults[name], TinkerbellV1Alpha2[name]

	tests := map[string]struct {
		other   []byte
		wantErr string
	}{
		"a version defined twice": {
			other:   v1alpha2,
			wantErr: "version v1alpha2 is defined more than once",
		},
		"another scope": {
			other:   edit(v1alpha1, "scope: Namespaced", "scope: Cluster"),
			wantErr: "spec.scope of version v1alpha1 differs from version v1alpha2",
		},
		"another kind": {
			other:   edit(v1alpha1, "kind: Hardware", "kind: Machine"),
			wantErr: "spec.names of version v1alpha1 differs from version v1alpha2",
		},
		"another group": {
			other:   edit(v1alpha1, "group: tinkerbell.org", "group: example.org"),
			wantErr: "spec.group of version v1alpha1 differs from version v1alpha2",
		},
		"no versions": {
			other:   []byte("spec: {}"),
			wantErr: "spec.versions is empty",
		},
		"invalid YAML": {
			other:   []byte("\t"),
			wantErr: "failed to decode YAML",
		},
	}
	for desc, tt := range tests {
		t.Run(desc, func(t *testing.T) {
			_, err := Merge(map[string][]byte{name: tt.other}, map[string][]byte{name: v1alpha2})
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %q, want one naming %s and %q", err, name, tt.wantErr)
			}
		})
	}
}
