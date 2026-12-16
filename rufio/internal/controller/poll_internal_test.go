package controller

import (
	"testing"
	"time"

	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
)

func TestNewBMCPollerDefaults(t *testing.T) {
	p := newBMCPoller(nil, events.NewFakeRecorder(1), nil, 0, 0, true)
	if p.powerCheckInterval != machineRequeueInterval || p.inventoryRefreshInterval != defaultInventoryRefreshInterval {
		t.Fatalf("intervals = %v, %v; want the defaults", p.powerCheckInterval, p.inventoryRefreshInterval)
	}
	p = newBMCPoller(nil, events.NewFakeRecorder(1), nil, time.Second, time.Hour, true)
	if p.powerCheckInterval != time.Second || p.inventoryRefreshInterval != time.Hour {
		t.Fatalf("intervals = %v, %v; want those given", p.powerCheckInterval, p.inventoryRefreshInterval)
	}
}

func TestBMCPollerInventoryDue(t *testing.T) {
	never := &v1alpha2.Hardware{ObjectMeta: metav1.ObjectMeta{Name: "hw", Namespace: "ns"}}
	optedOut := never.DeepCopy()
	optedOut.Annotations = map[string]string{disableOutOfBandInventoryAnnotation: trueString}
	fresh := never.DeepCopy()
	fresh.Status.Attributes = &v1alpha2.HardwareAttributes{OutOfBand: &v1alpha2.Attributes{LastUpdated: &metav1.Time{Time: time.Now()}}}

	tests := map[string]struct {
		enabled bool
		hw      *v1alpha2.Hardware
		want    bool
	}{
		"never collected":       {true, never, true},
		"collection off":        {false, never, false},
		"hardware opted out":    {true, optedOut, false},
		"collected just now":    {true, fresh, false},
		"off beats never taken": {false, optedOut, false},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			p := newBMCPoller(nil, events.NewFakeRecorder(1), nil, 0, time.Hour, tt.enabled)
			if got := p.inventoryDue(tt.hw, tt.hw); got != tt.want {
				t.Fatalf("inventoryDue = %v, want %v", got, tt.want)
			}
		})
	}
}
