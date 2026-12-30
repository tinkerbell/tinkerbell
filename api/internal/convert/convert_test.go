package convert

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type stashed struct {
	Name string `json:"name"`
}

func TestStashRoundTrip(t *testing.T) {
	hash, err := HashOf(stashed{Name: "spec"})
	if err != nil {
		t.Fatal(err)
	}
	if other, _ := HashOf(stashed{Name: "other"}); other == hash {
		t.Fatal("different values hash equally")
	}

	src := &metav1.ObjectMeta{Annotations: map[string]string{"keep": "me"}}
	if err := PutStash(src, AnnotationV1Alpha1, NewStash(stashed{Name: "spec"}, hash, stashed{Name: "status"})); err != nil {
		t.Fatal(err)
	}

	dst := &metav1.ObjectMeta{Annotations: map[string]string{AnnotationV1Alpha1: "stale"}}
	var got Stash[stashed, stashed]
	ok, err := TakeStash(src, dst, AnnotationV1Alpha1, &got)
	if err != nil || !ok {
		t.Fatalf("TakeStash() = %v, %v, want a stash", ok, err)
	}
	if got.Spec.Name != "spec" || got.Status.Name != "status" || got.SpecHash != hash {
		t.Errorf("got %+v", got)
	}
	if dst.Annotations != nil {
		t.Errorf("the stash stays on the converted object: %v", dst.Annotations)
	}
	if src.Annotations["keep"] != "me" {
		t.Errorf("PutStash dropped another annotation: %v", src.Annotations)
	}
}

func TestTakeStashIgnoresUnusable(t *testing.T) {
	tests := map[string]struct {
		annotations map[string]string
		wantErr     bool
	}{
		"no stash":         {},
		"without a schema": {annotations: map[string]string{AnnotationV1Alpha2: `{"spec":{"name":"old"}}`}},
		"another schema":   {annotations: map[string]string{AnnotationV1Alpha2: `{"schema":"1","spec":{"name":"old"}}`}},
		"not JSON":         {annotations: map[string]string{AnnotationV1Alpha2: "{"}, wantErr: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			var got Stash[stashed, stashed]
			ok, err := TakeStash(&metav1.ObjectMeta{Annotations: tt.annotations}, &metav1.ObjectMeta{}, AnnotationV1Alpha2, &got)
			if ok || (err != nil) != tt.wantErr {
				t.Fatalf("TakeStash() = %v, %v", ok, err)
			}
			if got.Spec.Name != "" {
				t.Errorf("decoded an unusable stash: %+v", got)
			}
		})
	}
}
