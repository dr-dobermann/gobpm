package options

import "github.com/dr-dobermann/gobpm/pkg/errs"

const errorClass = "OPTIONS_ERRORS"

// Configurator interface defines objects that can be configured and validated.
type Configurator interface {
	Validate() error
}

// Option is a compile-time marker for model configuration options. Options are
// applied by each constructor's type-switch calling the option's concrete func
// directly — there is no generic Apply. A new option type adds the marker method
// (func (X) Option() {}) and IsNil alongside its underlying func; a new
// constructor calls CheckNil on its options first and dispatches by direct func
// call, never via an Apply(Configurator) round trip.
type Option interface {
	Option()

	// IsNil reports whether the option holds nothing to apply, as a typed
	// nil func does.
	IsNil() bool
}

// CheckNil refuses the first of opts that is nil, either as an interface or as
// the value it holds. fn names the function the options were given to; the
// error names it and the position of the option, counted from zero. An empty
// fn is refused too.
func CheckNil(fn string, opts ...Option) error {
	if fn == "" {
		return errs.New(
			errs.M("options.CheckNil: fn, the name of the checked function, "+
				"is empty"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	for i, o := range opts {
		// The interface is tested first: a method call on a nil one panics.
		if o == nil || o.IsNil() {
			return errs.New(
				errs.M("%s: option #%d is nil", fn, i),
				errs.C(errorClass, errs.InvalidParameter))
		}
	}

	return nil
}
