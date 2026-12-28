package data_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/stretchr/testify/require"
)

// wrapping puts a value into a part of a composite and says how the path goes on.
type wrapping struct {
	in   func(v data.Value) data.Value
	step string
}

// wrappings has a sibling before the part in each kind: the step of the sibling is
// longer, so a path that kept a rest of it would show.
var wrappings = map[string]wrapping{
	"record": {step: ".k", in: func(v data.Value) data.Value {
		return values.MustRecord(
			values.F("a_long_sibling", values.NewVariable(0)), values.F("k", v))
	}},
	"list": {step: "[1]", in: func(v data.Value) data.Value {
		return values.NewArray[data.Value](
			values.MustRecord(values.F("a_long_sibling", values.NewVariable(0))), v)
	}},
	"map": {step: `["k"]`, in: func(v data.Value) data.Value {
		return values.MustMap(map[string]data.Value{
			"a_long_sibling": values.NewVariable(0), "k": v})
	}},
}

// TestDiffPaths (SRD-098 T-1) covers the path of every result at depth 1 and 3 of
// each composite kind, and one longer than the shared buffer.
func TestDiffPaths(t *testing.T) {
	failing := brokenCollection{Array: values.NewArray(1),
		err: errs.New(errs.M("broken GetAt"))}

	for kind, w := range wrappings {
		for _, depth := range []int{1, 3, 200} {
			t.Run(fmt.Sprint(kind, " ", depth), func(t *testing.T) {
				at := func(v data.Value) data.Value {
					for range depth {
						v = w.in(v)
					}

					return v
				}
				path := "root" + strings.Repeat(w.step, depth)

				got, err := data.DiffValues("root",
					at(values.NewArray(1, 2, 3)), at(values.NewArray(1, 5, 6)))
				require.NoError(t, err)
				require.Equal(t, []data.Change{
					{Path: path + "[1]", Type: data.ValueUpdated},
					{Path: path + "[2]", Type: data.ValueUpdated},
				}, got)

				got, err = data.DiffValues("root",
					at(values.NewArray(1, 2)), at(values.NewArray(1, 2, 3)))
				require.NoError(t, err)
				require.Equal(t, []data.Change{
					{Path: path + "[2]", Type: data.ValueAdded}}, got)

				got, err = data.DiffValues("root", at(failing), at(failing))
				require.Nil(t, got)
				require.ErrorContains(t, err, fmt.Sprintf("couldn't read %q", path+"[0]"))
			})
		}
	}
}

// TestDiffPathsOfSiblings (SRD-098 T-1): the changes of siblings keep their own paths
// after the walk has gone on, whatever the order of short and long names.
func TestDiffPathsOfSiblings(t *testing.T) {
	rec := func(n int) data.Value {
		return values.MustRecord(
			values.F("first_long", values.NewVariable(n)),
			values.F("b", values.MustRecord(
				values.F("x", values.NewVariable(n)),
				values.F("yy", values.NewVariable(n)))),
			values.F("same", values.NewVariable(0)),
			values.F("c", values.NewArray(n, 0, n)))
	}

	got, err := data.DiffValues("r", rec(1), rec(2))
	require.NoError(t, err)
	require.Equal(t, []data.Change{
		{Path: "r.first_long", Type: data.ValueUpdated},
		{Path: "r.b.x", Type: data.ValueUpdated},
		{Path: "r.b.yy", Type: data.ValueUpdated},
		{Path: "r.c[0]", Type: data.ValueUpdated},
		{Path: "r.c[2]", Type: data.ValueUpdated},
	}, got)
}

// TestDiffOfScalarRoot (SRD-098 T-12): a commit of a plain variable
// needs no path.
func TestDiffOfScalarRoot(t *testing.T) {
	var a, b data.Value = values.NewVariable(1), values.NewVariable(1)

	require.Zero(t, testing.AllocsPerRun(10, func() {
		if cc, err := data.DiffValues("order", a, b); err != nil || len(cc) != 0 {
			t.Fatal(cc, err)
		}
	}))
}

// TestDiffDepth (SRD-098 T-1): a value at the limit of the depth is compared, one
// level more is refused with the path that led there.
func TestDiffDepth(t *testing.T) {
	nest := func(depth, leaf int) data.Value {
		var v data.Value = values.NewVariable(leaf)
		for range depth {
			v = values.NewArray(v)
		}

		return v
	}

	got, err := data.DiffValues("r", nest(data.MaxDepth, 1), nest(data.MaxDepth, 2))
	require.NoError(t, err)
	require.Equal(t, []data.Change{{
		Path: "r" + strings.Repeat("[0]", data.MaxDepth), Type: data.ValueUpdated,
	}}, got)

	got, err = data.DiffValues("r",
		nest(data.MaxDepth+1, 1), nest(data.MaxDepth+1, 1))
	require.Nil(t, got)
	require.ErrorContains(t, err, `"r`+strings.Repeat("[0]", 66)) // as far as it is shown

	var ae *errs.ApplicationError
	require.ErrorAs(t, err, &ae)
	require.True(t, ae.HasClass(errs.InvalidParameter))
}
