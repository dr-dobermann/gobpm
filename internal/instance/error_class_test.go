package instance

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/errs"
)

func TestHasClass(t *testing.T) {
	inner := errs.New(errs.M("inner"), errs.C(errorClass, "WANTED"))
	outer := errs.New(errs.M("outer"), errs.C(errorClass, "OTHER"),
		errs.E(fmt.Errorf("between: %w", inner)))

	for name, c := range map[string]struct {
		err  error
		want bool
	}{
		"nothing":           {nil, false},
		"a plain error":     {errors.New("x"), false},
		"the error itself":  {inner, true},
		"a wrapped one":     {fmt.Errorf("around: %w", outer), true},
		"one of several":    {errors.Join(errors.New("x"), outer), true},
		"a class of nobody": {errs.New(errs.M("m"), errs.C("OTHER")), false},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, c.want, HasClass(c.err, "WANTED"))
		})
	}
}
