package noop

import (
	"context"
	"errors"

	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/pkg/data"
)

var errAlways = errors.New("noop backend always returns an error")

type Backend struct{}

func (n Backend) ReadHardware(_ context.Context, _, _ string) (*v1alpha2.Hardware, error) {
	return nil, errAlways
}

func (n Backend) FilterHardware(_ context.Context, _ data.HardwareFilter) (*v1alpha2.Hardware, error) {
	return nil, errAlways
}

func (n Backend) UpdateHardware(_ context.Context, _ *v1alpha2.Hardware, _ data.UpdateOptions) error {
	return errAlways
}
