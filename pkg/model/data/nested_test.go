package data_test

import (
	"context"
	"strings"
	"testing"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/adapters"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/stretchr/testify/require"
)

// ring is a host struct that can point back to itself.
type ring struct {
	Next *ring `gobpm:"next"`
	N    int   `gobpm:"n"`
}

func wrappedRing(t *testing.T, n int) data.Value {
	t.Helper()

	r := &ring{N: n}
	r.Next = r

	v, err := adapters.Wrap(r)
	require.NoError(t, err)

	return v
}

// nestedIn wraps v into depth records.
func nestedIn(depth int, v data.Value) data.Value {
	for range depth {
		v = values.MustRecord(values.F("a", v))
	}

	return v
}

func requireTooDeep(t *testing.T, err error) {
	t.Helper()

	var ae *errs.ApplicationError
	require.ErrorAs(t, err, &ae)
	require.True(t, ae.HasClass(errs.InvalidParameter))
	require.Contains(t, err.Error(), "contains itself")
	require.Less(t, len(err.Error()), 600) // the path is cut
}

// TestWalksStopAtDepth (FIX-043): a walk over a value that contains itself ends with
// an error; a value of exactly MaxDepth levels is still accepted.
func TestWalksStopAtDepth(t *testing.T) {
	ctx := context.Background()
	noVisit := func(string, data.FieldInfo) {}

	t.Run("a ring", func(t *testing.T) {
		_, err := data.DiffValues("r", wrappedRing(t, 1), wrappedRing(t, 1))
		requireTooDeep(t, err)
		requireTooDeep(t, data.Walk(ctx, wrappedRing(t, 1), noVisit))
	})

	t.Run("the limit itself", func(t *testing.T) {
		leaf := values.NewVariable(1)

		in := nestedIn(data.MaxDepth, leaf)
		_, err := data.DiffValues("r", in, in)
		require.NoError(t, err)
		require.NoError(t, data.Walk(ctx, in, noVisit))

		over := nestedIn(data.MaxDepth+1, leaf)
		_, err = data.DiffValues("r", over, over)
		requireTooDeep(t, err)
		requireTooDeep(t, data.Walk(ctx, over, noVisit))
	})

	t.Run("a short path is quoted whole", func(t *testing.T) {
		require.NoError(t, data.CheckDepth("a.b", data.MaxDepth))
		require.ErrorContains(t,
			data.CheckDepth("a.b", data.MaxDepth+1), `"a.b"`)
		require.NotContains(t,
			data.CheckDepth(strings.Repeat("x", 500), data.MaxDepth+1).Error(),
			strings.Repeat("x", 201))
	})
}

// TestCopyValue (FIX-043): the copy shares nothing with its source, and a nil
// argument is an error.
func TestCopyValue(t *testing.T) {
	ctx := context.Background()

	inner := values.MustRecord(values.F("n", values.NewVariable(1)))
	src := values.NewArray[data.Value](inner)
	dst := values.NewArray[data.Value]()

	require.NoError(t, data.CopyValue(ctx, dst, src))
	require.NoError(t, inner.SetField(ctx, "n", values.NewVariable(99)))

	got, err := data.WalkSteps(ctx, dst, []data.Step{{Index: 0}, {Field: "n"}})
	require.NoError(t, err)
	require.Equal(t, 1, got.Get(ctx))

	// Get of a wrapped struct returns it with its pointers: they are copied too
	host := &ring{Next: &ring{N: 1}}
	from, err := adapters.Wrap(host)
	require.NoError(t, err)
	to, err := adapters.Wrap(&ring{})
	require.NoError(t, err)
	require.NoError(t, data.CopyValue(ctx, to, from))

	host.Next.N = 99

	copied, ok := to.Get(ctx).(ring)
	require.True(t, ok)
	require.Equal(t, 1, copied.Next.N)

	require.ErrorContains(t, data.CopyValue(ctx, nil, src), "nil dst")
	require.ErrorContains(t, data.CopyValue(ctx, dst, nil), "nil src")

	var none *values.Record
	require.ErrorContains(t, data.CopyValue(ctx, dst, none), "nil src")
}

// TestPartPredicates covers how nil, composite and absent parts are told apart.
func TestPartPredicates(t *testing.T) {
	var none *values.Array[int]

	require.True(t, data.IsNil(nil))
	require.True(t, data.IsNil(none))
	require.False(t, data.IsNil(values.NewArray[int]()))

	require.False(t, data.IsComposite(nil))
	require.False(t, data.IsComposite(values.NewVariable(1)))
	require.True(t, data.IsComposite(values.NewArray[int]()))
	require.True(t, data.IsComposite(values.EmptyRecord()))
	require.True(t, data.IsComposite(values.EmptyMap[int]()))

	require.False(t, data.IsAbsent(nil))
	require.False(t, data.IsAbsent(context.Canceled))
	require.True(t, data.IsAbsent(errs.New(errs.C(errs.ObjectNotFound))))
	require.True(t, data.IsAbsent(errs.New(errs.C(errs.EmptyNotAllowed))))
	require.False(t, data.IsAbsent(errs.New(errs.C(errs.OperationFailed))))
}
