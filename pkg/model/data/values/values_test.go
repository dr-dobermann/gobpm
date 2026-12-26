package values_test

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/stretchr/testify/require"
)

func TestArray(t *testing.T) {
	ctx := context.Background()

	t.Run("empty array", func(t *testing.T) {
		a := values.NewArray[int]()

		require.Equal(t, "int", a.Type())
		require.Equal(t, 0, a.Count())
		require.Equal(t, []int{}, a.Get(ctx))
		require.Equal(t, []int{}, a.GetT())
		require.Error(t, a.Delete(ctx, 0))

		c, ok := a.Clone().(data.Collection)
		require.True(t, ok)
		require.Equal(t, "int", c.Type())
		require.Equal(t, []int{}, c.Get(ctx))
	})

	t.Run("untyped methods", func(t *testing.T) {
		a := values.NewArray(1, 2, 3, 4, 5)

		_, err := a.GetAt(ctx, "somewhere")
		require.Error(t, err)
		_, err = a.GetAt(ctx, 6)
		require.Error(t, err)

		v, err := a.GetAt(ctx, 1)
		require.NoError(t, err)
		require.Equal(t, 2, v)

		// exactly one key per element, 0..n-1 in order
		require.Equal(t, []any{0, 1, 2, 3, 4}, a.GetKeys())
		require.Equal(t, []any{1, 2, 3, 4, 5}, a.GetAll(ctx))

		require.Error(t, a.Add(ctx, "six"))
		require.NoError(t, a.Add(ctx, 6))
		require.Equal(t, []int{1, 2, 3, 4, 5, 6}, a.Get(ctx))

		require.Error(t, a.Delete(ctx, "invalid index"))
		require.Error(t, a.Delete(ctx, 7))
		require.NoError(t, a.Delete(ctx, 4))
		require.Equal(t, []int{1, 2, 3, 4, 6}, a.Get(ctx))

		require.Error(t, a.Insert(ctx, 10, "invalid index"))
		require.Error(t, a.Insert(ctx, "invalid value", 0))
		require.Error(t, a.Insert(ctx, 7, 7))
		require.Error(t, a.Insert(ctx, 7, -1))
		require.NoError(t, a.Insert(ctx, 5, 4))
		require.Equal(t, []int{1, 2, 3, 4, 5, 6}, a.Get(ctx))

		a.Clear()
		require.Equal(t, []int{}, a.Get(ctx))
		require.NoError(t, a.Add(ctx, 42))
		require.Equal(t, []int{42}, a.Get(ctx))
	})

	t.Run("typed methods", func(t *testing.T) {
		a := values.NewArray(1, 2, 3)

		require.Equal(t, []int{0, 1, 2}, a.GetKeysT())

		v, err := a.GetAtT(1)
		require.NoError(t, err)
		require.Equal(t, 2, v)
		_, err = a.GetAtT(6)
		require.Error(t, err)

		require.NoError(t, a.AddT(4))
		require.NoError(t, a.DeleteT(0))
		require.Error(t, a.DeleteT(7))
		require.NoError(t, a.InsertT(9, 3)) // the end position
		require.Error(t, a.InsertT(7, 7))
		require.Error(t, a.SetAtT(9, 1))
		require.NoError(t, a.SetAtT(0, 8))
		require.NoError(t, a.SetAtT(4, 5)) // appends
		require.Equal(t, []int{8, 3, 4, 9, 5}, a.GetT())

		require.NoError(t, a.UpdateT([]int{7}))
		require.Equal(t, []int{7}, a.GetT())
		require.NoError(t, a.UpdateT(nil))
		require.Equal(t, []int{}, a.GetT())

		e := values.NewArray[int]()
		require.NoError(t, e.InsertT(1, 0)) // as Insert does
		require.Equal(t, []int{1}, e.GetT())
	})
}

func TestVariable(t *testing.T) {
	t.Run("int",
		func(t *testing.T) {
			v := values.NewVariable[int](42)

			ctx := context.Background()

			// check value
			require.Equal(t, 42, v.Get(ctx))
			require.Equal(t, 42, v.GetT())

			// update value
			require.Error(t, v.Update(ctx, "invalid value"))

			require.NoError(t, v.Update(ctx, 10))
			require.Equal(t, 10, v.Get(ctx))
			require.Equal(t, 10, v.GetT())

			require.NoError(t, v.UpdateT(15))
			require.Equal(t, 15, v.Get(ctx))
			require.Equal(t, 15, v.GetT())

			// cloning
			nv := v.Clone()
			require.Equal(t, "int", nv.Type())
			require.Equal(t, 15, nv.Get(ctx))
		})

	t.Run("struct with pointer",
		func(t *testing.T) {
			type test_struct struct {
				string_v string
				int_v    int
			}

			ctx := context.Background()

			v := values.NewVariable[test_struct](
				test_struct{"meaning of life", 42})
			require.Equal(t, "test_struct", v.Type())

			// cloning
			nv := v.Clone()
			require.Equal(t, "test_struct", nv.Type())

			vp := v.GetP()
			v.Lock()
			vp.int_v = 10
			v.Unlock()

			require.Equal(t, 10, v.GetT().int_v)
			require.Equal(t, "meaning of life", v.GetT().string_v)

			require.Equal(t, 42, nv.Get(ctx).(test_struct).int_v)
			require.Equal(t, "meaning of life", nv.Get(ctx).(test_struct).string_v)
		})

}

// TestArrayInsertAtEnd covers FIX-014 1.1: Insert accepts the append position
// (index == len) and an insertion into an empty collection, where the old
// random-access bound wrongly rejected both.
func TestArrayInsertAtEnd(t *testing.T) {
	ctx := context.Background()

	// insert at index == len (the append position).
	a := values.NewArray[int](1, 2, 3)
	require.NoError(t, a.Insert(ctx, 4, 3))
	require.Equal(t, 4, a.Count())

	v, err := a.GetAt(ctx, 3)
	require.NoError(t, err)
	require.Equal(t, 4, v)

	// insert into an empty collection at index 0.
	e := values.NewArray[int]()
	require.NoError(t, e.Insert(ctx, 7, 0))
	require.Equal(t, []int{7}, e.Get(ctx))

	// an index beyond len is still rejected.
	require.Error(t, a.Insert(ctx, 9, 99))
}

// TestListIsWhole (FIX-043): Get gives the whole list as an independent
// slice, Update replaces it and stores nothing when any element doesn't fit.
func TestListIsWhole(t *testing.T) {
	ctx := context.Background()

	t.Run("Get is a snapshot", func(t *testing.T) {
		a := values.NewArray(1, 2)

		got, ok := a.Get(ctx).([]int)
		require.True(t, ok)

		got[0] = 99
		require.Equal(t, []int{1, 2}, a.Get(ctx))
	})

	t.Run("Update keeps no reference to the given slice", func(t *testing.T) {
		a := values.NewArray[int]()
		in := []int{3, 4}

		require.NoError(t, a.Update(ctx, in))
		in[0] = 99
		require.Equal(t, []int{3, 4}, a.Get(ctx))
	})

	t.Run("NewArray keeps no reference to the given slice", func(t *testing.T) {
		in := []int{3, 4}
		a := values.NewArray(in...)

		in[0] = 99
		require.Equal(t, []int{3, 4}, a.Get(ctx))
	})

	t.Run("Update accepts []any of fitting elements", func(t *testing.T) {
		a := values.NewArray(1)

		require.NoError(t, a.Update(ctx, []any{5, 6}))
		require.Equal(t, []int{5, 6}, a.Get(ctx))
	})

	t.Run("a refused Update leaves the list as it was", func(t *testing.T) {
		for name, bad := range map[string]any{
			"nil":              nil,
			"an element":       5,
			"another slice":    []string{"a"},
			"a wrong element":  []any{5, "six"},
			"a nil for an int": []any{5, nil},
		} {
			t.Run(name, func(t *testing.T) {
				a := values.NewArray(1, 2)

				var ae *errs.ApplicationError
				require.ErrorAs(t, a.Update(ctx, bad), &ae)
				require.True(t, ae.HasClass(errs.TypeCastingError))
				require.Equal(t, []int{1, 2}, a.Get(ctx))
			})
		}
	})

	t.Run("a gap is legal in a list of an interface type", func(t *testing.T) {
		a := values.NewArray[any]()

		require.NoError(t, a.Update(ctx, []any{1, nil, "x"}))
		require.Equal(t, []any{1, nil, "x"}, a.Get(ctx))
	})
}

// TestArrayInsertTMatchesInsert (FIX-043): the typed twin accepts exactly the
// positions the untyped method accepts.
func TestArrayInsertTMatchesInsert(t *testing.T) {
	for _, seed := range [][]int{{}, {1, 2, 3}} {
		for _, idx := range []int{-1, 0, 1, len(seed), len(seed) + 1} {
			u, y := values.NewArray(seed...), values.NewArray(seed...)

			uerr, terr := u.Insert(context.Background(), 9, idx), y.InsertT(9, idx)
			require.Equal(t, uerr == nil, terr == nil, "index %d of %v", idx, seed)
			require.Equal(t, idx >= 0 && idx <= len(seed), terr == nil)
			require.Equal(t, u.GetT(), y.GetT())
		}
	}
}

// refusedWrites gives nil and wrong to every untyped writer of an Array[T], and
// to the entry writer of a Map[T]. Each must answer with a TypeCastingError that
// names the wanted type and must leave the value as it was.
func refusedWrites[T any](t *testing.T, seed T, typeName string, wrong ...any) {
	t.Helper()

	ctx := context.Background()

	for _, bad := range append([]any{nil}, wrong...) {
		arr := values.NewArray(seed)

		m, err := values.NewMap(map[string]T{"k": seed})
		require.NoError(t, err)

		writes := map[string]func() error{
			"Add":      func() error { return arr.Add(ctx, bad) },
			"SetAt":    func() error { return arr.SetAt(ctx, 0, bad) },
			"Insert":   func() error { return arr.Insert(ctx, bad, 0) },
			"Update":   func() error { return arr.Update(ctx, bad) },
			"SetEntry": func() error { return m.SetEntry(ctx, "k", bad) },
		}

		for name, write := range writes {
			t.Run(fmt.Sprintf("%s/%s(%v)", typeName, name, bad),
				func(t *testing.T) {
					err := write()

					var ae *errs.ApplicationError
					require.ErrorAs(t, err, &ae)
					require.True(t, ae.HasClass(errs.TypeCastingError))
					require.ErrorContains(t, err, typeName)

					if bad == nil {
						require.ErrorContains(t, err, "a nil value isn't allowed")
					}

					require.Equal(t, []any{seed}, arr.GetAll(ctx))

					entry, err := m.Entry(ctx, "k")
					require.NoError(t, err)
					require.Equal(t, any(seed), entry)
				})
		}
	}
}

// TestCheckValueRefusals covers FIX-043 T-3: an untyped nil and a value of a
// foreign type are refused with an error. For an interface T both used to
// dereference the nil reflect.Type of the zero T.
func TestCheckValueRefusals(t *testing.T) {
	refusedWrites(t, 1, "int", "text")
	refusedWrites[any](t, "seed", "interface {}")
	refusedWrites[fmt.Stringer](t, &net.IPNet{}, "fmt.Stringer", 5)

	t.Run("variable",
		func(t *testing.T) {
			ctx := context.Background()
			v := values.NewVariable[any](7)

			require.ErrorContains(t, v.Update(ctx, nil),
				"a nil value isn't allowed")
			require.Equal(t, 7, v.Get(ctx))
		})
}

// TestTypeOfInterfaceValues covers FIX-043 T-4: Type of a value whose T is an
// interface answers without a panic.
func TestTypeOfInterfaceValues(t *testing.T) {
	type item struct{}

	require.Empty(t, values.NewArray[any]().Type())
	require.Empty(t, values.NewArray[any](5).Type())
	require.Equal(t, "Stringer", values.NewArray[fmt.Stringer]().Type())
	require.Equal(t, "int", values.NewArray[int]().Type())

	require.Equal(t, "nil", values.NewVariable[any](nil).Type())
	require.Equal(t, "int", values.NewVariable[any](5).Type())

	// A nil pointer has a type, so it isn't reported as "nil". Its name is
	// empty, as the name of every pointer type is.
	var none *item

	require.Empty(t, values.NewVariable[any](none).Type())
	require.Empty(t, values.NewVariable(none).Type())
}

// TestVariableTypeIsLocked covers FIX-043 T-21: Type reads the value under the
// lock. The race detector is what fails this test.
func TestVariableTypeIsLocked(t *testing.T) {
	const rounds = 100

	v := values.NewVariable[any](1)

	var wg sync.WaitGroup

	wg.Go(func() {
		for i := range rounds {
			_ = v.Update(context.Background(), i)
		}
	})

	for range rounds {
		require.Equal(t, "int", v.Type())
	}

	wg.Wait()
}
