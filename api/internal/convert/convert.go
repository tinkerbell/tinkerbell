// Package convert holds what the conversions between API versions share.
//
// The versions do not map one to one, so each conversion records on the object it produces whatever
// that version cannot represent (see Stash). The API server round-trips annotations, so the data comes
// back when the object is converted the other way, and an object that was not changed in between
// converts back exactly as it was.
package convert

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"

	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// StashSchema is the version of the stash JSON. A stash with another schema cannot be decoded into the
// current types, so it is ignored (never restored) and the object converts from its own fields alone.
// Conversions write the current schema.
const StashSchema = "2"

const (
	// AnnotationV1Alpha1 is set on v1alpha2 objects converted from v1alpha1. It holds
	// the v1alpha1 data the object was converted from, so that it converts back to
	// the same v1alpha1 object.
	AnnotationV1Alpha1 = "conversion.tinkerbell.org/v1alpha1"

	// AnnotationV1Alpha2 is set on v1alpha1 objects converted from v1alpha2. It holds
	// the v1alpha2 data the object was converted from.
	AnnotationV1Alpha2 = "conversion.tinkerbell.org/v1alpha2"
)

// Stash is the data one version keeps in an annotation on the other version.
//
// Spec is the spec of the version that was converted from, minus large fields
// that convert without loss (they are copied back from the converted object).
// SpecHash is the hash of the spec the conversion produced: when the object is
// converted back and its spec still has that hash, it was not changed in the
// other version and Spec is returned as it was. Otherwise the conversion maps
// field by field and only restores from Spec what the other version cannot
// represent. Status holds status data the other version cannot represent; it
// is always restored, because only Tinkerbell writes status.
//
// Schema is StashSchema; TakeStash ignores stashes with another one.
type Stash[Spec, Status any] struct {
	Schema   string `json:"schema"`
	Spec     Spec   `json:"spec"`
	SpecHash string `json:"specHash"`
	Status   Status `json:"status"`
}

// NewStash returns a Stash of the current schema.
func NewStash[Spec, Status any](spec Spec, specHash string, status Status) Stash[Spec, Status] {
	return Stash[Spec, Status]{Schema: StashSchema, Spec: spec, SpecHash: specHash, Status: status}
}

// HashOf returns a stable hash of v's JSON encoding. encoding/json sorts map
// keys, so equal values hash equally.
func HashOf(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("hashing for conversion: %w", err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// PutStash records s in obj's annotation key.
func PutStash(obj metav1.Object, key string, s any) error {
	b, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("encoding conversion data: %w", err)
	}
	ann := maps.Clone(obj.GetAnnotations())
	if ann == nil {
		ann = map[string]string{}
	}
	ann[key] = string(b)
	obj.SetAnnotations(ann)
	return nil
}

// TakeStash decodes the annotation key of src into into and removes the
// annotation from dst. It reports whether a usable Stash was present: one
// without the current schema is not decoded and counts as absent.
func TakeStash(src, dst metav1.Object, key string, into any) (bool, error) {
	DropAnnotation(dst, key)
	v, ok := src.GetAnnotations()[key]
	if !ok {
		return false, nil
	}
	var head struct {
		Schema string `json:"schema"`
	}
	if err := json.Unmarshal([]byte(v), &head); err != nil {
		return false, fmt.Errorf("decoding conversion data in annotation %s: %w", key, err)
	}
	if head.Schema != StashSchema {
		return false, nil
	}
	if err := json.Unmarshal([]byte(v), into); err != nil {
		return false, fmt.Errorf("decoding conversion data in annotation %s: %w", key, err)
	}
	return true, nil
}

func DropAnnotation(obj metav1.Object, key string) {
	ann := obj.GetAnnotations()
	if _, ok := ann[key]; !ok {
		return
	}
	ann = maps.Clone(ann)
	delete(ann, key)
	if len(ann) == 0 {
		ann = nil
	}
	obj.SetAnnotations(ann)
}

// JSONCopy converts between two types with the same JSON encoding.
func JSONCopy(src, dst any) error {
	b, err := json.Marshal(src)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, dst)
}

func Ptr[T any](v T) *T { return &v }

func Deref[T any](p *T) T {
	if p == nil {
		var zero T
		return zero
	}
	return *p
}

// CopyPtr returns a pointer to a copy of what p points to, or nil.
func CopyPtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// OrDefault returns s, or def when s is empty.
func OrDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// IsNoopBoot reports whether a boot changes nothing: the marker a Workflow created through v1alpha1
// without boot options carries, because a v1alpha2 task needs a taskRef or a boot.
func IsNoopBoot(b v1alpha2.Boot) bool {
	return b.Method == "" && b.ISOBoot == nil && b.CustomBoot == nil &&
		(b.NetbootPolicy == "" || b.NetbootPolicy == v1alpha2.NetbootPolicyUnchanged)
}
