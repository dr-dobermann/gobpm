package adapters_test

import (
	"testing"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/stretchr/testify/require"
)

// itemsOf wraps the fixture and returns its items collection view + the host.
func itemsOf(t *testing.T) (*Order, data.Collection) {
	t.Helper()

	o, r := wrapOrder(t)

	items, err := r.Field(ctxb(), "items")
	require.NoError(t, err)

	return o, items.(data.Collection)
}

// TestSliceCollectionView (SRD-045 T-5): the full Collection contract over a
// LIVE slice — whole reads and writes, S2 SetAt bounds, mutations through the pointer,
// struct elements as live sub-records.
func TestSliceCollectionView(t *testing.T) {
	t.Run("reads: Count/GetKeys/GetAt/GetAll", func(t *testing.T) {
		_, col := itemsOf(t)

		require.Equal(t, 2, col.Count())
		require.Equal(t, []any{0, 1}, col.GetKeys())

		el, err := col.GetAt(ctxb(), 1)
		require.NoError(t, err)

		price, err := el.(data.Record).Field(ctxb(), "price")
		require.NoError(t, err)
		require.Equal(t, 100, price.Get(ctxb()))

		all := col.GetAll(ctxb())
		require.Len(t, all, 2)
		_, isRec := all[0].(data.Record)
		require.True(t, isRec)

		_, err = col.GetAt(ctxb(), "x")
		require.ErrorContains(t, err, "isn't an int")
		_, err = col.GetAt(ctxb(), 9)
		require.ErrorContains(t, err, "out of range")
	})

	t.Run("scalar elements come back raw", func(t *testing.T) {
		_, r := wrapOrder(t)

		tags, err := r.Field(ctxb(), "tags")
		require.NoError(t, err)

		el, err := tags.(data.Collection).GetAt(ctxb(), 0)
		require.NoError(t, err)
		require.Equal(t, "urgent", el)
	})

	t.Run("Get and Update take the whole list", func(t *testing.T) {
		o, col := itemsOf(t)

		got, ok := col.Get(ctxb()).([]Item)
		require.True(t, ok)
		require.Len(t, got, 2)
		require.Equal(t, "widget", got[0].SKU)

		got[0].Price = 999 // a snapshot: the live slice stays
		require.NotEqual(t, 999, o.Items[0].Price)

		in := []Item{{SKU: "nut", Price: 55}}
		require.NoError(t, col.Update(ctxb(), in))
		require.Equal(t, in, o.Items) // the LIVE slice changed

		in[0].Price = 1
		require.Equal(t, 55, o.Items[0].Price)

		require.NoError(t, col.Update(ctxb(), []any{Item{SKU: "bolt"}}))
		require.Equal(t, []Item{{SKU: "bolt"}}, o.Items)
	})

	t.Run("a refused Update leaves the live slice as it was", func(t *testing.T) {
		o, col := itemsOf(t)
		before := append([]Item{}, o.Items...)

		for _, bad := range []any{
			nil, Item{}, []string{"a"}, []any{Item{}, "x"}, []any{nil},
		} {
			var ae *errs.ApplicationError
			require.ErrorAs(t, col.Update(ctxb(), bad), &ae)
			require.True(t, ae.HasClass(errs.TypeCastingError))
			require.Equal(t, before, o.Items)
		}
	})

	t.Run("SetAt honors the S2 bounds", func(t *testing.T) {
		o, col := itemsOf(t)

		require.NoError(t,
			col.SetAt(ctxb(), 0, Item{SKU: "widget", Price: 60}))
		require.Equal(t, 60, o.Items[0].Price)

		require.NoError(t, // == len appends
			col.SetAt(ctxb(), 2, Item{SKU: "bolt", Price: 5}))
		require.Len(t, o.Items, 3)

		require.ErrorContains(t, // past len is a hole
			col.SetAt(ctxb(), 9, Item{}), "out of range")
		require.ErrorContains(t,
			col.SetAt(ctxb(), "x", Item{}), "isn't an int")
		require.ErrorContains(t, // type clash
			col.SetAt(ctxb(), 0, "not an item"), "isn't assignable")
	})

	t.Run("Add/Insert/Delete/Clear mutate the live slice", func(t *testing.T) {
		o, col := itemsOf(t)

		require.NoError(t, col.Add(ctxb(), Item{SKU: "nut", Price: 2}))
		require.Len(t, o.Items, 3)

		require.NoError(t, col.Insert(ctxb(), Item{SKU: "first", Price: 1}, 0))
		require.Equal(t, "first", o.Items[0].SKU)
		require.Len(t, o.Items, 4)

		require.ErrorContains(t,
			col.Insert(ctxb(), Item{}, 9), "out of range")
		require.ErrorContains(t,
			col.Insert(ctxb(), Item{}, "x"), "isn't an int")

		require.NoError(t, col.Delete(ctxb(), 0))
		require.Equal(t, "widget", o.Items[0].SKU)

		require.ErrorContains(t, col.Delete(ctxb(), "x"), "isn't an int")

		col.Clear()
		require.Empty(t, o.Items)
		require.Equal(t, []Item{}, col.Get(ctxb()))

		require.NoError(t, col.SetAt(ctxb(), 0, Item{SKU: "seed", Price: 1}))
		require.Len(t, o.Items, 1)
	})

	t.Run("a data.Value lands via its Get (the SetPath shape)", func(t *testing.T) {
		_, r := wrapOrder(t)

		tags, err := r.Field(ctxb(), "tags")
		require.NoError(t, err)

		col := tags.(data.Collection)
		require.NoError(t,
			col.SetAt(ctxb(), 0, values.NewVariable("bulk")))

		el, err := col.GetAt(ctxb(), 0)
		require.NoError(t, err)
		require.Equal(t, "bulk", el)
	})

	t.Run("collection Value surface: Type/Lock/Unlock", func(t *testing.T) {
		_, col := itemsOf(t)

		v := col.(data.Value)
		require.Equal(t, "[]adapters_test.Item", v.Type())
		v.Lock()
		v.Unlock()
	})
}
