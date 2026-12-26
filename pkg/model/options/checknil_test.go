package options_test

import (
	"testing"

	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/stretchr/testify/require"
)

func TestCheckNil(t *testing.T) {
	valid := options.WithName("name")

	require.NoError(t, options.CheckNil("fn"))
	require.NoError(t, options.CheckNil("fn", valid, valid))

	for name, o := range map[string]options.Option{
		"untyped nil": nil,
		"typed nil":   options.NameOption(nil),
	} {
		t.Run(name, func(t *testing.T) {
			require.ErrorContains(t,
				options.CheckNil("pkg.Fn", valid, o),
				"pkg.Fn: option #1 is nil")
		})
	}

	t.Run("empty function name", func(t *testing.T) {
		require.ErrorContains(t,
			options.CheckNil("", valid), "options.CheckNil: fn")
	})
}
