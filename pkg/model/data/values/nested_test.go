package values_test

import (
	"context"
	"testing"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/adapters"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/stretchr/testify/require"
)

// TestRefusesToContainItself (FIX-043): no write lets a dynamic value contain itself, at any
// depth, and the refused write changes nothing.
func TestRefusesToContainItself(t *testing.T) {
	ctx := context.Background()

	list := values.NewArray[data.Value]()
	rec := values.EmptyRecord()
	m := values.EmptyMap[data.Value]()

	in := func(v data.Value) data.Value { // v two levels down
		return values.MustRecord(values.F("x", values.NewArray(v)))
	}

	for name, write := range map[string]func(v data.Value) error{
		"Array.Add":    func(v data.Value) error { return list.Add(ctx, v) },
		"Array.SetAt":  func(v data.Value) error { return list.SetAt(ctx, 0, v) },
		"Array.Insert": func(v data.Value) error { return list.Insert(ctx, v, 0) },
		"Array.Update": func(v data.Value) error {
			return list.Update(ctx, []data.Value{v})
		},
		"Array.AddT":    list.AddT,
		"Array.SetAtT":  func(v data.Value) error { return list.SetAtT(0, v) },
		"Array.InsertT": func(v data.Value) error { return list.InsertT(v, 0) },
		"Array.UpdateT": func(v data.Value) error {
			return list.UpdateT([]data.Value{v})
		},
	} {
		t.Run(name, func(t *testing.T) {
			requireSelf(t, write(list))
			requireSelf(t, write(in(list)))
			require.Equal(t, 0, list.Count())
		})
	}

	t.Run("Record.SetField", func(t *testing.T) {
		requireSelf(t, rec.SetField(ctx, "me", rec))
		requireSelf(t, rec.SetField(ctx, "me", in(rec)))
		require.Empty(t, rec.Keys())
	})

	t.Run("Record.Update through a field", func(t *testing.T) {
		r := values.MustRecord(
			values.F("list", values.NewArray[data.Value]()),
			values.F("map", values.EmptyMap[data.Value]()))

		requireSelf(t, r.Update(ctx, map[string]any{"list": []data.Value{r}}))
		requireSelf(t, r.Update(ctx,
			map[string]any{"map": map[string]data.Value{"me": in(r)}}))
	})

	t.Run("Map", func(t *testing.T) {
		requireSelf(t, m.SetEntry(ctx, "me", m))
		requireSelf(t, m.SetEntry(ctx, "me",
			values.MustMap(map[string]data.Value{"x": m})))
		requireSelf(t, m.Update(ctx, map[string]data.Value{"me": in(m)}))
		requireSelf(t, m.SetEntryT("me", in(m)))
		require.Empty(t, m.Keys())
	})

	t.Run("Record.Update", func(t *testing.T) {
		r := values.MustRecord(values.F("a", values.NewVariable[any](1)))

		requireSelf(t, r.Update(ctx, map[string]any{"a": in(r)}))

		got, err := r.Field(ctx, "a")
		require.NoError(t, err)
		require.Equal(t, 1, got.Get(ctx))
	})

	t.Run("through a wrapped struct", func(t *testing.T) {
		type box struct {
			Held data.Value `gobpm:"held"`
			L    []any      `gobpm:"l"`
		}

		requireSelf(t, list.Add(ctx, adapters.MustWrap(&box{Held: list})))
		requireSelf(t, rec.SetField(ctx, "me", adapters.MustWrap(&box{L: []any{rec}})))
	})

	t.Run("one value in two places is no ring", func(t *testing.T) {
		shared := values.NewVariable(1)

		require.NoError(t, rec.SetField(ctx, "a", shared))
		require.NoError(t, rec.SetField(ctx, "b", shared))
	})
}

func requireSelf(t *testing.T, err error) {
	t.Helper()

	var ae *errs.ApplicationError
	require.ErrorAs(t, err, &ae)
	require.True(t, ae.HasClass(errs.InvalidParameter))
	require.ErrorContains(t, err, "contain itself")
}

// TestNestedValuesAreCloned (FIX-043): Clone, Get and Update share no nested
// data.Value with the original.
func TestNestedValuesAreCloned(t *testing.T) {
	ctx := context.Background()

	price := func(v data.Value, steps ...data.Step) any {
		t.Helper()

		p, err := data.WalkSteps(ctx, v, append(steps, data.Step{Field: "price"}))
		require.NoError(t, err)

		return p.Get(ctx)
	}

	t.Run("Array", func(t *testing.T) {
		r := values.MustRecord(values.F("price", values.NewVariable(1)))
		a := values.NewArray[data.Value](r)

		c, got := a.Clone(), a.GetT()
		b := values.NewArray[data.Value]()
		require.NoError(t, b.UpdateT([]data.Value{r}))

		require.NoError(t, r.SetField(ctx, "price", values.NewVariable(99)))
		require.Equal(t, 99, price(a, data.Step{Index: 0})) // the list holds r itself
		require.Equal(t, 1, price(c, data.Step{Index: 0}))
		require.Equal(t, 1, price(got[0]))
		require.Equal(t, 1, price(b, data.Step{Index: 0}))
	})

	t.Run("Map", func(t *testing.T) {
		r := values.MustRecord(values.F("price", values.NewVariable(1)))
		m := values.MustMap(map[string]data.Value{"k": r})

		c := m.Clone()
		b := values.EmptyMap[data.Value]()
		require.NoError(t, b.Update(ctx, map[string]data.Value{"k": r}))
		got, ok := m.Get(ctx).(map[string]data.Value)
		require.True(t, ok)

		require.NoError(t, r.SetField(ctx, "price", values.NewVariable(99)))
		require.Equal(t, 1, price(c, data.Step{Key: "k"}))
		require.Equal(t, 1, price(got["k"]))
		require.Equal(t, 1, price(b, data.Step{Key: "k"}))
	})
}

// TestNilPointerValues (FIX-043): a nil pointer to a value is no value; storing
// or cloning one doesn't dereference it.
func TestNilPointerValues(t *testing.T) {
	ctx := context.Background()

	var (
		rec *values.Record
		arr *values.Array[int]
		m   *values.Map[int]
		v   *values.Variable[int]
	)

	require.True(t, data.IsNil(rec.Clone()))
	require.True(t, data.IsNil(arr.Clone()))
	require.True(t, data.IsNil(m.Clone()))
	require.True(t, data.IsNil(v.Clone()))

	_, err := values.NewRecord(values.F("a", rec))
	require.ErrorContains(t, err, "nil value")
	require.Error(t, values.EmptyRecord().SetField(ctx, "a", rec))

	list := values.NewArray[data.Value](rec)
	require.NotPanics(t, func() { _ = list.Clone() })
}

// unreadable is a list whose elements can't be read.
type unreadable struct {
	*values.Array[int]
	err error
}

func (u unreadable) GetAt(context.Context, any) (any, error) { return nil, u.err }

// TestStoreChecksParts (FIX-043): a value whose parts can't be read, or that is
// nested too deep, can't be checked and is refused; an absent part is no obstacle.
func TestStoreChecksParts(t *testing.T) {
	ctx := context.Background()
	list := values.NewArray[data.Value]()

	require.ErrorContains(t, list.Add(ctx,
		unreadable{values.NewArray(1), errs.New(errs.M("disk is gone"))}),
		"disk is gone")

	deep := data.Value(values.NewVariable(1))
	for range data.MaxDepth + 1 {
		deep = values.MustRecord(values.F("a", deep))
	}

	require.ErrorContains(t, list.Add(ctx, deep), "nested deeper")
	require.Equal(t, 0, list.Count())

	require.NoError(t, list.Add(ctx, unreadable{values.NewArray(1),
		errs.New(errs.C(errs.EmptyNotAllowed))}))
}

// special is an element type that data.Value's Clone doesn't give back.
type special interface {
	data.Value
	Special()
}

type specialValue struct{ *values.Variable[int] }

func (specialValue) Special() {}

// TestForeignCloneIsKept: an element whose Clone doesn't fit the list stays.
func TestForeignCloneIsKept(t *testing.T) {
	one := specialValue{values.NewVariable(1)}
	a := values.NewArray[special](one)

	a.Lock()
	a.Unlock() //nolint:staticcheck // the pair itself is under test

	require.Equal(t, []special{one}, a.GetT())
}

// hostValue is a Value of a host that knows nothing of data.Nillable.
type hostValue struct{ data.Value }

func (h *hostValue) Clone() data.Value { return &hostValue{h.Value.Clone()} }

// TestNilHostValue (FIX-043): a nil pointer of a host's own Value is held and
// copied, and no method is called on it.
func TestNilHostValue(t *testing.T) {
	ctx := context.Background()

	var none *hostValue

	require.True(t, data.IsNil(none))
	require.False(t, data.IsNil(&hostValue{values.NewVariable(1)}))

	require.Equal(t, []data.Value{none},
		values.NewArray[data.Value](none).Get(ctx))
	require.Equal(t, []any{none}, values.NewArray[any](none).Clone().Get(ctx))
}
