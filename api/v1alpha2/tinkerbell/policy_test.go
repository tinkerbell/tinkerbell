package tinkerbell_test

import (
	"encoding/json"
	"testing"

	"github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
)

func TestPatternsRoundTripJSON(t *testing.T) {
	tests := map[string]struct {
		in string
		v  any
	}{
		"attributes patterns": {
			in: `{"networkInterfaces":{"ports":{"mac":[{"wildcard":"*"}]}},"gpuDevices":[{"vendor":"acme","count":2,"enabled":true,"optional":null,"escape":"line\nbreak"}]}`,
			v:  &tinkerbell.AttributesPattern{},
		},
		"pattern values": {
			in: `["machine1",123,true,null,"escaped\nvalue",{"prefix":"web-"},{"unknownOperator":["one",2,false]}]`,
			v:  &tinkerbell.FieldPattern{},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if err := json.Unmarshal([]byte(tt.in), tt.v); err != nil {
				t.Fatalf("Unmarshal() error = %v", err)
			}
			out, err := json.Marshal(tt.v)
			if err != nil {
				t.Fatalf("Marshal() error = %v", err)
			}
			if string(out) != tt.in {
				t.Errorf("Marshal() = %s, want %s", out, tt.in)
			}
		})
	}
}
