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

// heldValue is like selfValue; only TestLateFactory gives it a factory.
type heldValue struct{ data.Value }

func (h heldValue) Clone() data.Value { return heldValue{h.Value.Clone()} }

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
	lateFactory(t, "value", heldValue{values.NewVariable(1)}, read)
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

// tableFor describes a struct type by one scalar with the name "table".
func tableFor[T any](t *testing.T, at func(*T) *int) {
	t.Helper()

	require.NoError(t, adapters.Describe(adapters.Field("table", at)))
}

// requireTable checks that a table answers at every place.
func requireTable(t *testing.T, got map[string]any) {
	t.Helper()

	require.Len(t, got, 3)

	for where, v := range got {
		rec, ok := v.(data.Record)
		require.True(t, ok, where)
		require.Equal(t, []string{"table"}, rec.Keys(), where)
	}
}

// TestTableAmongAdapters (SRD-098 T-4): a table goes before reflection and after a
// factory and the value itself, whichever came first, and a later one reaches the parts
// of an object that is wrapped already.
func TestTableAmongAdapters(t *testing.T) {
	type (
		plain        struct{ N int }
		factoryFirst struct{ N int }
		tableFirst   struct{ N int }
	)

	rec := adapters.MustWrap(&spots[plain]{L: []plain{{1}},
		M: map[string]plain{"k": {1}}}).(data.Record)
	held, ok := fieldOf(t, rec, "f").(data.Record)
	require.True(t, ok)

	tableFor(t, func(p *plain) *int { return &p.N })
	requireTable(t, at(t, plain{1}))
	requireTable(t, at(t, &plain{1}))
	requireTable(t, seen(t, rec))
	require.Equal(t, []string{"N"}, held.Keys())
	require.Equal(t, []string{"N"}, held.(data.Value).Clone().(data.Record).Keys())
	require.Equal(t, []string{"table"}, adapters.MustWrap(&plain{}).(data.Record).Keys())

	factoryFor[factoryFirst](t, "factory")
	tableFor(t, func(p *factoryFirst) *int { return &p.N })
	requireMarks(t, "factory", at(t, factoryFirst{1}))
	require.Equal(t, "factory", adapters.MustWrap(&factoryFirst{}).Get(ctxb()))

	tableFor(t, func(p *tableFirst) *int { return &p.N })
	kept := adapters.MustWrap(&tableFirst{})
	factoryFor[tableFirst](t, "factory")
	requireMarks(t, "factory", at(t, tableFirst{1}))
	require.Equal(t, []string{"table"}, kept.Clone().(data.Record).Keys())

	// a data.Value is described only for the case that the host wraps it
	tableFor(t, func(o *tabledValue) *int { return &o.N })

	v := tabledValue{Value: values.NewVariable(1)}
	for where, got := range at(t, v) {
		require.Equal(t, v, got, where)
	}

	require.Equal(t, []string{"table"}, adapters.MustWrap(&v).(data.Record).Keys())
}

// tabledValue is a data.Value with a table.
type tabledValue struct {
	data.Value
	N int
}

func (v tabledValue) Clone() data.Value { return tabledValue{v.Value.Clone(), v.N} }

// TestFactoryInsideTable (SRD-098 T-4): a described part asks for a factory of its type
// first, whatever its shape is.
func TestFactoryInsideTable(t *testing.T) {
	type (
		num  int
		list []int
		dict map[string]int
		ptr  *part
		box  struct {
			Num   num
			List  list
			Dict  dict
			Ptr   ptr
			Nums  []num
			Lists []list
			Dicts map[string]dict
		}
	)

	require.NoError(t, adapters.Describe(
		adapters.Field("num", func(b *box) *num { return &b.Num }),
		adapters.Part("list", func(b *box) *list { return &b.List },
			adapters.List[list](adapters.Scalar[int]())),
		adapters.Part("dict", func(b *box) *dict { return &b.Dict },
			adapters.Map[dict](adapters.Scalar[int]())),
		adapters.Part("ptr", func(b *box) *ptr { return &b.Ptr },
			adapters.Pointer[ptr](adapters.Of[part]())),
		adapters.Part("nums", func(b *box) *[]num { return &b.Nums },
			adapters.List[[]num](adapters.Scalar[num]())),
		adapters.Part("lists", func(b *box) *[]list { return &b.Lists },
			adapters.List[[]list](adapters.List[list](adapters.Scalar[int]()))),
		adapters.Part("dicts", func(b *box) *map[string]dict { return &b.Dicts },
			adapters.Map[map[string]dict](adapters.Map[dict](adapters.Scalar[int]())))))

	src := &box{List: list{1}, Dict: dict{"a": 1}, Ptr: &part{"a"}, Nums: []num{1},
		Lists: []list{{1}}, Dicts: map[string]dict{"k": {"a": 1}}}
	rec := adapters.MustWrap(src).(data.Record)
	held := map[string]data.Value{"list": fieldOf(t, rec, "list"), "dict": fieldOf(t, rec, "dict")}

	factoryFor[num](t, "late")
	require.NoError(t, adapters.Register(func(l *list) data.Value {
		return coinView{Value: values.NewVariable("late"),
			fresh: func() any { return list{(*l)[0] + 100} }}
	}))
	require.NoError(t, adapters.Register(func(*dict) data.Value {
		return coinView{Value: values.NewVariable("late"),
			fresh: func() any { return dict{"cloned": 1} }}
	}))
	require.NoError(t, adapters.Register(func(*ptr) data.Value {
		return coinView{Value: values.NewVariable("late"),
			fresh: func() any { return ptr(&part{"cloned"}) }}
	}))

	for _, name := range []string{"num", "list", "dict", "ptr"} {
		require.Equal(t, "late", fieldOf(t, rec, name).Get(ctxb()), name)
	}

	for _, name := range []string{"nums", "lists"} {
		el, err := fieldOf(t, rec, name).(data.Collection).GetAt(ctxb(), 0)
		require.NoError(t, err)
		require.Equal(t, "late", el.(data.Value).Get(ctxb()), name)
	}

	en, err := fieldOf(t, rec, "dicts").(data.Map).Entry(ctxb(), "k")
	require.NoError(t, err)
	require.Equal(t, "late", en.(data.Value).Get(ctxb()))

	// a clone asks the factories for the parts, and leaves what is in hand as it was
	got, ok := rec.(data.Value).Clone().Get(ctxb()).(box)
	require.True(t, ok)
	require.Equal(t, list{101}, got.List)
	require.Equal(t, dict{"cloned": 1}, got.Dict)
	require.Equal(t, "cloned", got.Ptr.Name)
	require.Equal(t, []list{{101}}, got.Lists)
	require.Equal(t, map[string]dict{"k": {"cloned": 1}}, got.Dicts)

	require.Equal(t, []int{1}, held["list"].Clone().Get(ctxb()))
	require.Equal(t, dict{"a": 1}, held["dict"].Clone().Get(ctxb()))
}

// TestFactoryBehindDescribedPointer (SRD-098 T-4): a described pointer to a type with a
// factory is cloned by the factory; if the clone doesn't fit, the pointer stays.
func TestFactoryBehindDescribedPointer(t *testing.T) {
	type (
		good struct{ N *int }
		bad  struct{ N *int }
		box  struct {
			Good, Same *good
			Bad, None  *bad
		}
	)

	clones := 0

	require.NoError(t, adapters.Register(func(g *good) data.Value {
		return coinView{Value: values.NewVariable(*g.N),
			fresh: func() any { clones++; return good{newInt(*g.N)} }}
	}))
	require.NoError(t, adapters.Register(func(b *bad) data.Value {
		return coinView{Value: values.NewVariable(*b.N),
			fresh: func() any { return "no bad" }}
	}))

	goods := adapters.Pointer[*good](adapters.Of[good]())
	bads := adapters.Pointer[*bad](adapters.Of[bad]())

	require.NoError(t, adapters.Describe(
		adapters.Part("good", func(b *box) **good { return &b.Good }, goods),
		adapters.Part("same", func(b *box) **good { return &b.Same }, goods),
		adapters.Part("bad", func(b *box) **bad { return &b.Bad }, bads),
		adapters.Part("none", func(b *box) **bad { return &b.None }, bads)))

	g := &good{newInt(1)}
	src := &box{Good: g, Same: g, Bad: &bad{newInt(1)}}
	rec := adapters.MustWrap(src).(data.Record)
	require.Equal(t, 1, fieldOf(t, rec, "good").Get(ctxb()))

	got, ok := rec.(data.Value).Clone().Get(ctxb()).(box)
	require.True(t, ok)

	*g.N = 2
	require.Equal(t, 1, *got.Good.N)
	require.Same(t, got.Good, got.Same)
	require.Equal(t, 1, clones)
	require.Same(t, src.Bad, got.Bad)
	require.Nil(t, got.None)
}

// TestPairsBehindShapes (SRD-098 T-4, T-6): what a described part leads to keeps its own
// rules: a handle stays one, a factory goes before a table in a clone, a struct whose
// fields are all excluded is a scalar, and a named pointer is shared with a part that
// has no table.
func TestPairsBehindShapes(t *testing.T) {
	type (
		handle struct{ n int }
		both   struct{ N *int }
		closed struct {
			N int `gobpm:"-"`
		}
		ref   *part
		plain struct{ P ref }
		box   struct {
			Plain  []plain
			Ref    ref
			H      *handle
			Both   both
			Boths  []both
			Closed closed
		}
	)

	require.NoError(t, adapters.Describe[handle]())
	require.NoError(t, adapters.Describe(
		adapters.Field("n", func(b *both) **int { return &b.N })))
	require.NoError(t, adapters.Register(func(b *both) data.Value {
		return coinView{Value: values.NewVariable(*b.N),
			fresh: func() any { return both{newInt(*b.N)} }}
	}))
	require.NoError(t, adapters.Describe(
		adapters.Part("plain", func(b *box) *[]plain { return &b.Plain },
			adapters.List[[]plain](adapters.Of[plain]())),
		adapters.Part("ref", func(b *box) *ref { return &b.Ref },
			adapters.Pointer[ref](adapters.Of[part]())),
		adapters.Part("h", func(b *box) **handle { return &b.H },
			adapters.Pointer[*handle](adapters.Of[handle]())),
		adapters.Part("both", func(b *box) *both { return &b.Both }, adapters.Of[both]()),
		adapters.Part("boths", func(b *box) *[]both { return &b.Boths },
			adapters.List[[]both](adapters.Of[both]())),
		adapters.Field("closed", func(b *box) *closed { return &b.Closed })))

	p := &part{"a"}
	src := &box{Plain: []plain{{p}}, Ref: p, H: &handle{1},
		Both: both{newInt(1)}, Boths: []both{{newInt(1)}}}
	rec := adapters.MustWrap(src).(data.Record)
	require.Error(t, fieldOf(t, rec, "h").Update(ctxb(), handle{2}))

	got, ok := rec.(data.Value).Clone().Get(ctxb()).(box)
	require.True(t, ok)
	require.NotSame(t, p, (*part)(got.Ref))
	require.Same(t, (*part)(got.Ref), (*part)(got.Plain[0].P))
	require.Same(t, src.H, got.H)

	*src.Both.N, *src.Boths[0].N = 2, 2
	require.Equal(t, 1, *got.Both.N)
	require.Equal(t, 1, *got.Boths[0].N)
}
