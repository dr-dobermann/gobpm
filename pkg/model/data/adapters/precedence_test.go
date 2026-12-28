package adapters_test

import (
	"context"
	"testing"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/adapters"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/stretchr/testify/require"
)

// mark is the view of a factory: a scalar with the name of the factory.
type mark struct{ data.Value }

func (m mark) Clone() data.Value { return mark{m.Value.Clone()} }

func markOf(name string) data.Value { return mark{values.NewVariable(name)} }

// factoryFor registers a factory of T with a view that says name.
func factoryFor[T any](t *testing.T, name string) {
	t.Helper()

	require.NoError(t, adapters.Register(func(*T) data.Value { return markOf(name) }))
}

// spots holds a type at every place where it may appear.
type spots[T any] struct {
	F T            `gobpm:"f"`
	L []T          `gobpm:"l"`
	M map[string]T `gobpm:"m"`
}

// at returns the views of v at the places of spots, by the name of the place.
func at[T any](t *testing.T, v T) map[string]any {
	t.Helper()

	rec := adapters.MustWrap(
		&spots[T]{F: v, L: []T{v}, M: map[string]T{"k": v}}).(data.Record)

	return seen(t, rec)
}

// seen returns new views of the parts of a wrapped spots.
func seen(t *testing.T, rec data.Record) map[string]any {
	t.Helper()

	el, err := fieldOf(t, rec, "l").(data.Collection).GetAt(ctxb(), 0)
	require.NoError(t, err)
	en, err := fieldOf(t, rec, "m").(data.Map).Entry(ctxb(), "k")
	require.NoError(t, err)

	return map[string]any{"field": fieldOf(t, rec, "f"), "element": el, "entry": en}
}

// requireMarks checks that the factory with the name answers at every place.
func requireMarks(t *testing.T, name string, got map[string]any) {
	t.Helper()

	require.Len(t, got, 3)

	for where, v := range got {
		dv, ok := v.(data.Value)
		require.True(t, ok, where)
		require.Equal(t, name, dv.Get(ctxb()), where)
	}
}

// selfValue is a data.Value and has a visible field, Value; hiddenValue has none.
type selfValue struct{ data.Value }

func (s selfValue) Clone() data.Value { return selfValue{s.Value.Clone()} }

type hiddenValue struct{ inner data.Value }

func (h *hiddenValue) Get(ctx context.Context) any             { return h.inner.Get(ctx) }
func (h *hiddenValue) Update(ctx context.Context, v any) error { return h.inner.Update(ctx, v) }
func (h *hiddenValue) Lock()                                   { h.inner.Lock() }
func (h *hiddenValue) Unlock()                                 { h.inner.Unlock() }
func (h *hiddenValue) Type() string                            { return "hidden" }
func (h *hiddenValue) Clone() data.Value                       { return &hiddenValue{h.inner.Clone()} }

// sealed is a data.Value without a visible field that gets a factory.
type sealed struct{ hiddenValue }

// TestFactoryAnswersEverywhere (SRD-098 T-4): a factory goes before reflection and
// before the value itself, for a type of each kind and at every place.
func TestFactoryAnswersEverywhere(t *testing.T) {
	type (
		num   int
		list  []int
		dict  map[string]int
		plain struct {
			N int `gobpm:"n"`
		}
	)

	factoryFor[num](t, "num")
	factoryFor[list](t, "list")
	factoryFor[dict](t, "dict")
	factoryFor[plain](t, "plain")
	factoryFor[selfValue](t, "self")
	factoryFor[sealed](t, "sealed")

	requireMarks(t, "num", at(t, num(1)))
	requireMarks(t, "list", at(t, list{1}))
	requireMarks(t, "dict", at(t, dict{"a": 1}))
	requireMarks(t, "plain", at(t, plain{1}))
	requireMarks(t, "plain", at(t, &plain{1})) // the target of a pointer is asked
	requireMarks(t, "self", at(t, selfValue{values.NewVariable(1)}))

	d, s := dict{"a": 1}, selfValue{values.NewVariable(1)}
	for name, ptr := range map[string]any{
		"dict": &d, "plain": &plain{1}, "self": &s, "num": new(num), "list": &list{1},
		"sealed": &sealed{hiddenValue{values.NewVariable(1)}},
	} {
		require.Equal(t, name, adapters.MustWrap(ptr).Get(ctxb()))
	}
}

// TestFactoryOfPointer (SRD-098 T-4): a pointer is asked for as it is declared
// first, whichever factory came first; an object without a pointer has its own.
func TestFactoryOfPointer(t *testing.T) {
	type (
		first  struct{ N int }
		second struct{ N int }
	)

	factoryFor[first](t, "target")
	factoryFor[*first](t, "pointer")
	factoryFor[*second](t, "pointer")
	factoryFor[second](t, "target")

	requireMarks(t, "pointer", at(t, &first{1}))
	requireMarks(t, "target", at(t, first{1}))
	requireMarks(t, "pointer", at(t, &second{1}))
	requireMarks(t, "target", at(t, second{1}))

	require.Equal(t, "target", adapters.MustWrap(&first{1}).Get(ctxb()))

	// the factory of a pointer is asked for a nil one too
	requireMarks(t, "pointer", at[*first](t, nil))
}

// TestLastFactoryAnswers (SRD-098 T-4).
func TestLastFactoryAnswers(t *testing.T) {
	type subject struct{ N int }

	factoryFor[subject](t, "one")
	requireMarks(t, "one", at(t, subject{1}))

	factoryFor[subject](t, "two")
	requireMarks(t, "two", at(t, subject{1}))
}

// lateFactory wraps v, takes the views of its parts and then registers a factory: the
// views in hand and their clones stay as they are, new ones get the factory.
func lateFactory[T any](t *testing.T, name string, v T, want func(v any) any) {
	t.Helper()

	t.Run(name, func(t *testing.T) {
		rec := adapters.MustWrap(
			&spots[T]{F: v, L: []T{v}, M: map[string]T{"k": v}}).(data.Record)
		held := seen(t, rec)
		list := fieldOf(t, rec, "l").(data.Collection)

		factoryFor[T](t, "late")

		for where, h := range held {
			require.NotEqual(t, "late", want(h), where)

			if dv, ok := h.(data.Value); ok {
				require.NotEqual(t, "late", want(dv.Clone()), where)
				require.IsType(t, dv, dv.Clone(), where)
			}
		}

		requireMarks(t, "late", seen(t, rec))
		requireMarks(t, "late", seen(t, rec.(data.Value).Clone().(data.Record)))

		// the element of a list that was in hand is a new view
		el, err := list.GetAt(ctxb(), 0)
		require.NoError(t, err)
		require.Equal(t, "late", want(el))
	})
}

// TestLateFactory (SRD-098 T-4, §5): a factory registered after Wrap reaches the parts
// of the object, whatever their kind was.
func TestLateFactory(t *testing.T) {
	type (
		num   int
		list  []int
		dict  map[string]int
		plain struct{ N int }
	)

	read := func(v any) any {
		if dv, ok := v.(data.Value); ok {
			return dv.Get(ctxb())
		}

		return v
	}

	lateFactory(t, "scalar", num(1), read)
	lateFactory(t, "list", list{1}, read)
	lateFactory(t, "map", dict{"a": 1}, read)
	lateFactory(t, "struct", plain{1}, read)
	lateFactory(t, "value", selfValue{values.NewVariable(1)}, read)
}

// TestCloneKeepsAdapterOfRoot (SRD-098 T-4): a record in hand is cloned by its fields
// even if its type has got a factory since, whose view gives no such struct back.
func TestCloneKeepsAdapterOfRoot(t *testing.T) {
	type subject struct {
		Ref *part `gobpm:"ref"`
	}

	src := &subject{Ref: &part{"a"}}
	rec := adapters.MustWrap(src)

	factoryFor[subject](t, "late")

	c := rec.Clone()
	src.Ref.Name = "b"

	got, ok := c.Get(ctxb()).(subject)
	require.True(t, ok)
	require.Equal(t, "a", got.Ref.Name)
	require.Equal(t, "late", adapters.MustWrap(src).Get(ctxb()))
}

// TestCloneKeepsAdapterOfListAndMap (SRD-098 T-4): a list and a map in hand are cloned
// element by element even if their types have got factories since.
func TestCloneKeepsAdapterOfListAndMap(t *testing.T) {
	type (
		list []*part
		dict map[string]*part
		box  struct {
			L list `gobpm:"l"`
			M dict `gobpm:"m"`
		}
	)

	src := &box{L: list{{"a"}}, M: dict{"k": {"a"}}}
	rec := adapters.MustWrap(src).(data.Record)
	l, m := fieldOf(t, rec, "l"), fieldOf(t, rec, "m")

	factoryFor[list](t, "late")
	factoryFor[dict](t, "late")

	lc, mc := l.Clone(), m.Clone()
	src.L[0].Name, src.M["k"].Name = "b", "b"

	require.Equal(t, []*part{{"a"}}, lc.Get(ctxb()))
	require.Equal(t, dict{"k": {"a"}}, mc.Get(ctxb()))
}

// openValue is a data.Value with a visible field.
type openValue struct {
	data.Value `gobpm:"-"`
	N          int `gobpm:"n"`
}

// numValue is a data.Value that is no struct, dictValue one that is a map.
type (
	numValue  int
	dictValue map[string]int
)

func (numValue) Get(context.Context) any           { return "num" }
func (numValue) Update(context.Context, any) error { return nil }
func (numValue) Lock()                             {}
func (numValue) Unlock()                           {}
func (numValue) Type() string                      { return "num" }
func (n numValue) Clone() data.Value               { return n }

func (*dictValue) Get(context.Context) any           { return "dict" }
func (*dictValue) Update(context.Context, any) error { return nil }
func (*dictValue) Lock()                             {}
func (*dictValue) Unlock()                           {}
func (*dictValue) Type() string                      { return "dict" }
func (d *dictValue) Clone() data.Value               { return d }

// wrapper is a data.Value whose methods wrap it itself.
type wrapper struct {
	N int `gobpm:"n"`
}

func (w *wrapper) self() data.Value                        { return adapters.MustWrap(w) }
func (w *wrapper) Get(ctx context.Context) any             { return w.self().Get(ctx) }
func (w *wrapper) Update(ctx context.Context, v any) error { return w.self().Update(ctx, v) }
func (w *wrapper) Lock()                                   {}
func (w *wrapper) Unlock()                                 {}
func (w *wrapper) Type() string                            { return "wrapper" }
func (w *wrapper) Clone() data.Value                       { return &wrapper{N: w.N} }

// TestWrapOfValue (SRD-098 T-4, FR-4): Wrap returns a data.Value without a visible
// field as it is, and shows the fields of any other one.
func TestWrapOfValue(t *testing.T) {
	d, n := dictValue{"a": 1}, numValue(1)

	for name, v := range map[string]data.Value{
		"dynamic record": values.MustRecord(values.F("a", values.NewVariable(1))),
		"dynamic list":   values.NewArray(1),
		"hidden fields":  &hiddenValue{values.NewVariable(1)},
		"a map":          &d,
		"no struct":      &n,
		"not a pointer":  n,
		"wrapped before": adapters.MustWrap(&part{"a"}),
	} {
		got, err := adapters.Wrap(v)
		require.NoError(t, err, name)
		require.Equal(t, v, got, name)
		require.IsType(t, v, got, name)
	}

	open, err := adapters.Wrap(&openValue{Value: values.NewVariable(1), N: 7})
	require.NoError(t, err)
	require.Equal(t, 7, fieldOf(t, open.(data.Record), "n").Get(ctxb()))

	w := &wrapper{N: 1}
	require.NoError(t, w.Update(ctxb(), map[string]any{"n": 2}))
	require.Equal(t, wrapper{2}, w.Get(ctxb()))
	require.Equal(t, []string{"n"}, adapters.MustWrap(w).(data.Record).Keys())
}

// TestWrapOfValueRefused (SRD-098 T-4): being a data.Value doesn't excuse a nil, a
// struct that is no pointer though a path could enter it, or a wrong name of a field.
func TestWrapOfValueRefused(t *testing.T) {
	type twice struct {
		data.Value `gobpm:"-"`
		A          int `gobpm:"x"`
		B          int `gobpm:"x"`
	}

	for name, tt := range map[string]struct {
		in    any
		class string
	}{
		"nil record": {(*values.Record)(nil), errs.EmptyNotAllowed},
		"no pointer": {openValue{Value: values.NewVariable(1)}, errs.TypeCastingError},
		"two of one": {&twice{}, errs.DuplicateObject},
	} {
		_, err := adapters.Wrap(tt.in)

		var ae *errs.ApplicationError
		require.ErrorAs(t, err, &ae, name)
		require.True(t, ae.HasClass(tt.class), name)
	}
}
