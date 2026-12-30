package convert

import (
	"errors"
	"fmt"
)

// NotConvertibleError explains why something v1alpha1 has no v1alpha2 form.
type NotConvertibleError struct{ Reason string }

func (e NotConvertibleError) Error() string { return "cannot be converted: " + e.Reason }

// NotConvertible returns a NotConvertibleError with a formatted reason.
func NotConvertible(format string, args ...any) error {
	return NotConvertibleError{Reason: fmt.Sprintf(format, args...)}
}

// IsNotConvertible reports whether err is a NotConvertibleError.
func IsNotConvertible(err error) bool {
	var nc NotConvertibleError
	return errors.As(err, &nc)
}
