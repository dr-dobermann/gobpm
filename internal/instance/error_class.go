package instance

import (
	"slices"

	"github.com/dr-dobermann/gobpm/pkg/errs"
)

// HasClass reports whether err or an error that it wraps has the class. errors.As finds
// only the outermost ApplicationError, and the layers of the engine wrap one in another.
func HasClass(err error, class string) bool {
	if ae, ok := err.(*errs.ApplicationError); ok && ae.HasClass(class) {
		return true
	}

	switch e := err.(type) {
	case interface{ Unwrap() error }:
		return HasClass(e.Unwrap(), class)

	case interface{ Unwrap() []error }:
		return slices.ContainsFunc(e.Unwrap(), func(err error) bool {
			return HasClass(err, class)
		})
	}

	return false
}
