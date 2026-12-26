package scope

import (
	"context"
	"errors"
	"testing"

	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/stretchr/testify/require"
)

// structData wraps a structural value as a committed datum (testData boxes its
// val into a scalar Variable, so records/lists need their own wrapper).
func structData(t *testing.T, name string, v data.Value) data.Data {
	t.Helper()

	_ = data.CreateDefaultStates()

	iae := data.MustItemAwareElement(
		data.MustItemDefinition(v), data.ReadyDataState)

	p, err := data.NewParameter(name, iae)
	require.NoError(t, err)

	return p
}

// orderData builds the "order" fixture {total, items:[{price}...]} at the
// given total/prices.
func orderData(t *testing.T, total int, prices ...int) data.Data {
	t.Helper()

	items := make([]data.Value, len(prices))
	for i, p := range prices {
		items[i] = values.MustRecord(values.F("price", values.NewVariable(p)))
	}

	return structData(t, "order", values.MustRecord(
		values.F("total", values.NewVariable(total)),
		values.F("items", values.NewArray(items...)),
	))
}

// TestCommitReturnsDiff covers the committed changed-path set (SRD-044 T-2):
// a first commit is one Value_Added at the name's root; a changed re-commit is
// per-path; an unchanged re-commit contributes nothing.
func TestCommitReturnsDiff(t *testing.T) {
	root := mustPath(t, "/proc")

	p, err := New(root, nil)
	require.NoError(t, err)

	t.Run("first commit — one Added at the root", func(t *testing.T) {
		changes, err := p.Commit(root, orderData(t, 100, 50, 100))
		require.NoError(t, err)
		require.Equal(t,
			[]data.Change{{Path: "order", Type: data.ValueAdded}}, changes)
	})

	t.Run("changed re-commit — per-path changes", func(t *testing.T) {
		changes, err := p.Commit(root, orderData(t, 150, 50, 100, 20))
		require.NoError(t, err)
		require.Equal(t, []data.Change{
			{Path: "order.total", Type: data.ValueUpdated},
			{Path: "order.items[2]", Type: data.ValueAdded},
		}, changes)
	})

	t.Run("unchanged re-commit — empty", func(t *testing.T) {
		changes, err := p.Commit(root, orderData(t, 150, 50, 100, 20))
		require.NoError(t, err)
		require.Empty(t, changes)
	})

	t.Run("batch aggregates per-name diffs", func(t *testing.T) {
		changes, err := p.Commit(root,
			orderData(t, 175, 50, 100, 20), testData(t, "note", "expedite"))
		require.NoError(t, err)
		require.Equal(t, []data.Change{
			{Path: "order.total", Type: data.ValueUpdated},
			{Path: "note", Type: data.ValueAdded},
		}, changes)
	})

	t.Run("empty batch — nothing", func(t *testing.T) {
		changes, err := p.Commit(root)
		require.NoError(t, err)
		require.Empty(t, changes)
	})
}

// fxData builds the "fx" fixture — a data-keyed rates map — for the map
// commit-diff (SRD-047 T-6).
func fxData(t *testing.T, entries map[string]float64) data.Data {
	t.Helper()

	return structData(t, "fx", values.MustMap(entries))
}

// TestCommitReturnsMapDiff (SRD-047 T-6): a committed map yields per-entry
// changes through Scope.Commit, riding the existing []Change seam unchanged.
func TestCommitReturnsMapDiff(t *testing.T) {
	root := mustPath(t, "/proc")

	p, err := New(root, nil)
	require.NoError(t, err)

	t.Run("first commit — one Added at the root", func(t *testing.T) {
		changes, err := p.Commit(root,
			fxData(t, map[string]float64{"EUR": 1.08, "GBP": 1.27}))
		require.NoError(t, err)
		require.Equal(t,
			[]data.Change{{Path: "fx", Type: data.ValueAdded}}, changes)
	})

	t.Run("re-commit — per-entry Added/Updated/Deleted, sorted", func(t *testing.T) {
		changes, err := p.Commit(root,
			fxData(t, map[string]float64{"EUR": 1.09, "JPY": 161}))
		require.NoError(t, err)
		require.Equal(t, []data.Change{
			{Path: `fx["EUR"]`, Type: data.ValueUpdated},
			{Path: `fx["JPY"]`, Type: data.ValueAdded},
			{Path: `fx["GBP"]`, Type: data.ValueDeleted},
		}, changes)
	})

	t.Run("unchanged re-commit — empty", func(t *testing.T) {
		changes, err := p.Commit(root,
			fxData(t, map[string]float64{"EUR": 1.09, "JPY": 161}))
		require.NoError(t, err)
		require.Empty(t, changes)
	})
}

// TestFrameCommitPropagatesDiff (SRD-044 T-3): Frame.Commit surfaces the
// scope's changed-path set to its track caller.
func TestFrameCommitPropagatesDiff(t *testing.T) {
	root := mustPath(t, "/proc")

	p, err := New(root, nil)
	require.NoError(t, err)

	f, err := NewFrame("track-1", "node-1", p.Root(), p)
	require.NoError(t, err)

	require.NoError(t, f.Put(orderData(t, 100, 50)))

	changes, err := f.Commit()
	require.NoError(t, err)
	require.Equal(t,
		[]data.Change{{Path: "order", Type: data.ValueAdded}}, changes)

	// A second frame re-committing a changed order surfaces the leaf paths.
	f2, err := NewFrame("track-1", "node-2", p.Root(), p)
	require.NoError(t, err)

	require.NoError(t, f2.Put(orderData(t, 150, 50)))

	changes, err = f2.Commit()
	require.NoError(t, err)
	require.Equal(t, []data.Change{
		{Path: "order.total", Type: data.ValueUpdated}}, changes)
}

// unreadable is a list whose element can't be read.
type unreadable struct{ *values.Array[int] }

func (unreadable) GetAt(context.Context, any) (any, error) {
	return nil, errors.New("disk is gone")
}

func valueData(t *testing.T, name string, v data.Value) data.Data {
	t.Helper()

	p, err := data.ReadyValueParameter(name, v)
	require.NoError(t, err)

	return p
}

// TestCommitDiffFailureAppliesNothing (FIX-043): one value that can't be
// compared refuses the whole batch.
func TestCommitDiffFailureAppliesNothing(t *testing.T) {
	root := mustPath(t, "/proc")
	p, err := New(root, nil)
	require.NoError(t, err)

	_, err = p.Commit(root, testData(t, "a", "old"),
		valueData(t, "b", values.NewArray(1)))
	require.NoError(t, err)

	changes, err := p.Commit(root, testData(t, "a", "new"),
		valueData(t, "b", unreadable{values.NewArray(1)}),
		testData(t, "c", "new"))
	require.Nil(t, changes)
	require.ErrorContains(t, err, "b[0]")
	require.ErrorContains(t, err, "disk is gone")

	a, err := p.GetData(root, "a")
	require.NoError(t, err)
	require.Equal(t, "old", a.Value().Get(context.Background()))

	_, err = p.GetData(root, "c")
	require.Error(t, err)
}

// TestCommitRepeatedName (FIX-043): the second value of a name in one batch
// replaces the first one.
func TestCommitRepeatedName(t *testing.T) {
	root := mustPath(t, "/proc")
	p, err := New(root, nil)
	require.NoError(t, err)

	changes, err := p.Commit(root,
		testData(t, "a", "1"), testData(t, "a", "2"), testData(t, "a", "2"))
	require.NoError(t, err)
	require.Equal(t, []data.Change{
		{Path: "a", Type: data.ValueAdded},
		{Path: "a", Type: data.ValueUpdated},
	}, changes)

	a, err := p.GetData(root, "a")
	require.NoError(t, err)
	require.Equal(t, "2", a.Value().Get(context.Background()))
}
