package crd

import (
	"errors"
	"fmt"
	"reflect"
	"slices"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/version"
	sigsyaml "sigs.k8s.io/yaml"
)

// Merge returns the CRDs of all sets, by name. A set holds the CRDs of one API version, as
// controller-gen generates them into bases/<version>: each serves and stores that version alone.
//
// A CRD that only one set has is returned as it is. A CRD that several sets have is returned
// once: it is the CRD of the newest version, serving the versions of all of them, oldest first,
// and storing the newest. Its versions have different schemas, so the API server needs a
// conversion webhook to serve it, which whoever installs it has to set in spec.conversion.
//
// The CRDs of one name must agree on what a CRD has once for all its versions: the group, the
// names and the scope.
func Merge(sets ...map[string][]byte) (map[string][]byte, error) {
	byName := map[string][][]byte{}
	for _, set := range sets {
		for name, raw := range set {
			byName[name] = append(byName[name], raw)
		}
	}

	out := make(map[string][]byte, len(byName))
	for name, raws := range byName {
		if len(raws) == 1 {
			out[name] = raws[0]
			continue
		}
		merged, err := mergeVersions(raws)
		if err != nil {
			return nil, fmt.Errorf("CRD %s: %w", name, err)
		}
		out[name] = merged
	}

	return out, nil
}

// crdVersion is one entry of a CRD's spec.versions and the CRD it comes from.
type crdVersion struct {
	name  string
	entry map[string]any
	crd   map[string]any
}

// mergeVersions returns the CRD of the newest version in raws with the versions of all of them.
func mergeVersions(raws [][]byte) ([]byte, error) {
	var all []crdVersion
	for _, raw := range raws {
		crd := map[string]any{}
		if err := sigsyaml.Unmarshal(raw, &crd); err != nil {
			return nil, fmt.Errorf("failed to decode YAML: %w", err)
		}
		versions, _, err := unstructured.NestedSlice(crd, "spec", "versions")
		if err != nil {
			return nil, fmt.Errorf("spec.versions: %w", err)
		}
		if len(versions) == 0 {
			return nil, errors.New("spec.versions is empty")
		}
		for _, v := range versions {
			entry, _ := v.(map[string]any)
			name, _, _ := unstructured.NestedString(entry, "name")
			if name == "" {
				return nil, errors.New("spec.versions has an entry without a name")
			}
			if slices.ContainsFunc(all, func(o crdVersion) bool { return o.name == name }) {
				return nil, fmt.Errorf("version %s is defined more than once", name)
			}
			all = append(all, crdVersion{name: name, entry: entry, crd: crd})
		}
	}

	// Oldest first: the last one is the newest, which is stored.
	slices.SortFunc(all, func(a, b crdVersion) int {
		return version.CompareKubeAwareVersionStrings(a.name, b.name)
	})
	newest := all[len(all)-1]

	versions := make([]any, 0, len(all))
	for _, v := range all {
		for _, field := range []string{"group", "names", "scope"} {
			got, _, _ := unstructured.NestedFieldNoCopy(v.crd, "spec", field)
			want, _, _ := unstructured.NestedFieldNoCopy(newest.crd, "spec", field)
			if !reflect.DeepEqual(got, want) {
				return nil, fmt.Errorf("spec.%s of version %s differs from version %s", field, v.name, newest.name)
			}
		}
		v.entry["storage"] = v.name == newest.name
		versions = append(versions, v.entry)
	}
	if err := unstructured.SetNestedSlice(newest.crd, versions, "spec", "versions"); err != nil {
		return nil, fmt.Errorf("spec.versions: %w", err)
	}

	merged, err := sigsyaml.Marshal(newest.crd)
	if err != nil {
		return nil, fmt.Errorf("failed to encode YAML: %w", err)
	}

	return merged, nil
}

// storageVersionOnly removes the versions of a CRD that are not stored. Serving them takes a
// conversion webhook, and Migrate knows of none to point the API server at: the Helm chart
// does that for the CRDs it installs.
func storageVersionOnly(obj *unstructured.Unstructured) error {
	versions, _, err := unstructured.NestedSlice(obj.Object, "spec", "versions")
	if err != nil {
		return fmt.Errorf("spec.versions: %w", err)
	}
	versions = slices.DeleteFunc(versions, func(v any) bool {
		entry, _ := v.(map[string]any)
		stored, _, _ := unstructured.NestedBool(entry, "storage")
		return !stored
	})

	return unstructured.SetNestedSlice(obj.Object, versions, "spec", "versions")
}
