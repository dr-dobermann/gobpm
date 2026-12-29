package adapters_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/adapters"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/stretchr/testify/require"
)

// strayValue is a data.Value whose clone is of another type.
type strayValue struct{ data.Value }

func (s *strayValue) Clone() data.Value { return values.NewVariable("stray") }

// TestAssignedAsGoAssigns covers a value whose type differs from that of its target: Go
// lets an unnamed slice or map be assigned to a named one, and refuses the rest.
func TestAssignedAsGoAssigns(t *testing.T) {
	type (
		tags  []string
		rates map[string]int
		box   struct {
			Tags  tags        `gobpm:"tags"`
			Rates rates       `gobpm:"rates"`
			Lists []tags      `gobpm:"lists"`
			Stray *strayValue `gobpm:"stray"`
			Two   *twins      `gobpm:"two"`
		}
	)

	b := &box{Two: &twins{A: 1}}
	rec := adapters.MustWrap(b).(data.Record)

	require.NoError(t, rec.SetField(ctxb(), "tags", values.NewVariable([]string{"a"})))
	require.NoError(t, rec.SetField(ctxb(), "rates",
		values.NewVariable(map[string]int{"e": 1})))
	require.NoError(t, fieldOf(t, rec, "lists").(data.Collection).
		Add(ctxb(), []string{"b"}))
	require.Equal(t, tags{"a"}, b.Tags)
	require.Equal(t, rates{"e": 1}, b.Rates)
	require.Equal(t, []tags{{"b"}}, b.Lists)

	require.NoError(t, rec.(data.Value).Update(ctxb(),
		map[string]any{"tags": []string{"c"}, "rates": map[string]int{"f": 2}}))
	require.Equal(t, tags{"c"}, b.Tags)
	require.Equal(t, rates{"f": 2}, b.Rates)

	require.ErrorContains(t,
		rec.SetField(ctxb(), "tags", values.NewVariable([]int{1})), "isn't assignable")
	require.ErrorContains(t,
		fieldOf(t, rec, "tags").Update(ctxb(), []any{"a", 1}), "element 1 of type int")
	require.ErrorContains(t,
		fieldOf(t, rec, "tags").Update(ctxb(), nil), "a nil value")

	// a clone that doesn't fit leaves the value as it is
	stray := &strayValue{values.NewVariable(1)}
	require.NoError(t, rec.SetField(ctxb(), "stray", stray))
	require.Same(t, stray, b.Stray)

	got, ok := rec.(data.Value).Clone().Get(ctxb()).(box)
	require.True(t, ok)
	require.Same(t, stray, got.Stray)
	require.Same(t, b.Two, got.Two) // its fields can't be adapted: a handle
}

// TestPartsGivenRaw: an element that is a list or a map is given as Go copies it, and a
// pointer to anything but a struct is a scalar.
func TestPartsGivenRaw(t *testing.T) {
	type (
		tags []string
		box  struct {
			Ptr   *int             `gobpm:"ptr"`
			Named tags             `gobpm:"named"`
			Lists [][]int          `gobpm:"lists"`
			Maps  []map[string]int `gobpm:"maps"`
		}
	)

	n := 1
	b := &box{Ptr: &n, Named: tags{"a"}, Lists: [][]int{{1}},
		Maps: []map[string]int{{"a": 1}}}
	rec := adapters.MustWrap(b).(data.Record)

	require.Equal(t, &n, fieldOf(t, rec, "ptr").Get(ctxb()))
	require.Equal(t, []string{"a"}, fieldOf(t, rec, "named").Get(ctxb()))

	for name, want := range map[string]any{
		"lists": []int{1}, "maps": map[string]int{"a": 1},
	} {
		el, err := fieldOf(t, rec, name).(data.Collection).GetAt(ctxb(), 0)
		require.NoError(t, err)
		require.Equal(t, want, el)
	}

	fieldOf(t, rec, "named").(data.Collection).Clear()
	require.Equal(t, tags{}, b.Named) // empty and not nil

	keys := rec.Keys()
	keys[0] = "changed"
	require.Equal(t, "ptr", rec.Keys()[0])
}

// TestRefusedConversion: Go converts an int to a float64 or a string, but doesn't
// assign it, so a write refuses it and nothing changes.
func TestRefusedConversion(t *testing.T) {
	type box struct {
		F float64 `gobpm:"f"`
		S string  `gobpm:"s"`
	}

	b := &box{F: 1, S: "a"}
	rec := adapters.MustWrap(b).(data.Record)

	for _, name := range rec.Keys() {
		require.ErrorContains(t,
			rec.SetField(ctxb(), name, values.NewVariable(65)), "isn't assignable")
	}

	require.Equal(t, box{F: 1, S: "a"}, *b)
}

// TestListOfValuesTakesGaps: a nil in a []any is a gap of a list of values; a nil
// pointer is stored as it is, nothing calls its Clone.
func TestListOfValuesTakesGaps(t *testing.T) {
	type box struct {
		Vals []data.Value `gobpm:"vals"`
	}

	b := &box{}
	vals := fieldOf(t, adapters.MustWrap(b).(data.Record), "vals").(data.Collection)

	require.NoError(t, vals.Update(ctxb(), []any{nil, values.NewVariable(1)}))
	require.Nil(t, b.Vals[0])
	require.Equal(t, 1, b.Vals[1].Get(ctxb()))

	require.NoError(t, vals.Add(ctxb(), (*hiddenValue)(nil)))
	require.Equal(t, (*hiddenValue)(nil), b.Vals[2])
}

type opaque struct{ n int }

type keyless struct{ p *int }

// TestStructWithoutFields: held by value it can be replaced; only behind a pointer it
// is a handle, unless a factory says how to clone it.
func TestStructWithoutFields(t *testing.T) {
	require.NoError(t, adapters.Register(func(k *keyless) data.Value {
		return coinView{Value: values.NewVariable(*k),
			fresh: func() any { return keyless{newInt(*k.p)} }}
	}))

	type box struct {
		In  opaque   `gobpm:"in"`
		Key *keyless `gobpm:"key"`
	}

	b := &box{In: opaque{1}, Key: &keyless{newInt(1)}}
	rec := adapters.MustWrap(b).(data.Record)

	require.NoError(t, fieldOf(t, rec, "in").Update(ctxb(), opaque{2}))
	require.Equal(t, 2, b.In.n)

	got, ok := rec.(data.Value).Clone().Get(ctxb()).(box)
	require.True(t, ok)

	*b.Key.p = 9
	require.Equal(t, 1, *got.Key.p)
}

// TestCloneOfNestedParts: a clone goes on behind a pointer, sees every field of an
// element, and tells two slices that start at one element.
func TestCloneOfNestedParts(t *testing.T) {
	type (
		chain struct {
			N    int    `gobpm:"n"`
			Ref  *part  `gobpm:"ref"`
			Next *chain `gobpm:"next"`
		}
		box struct {
			Head  *chain  `gobpm:"head"`
			List  []chain `gobpm:"list"`
			Long  []int   `gobpm:"long"`
			Short []int   `gobpm:"short"`
		}
	)

	src := &box{
		Head: &chain{Next: &chain{Ref: &part{"a"}}},
		List: []chain{{Ref: &part{"a"}}},
		Long: []int{1, 2, 3},
	}
	src.Short = src.Long[:1]

	got, ok := adapters.MustWrap(src).Clone().Get(ctxb()).(box)
	require.True(t, ok)

	src.Head.Next.Ref.Name = "b"
	src.List[0].Ref.Name = "b"

	require.Equal(t, "a", got.Head.Next.Ref.Name)
	require.Equal(t, "a", got.List[0].Ref.Name)
	require.Equal(t, []int{1, 2, 3}, got.Long)
	require.Equal(t, []int{1}, got.Short)
}

// TestRingLeadsToRootOfClone: a write into the root of a clone shows behind the pointer
// that leads back to it, so the clone has one root and not two.
func TestRingLeadsToRootOfClone(t *testing.T) {
	src := &node{Name: "a"}
	src.Next = src

	c, ok := adapters.MustWrap(src).Clone().(data.Record)
	require.True(t, ok)
	require.NoError(t, c.SetField(ctxb(), "name", values.NewVariable("b")))

	next, ok := fieldOf(t, c, "next").(data.Record)
	require.True(t, ok)
	require.Equal(t, "b", fieldOf(t, next, "name").Get(ctxb()))
	require.Equal(t, "a", src.Name)
}

// listValue is a data.Value that is a slice.
type listValue []int

func (l listValue) Get(context.Context) any           { return []int(l) }
func (l listValue) Update(context.Context, any) error { return nil }
func (l listValue) Lock()                             {}
func (l listValue) Unlock()                           {}
func (l listValue) Type() string                      { return "listValue" }
func (l listValue) Clone() data.Value                 { return append(listValue{}, l...) }

// TestStoredValueIsClonedFirst: a data.Value is cloned before it is stored even if the
// type it is stored as is no data.Value.
func TestStoredValueIsClonedFirst(t *testing.T) {
	type box struct {
		List  []int   `gobpm:"list"`
		Lists [][]int `gobpm:"lists"`
	}

	b := &box{}
	rec := adapters.MustWrap(b).(data.Record)
	src := listValue{1}

	require.NoError(t, rec.SetField(ctxb(), "list", src))
	require.NoError(t, fieldOf(t, rec, "lists").(data.Collection).Add(ctxb(), src))

	src[0] = 9
	require.Equal(t, box{List: []int{1}, Lists: [][]int{{1}}}, *b)
}

// TestErrorsNameViews: an error names a view without the way it reaches the value.
func TestErrorsNameViews(t *testing.T) {
	_, rec := wrapOrder(t)

	for name, want := range map[string]string{
		"total": "*adapters.fieldLeaf", "items": "*adapters.sliceCollection",
		"meta": "*adapters.mapValue", "ship": "*adapters.structRecord",
	} {
		v := fieldOf(t, rec, name)
		require.ErrorContains(t, rec.SetField(ctxb(), "id", v),
			"a value of type "+want+" isn't")
		require.ErrorContains(t, rec.(data.Value).Update(ctxb(), v), "got "+want)
		require.ErrorContains(t, fieldOf(t, rec, "tags").Update(ctxb(), v),
			"a value of type "+want+" isn't")
		require.ErrorContains(t, fieldOf(t, rec, "tags").Update(ctxb(), []any{v}),
			"element 0 of type "+want+" isn't")
	}
}

// TestSnapshotAfterLateFactory: Get of a list and a map clones the values in it, also
// after their type has got a factory.
func TestSnapshotAfterLateFactory(t *testing.T) {
	type (
		held = *lateValue
		box  struct {
			L []held          `gobpm:"l"`
			M map[string]held `gobpm:"m"`
		}
	)

	v := &lateValue{values.NewVariable(1)}
	rec := adapters.MustWrap(&box{L: []held{v}, M: map[string]held{"k": v}}).(data.Record)

	factoryFor[held](t, "late")

	list, ok := fieldOf(t, rec, "l").Get(ctxb()).([]held)
	require.True(t, ok)
	m, ok := fieldOf(t, rec, "m").Get(ctxb()).(map[string]held)
	require.True(t, ok)

	require.NoError(t, v.Update(ctxb(), 2))
	require.Equal(t, 1, list[0].Get(ctxb()))
	require.Equal(t, 1, m["k"].Get(ctxb()))
}

// lateValue gets a factory in the test above.
type lateValue struct{ data.Value }

func (l *lateValue) Clone() data.Value { return &lateValue{l.Value.Clone()} }

type countValue struct{ data.Value }

func (c *countValue) Clone() data.Value { return &countValue{c.Value.Clone()} }

// marker is an interface with a factory; marked implements it.
type (
	marker interface{ mark() *int }
	marked struct{ n int }
)

func (m *marked) mark() *int { return &m.n }

// TestFactoryOfInterfaceClones: a factory of an interface type also clones the elements
// and the entries of that type.
func TestFactoryOfInterfaceClones(t *testing.T) {
	require.NoError(t, adapters.Register(func(m *marker) data.Value {
		return coinView{Value: values.NewVariable(*m),
			fresh: func() any { return &marked{*(*m).mark()} }}
	}))

	src := &spots[marker]{F: &marked{1}, L: []marker{&marked{1}},
		M: map[string]marker{"k": &marked{1}}}

	got, ok := adapters.MustWrap(src).Clone().Get(ctxb()).(spots[marker])
	require.True(t, ok)

	*src.F.mark(), *src.L[0].mark(), *src.M["k"].mark() = 2, 2, 2

	require.Equal(t, 1, *got.F.mark())
	require.Equal(t, 1, *got.L[0].mark())
	require.Equal(t, 1, *got.M["k"].mark())
}

// TestSharedValueStaysShared: a data.Value, and a pointer with a factory, that several
// parts hold are cloned once.
func TestSharedValueStaysShared(t *testing.T) {
	type (
		coined struct{ N *int }
		box    struct {
			Any  data.Value    `gobpm:"any"`
			Own  *countValue   `gobpm:"own"`
			List []any         `gobpm:"list"`
			A    *coined       `gobpm:"a"`
			B    *coined       `gobpm:"b"`
			Odd  data.Value    `gobpm:"odd"`
			Odds []*strayValue `gobpm:"odds"`
		}
	)

	require.NoError(t, adapters.Register(func(c **coined) data.Value {
		return coinView{Value: values.NewVariable(*c),
			fresh: func() any { return &coined{newInt(*(*c).N)} }}
	}))

	v, c := &countValue{values.NewVariable(1)}, &coined{newInt(1)}
	stray := &strayValue{values.NewVariable(1)}
	src := &box{Any: v, Own: v, List: []any{v}, A: c, B: c,
		Odd: stray, Odds: []*strayValue{stray}}

	got, ok := adapters.MustWrap(src).Clone().Get(ctxb()).(box)
	require.True(t, ok)

	require.NotSame(t, v, got.Own)
	require.Same(t, got.Own, got.Any)
	require.Same(t, got.Own, got.List[0])
	require.NotSame(t, c, got.A)
	require.Same(t, got.A, got.B)

	// the clone of stray is of another type: it fits one place and not the other
	require.Equal(t, "stray", got.Odd.Get(ctxb()))
	require.Same(t, stray, got.Odds[0])
}

// TestNamedPointer: a pointer of a named type leads to its struct like any other.
func TestNamedPointer(t *testing.T) {
	type (
		target struct{ N *int }
		named  *target
		plainP *part
		box    struct {
			P named  `gobpm:"p"`
			Q plainP `gobpm:"q"`
		}
	)

	require.NoError(t, adapters.Register(func(v *target) data.Value {
		return coinView{Value: values.NewVariable(*v.N),
			fresh: func() any { return target{newInt(*v.N)} }}
	}))

	src := &box{P: &target{newInt(1)}, Q: &part{"a"}}
	require.Equal(t, 1, adapters.MustWrap(src.P).Get(ctxb()))

	got, ok := adapters.MustWrap(src).Clone().Get(ctxb()).(box)
	require.True(t, ok)

	*src.P.N, src.Q.Name = 2, "b"
	require.Equal(t, 1, *got.P.N)
	require.Equal(t, "a", got.Q.Name)
}

// TestEntrySharesLock: the view of an entry that is a pointer reads what another view
// writes, so the race detector finds a lock of its own.
func TestEntrySharesLock(t *testing.T) {
	type box struct {
		P *part            `gobpm:"p"`
		M map[string]*part `gobpm:"m"`
	}

	p := &part{"a"}
	rec := adapters.MustWrap(&box{P: p, M: map[string]*part{"k": p}}).(data.Record)

	entry, err := fieldOf(t, rec, "m").(data.Map).Entry(ctxb(), "k")
	require.NoError(t, err)

	name := fieldOf(t, entry.(data.Record), "name")
	direct := fieldOf(t, fieldOf(t, rec, "p").(data.Record), "name")

	var wg sync.WaitGroup

	wg.Go(func() {
		for range 100 {
			_ = name.Get(ctxb())
		}
	})
	wg.Go(func() {
		for range 100 {
			_ = direct.Update(ctxb(), "b")
		}
	})
	wg.Wait()

	require.Equal(t, "b", name.Get(ctxb()))
}

// valueWithField is a data.Value with a visible field and a hidden pointer.
type valueWithField struct {
	N      int `gobpm:"n"`
	hidden *int
}

func (v *valueWithField) Get(context.Context) any           { return "own" }
func (v *valueWithField) Update(context.Context, any) error { return nil }
func (v *valueWithField) Lock()                             {}
func (v *valueWithField) Unlock()                           {}
func (v *valueWithField) Type() string                      { return "own" }
func (v *valueWithField) Clone() data.Value                 { return nil }

// TestCloneOfWrappedValue: a data.Value that is wrapped by its fields is cloned by them
// too and not by its own Clone, which may be built on that very view.
func TestCloneOfWrappedValue(t *testing.T) {
	src := &valueWithField{N: 1, hidden: newInt(1)}

	c, ok := adapters.MustWrap(src).Clone().(data.Record)
	require.True(t, ok)

	src.N = 2
	require.Equal(t, 1, fieldOf(t, c, "n").Get(ctxb()))
}

// TestPointerHeldAsAny: a list of any keeps a pointer that is no data.Value as Go copies
// it, and a field that holds the same pointer is cloned all the same, in either order.
func TestPointerHeldAsAny(t *testing.T) {
	type box struct {
		Before []any `gobpm:"before"`
		P      *part `gobpm:"p"`
		After  []any `gobpm:"after"`
	}

	p := &part{"a"}

	got, ok := adapters.MustWrap(&box{Before: []any{p}, P: p, After: []any{p}}).
		Clone().Get(ctxb()).(box)
	require.True(t, ok)
	require.NotSame(t, p, got.P)
	require.Same(t, p, got.Before[0])
	require.Same(t, p, got.After[0])
}

// valueStruct is a data.Value with a visible field; valueRef points to it and has no
// methods.
type (
	valueStruct struct {
		data.Value
		N int
	}
	valueRef *valueStruct
	valueBox struct{ P valueRef }
)

// TestValueBehindNamedPointer: a data.Value stays itself behind a pointer without
// methods, with a table and without one.
func TestValueBehindNamedPointer(t *testing.T) {
	type tabled valueBox

	require.NoError(t, adapters.Describe(adapters.Part("P",
		func(b *tabled) *valueRef { return &b.P },
		adapters.Pointer[valueRef](adapters.Of[valueStruct]()))))

	v := &valueStruct{Value: values.NewVariable(1)}

	for _, root := range []any{&valueBox{v}, &tabled{v}} {
		require.Same(t, v, fieldOf(t, adapters.MustWrap(root).(data.Record), "P"))
	}
}

type nilValue struct{ data.Value }

// TestNilValueIsAbsent: a nil pointer of a type that is a data.Value has no value, and
// no method of it is called.
func TestNilValueIsAbsent(t *testing.T) {
	type box struct {
		V *nilValue            `gobpm:"v"`
		I data.Value           `gobpm:"i"`
		N int                  `gobpm:"n"`
		M map[string]*nilValue `gobpm:"m"`
	}

	rec := adapters.MustWrap(&box{I: (*nilValue)(nil),
		M: map[string]*nilValue{"k": nil}}).(data.Record)

	for _, name := range []string{"v", "i"} {
		_, err := rec.Field(ctxb(), name)
		require.True(t, data.IsAbsent(err), name)
	}

	_, err := fieldOf(t, rec, "m").(data.Map).Entry(ctxb(), "k")
	require.True(t, data.IsAbsent(err))

	require.ErrorContains(t, rec.SetField(ctxb(), "n", (*nilValue)(nil)),
		"isn't assignable to int")
	_ = rec.(data.Value).Clone()

	list := adapters.MustWrap(&struct{ L []*nilValue }{[]*nilValue{nil}}).(data.Record)
	_, err = fieldOf(t, list, "L").(data.Collection).GetAt(ctxb(), 0)
	require.True(t, data.IsAbsent(err))
}

// TestSharedUnderTwoTypes: an object stays shared if two types lead to it, and a ring
// through a named pointer leads back to the root.
func TestSharedUnderTwoTypes(t *testing.T) {
	type (
		ref  *part
		ref2 *part
		list []*part
		dict map[string]*part
		box  struct {
			R  ref              `gobpm:"r"`
			R2 ref2             `gobpm:"r2"`
			P  *part            `gobpm:"p"`
			L  []*part          `gobpm:"l"`
			NL list             `gobpm:"nl"`
			M  map[string]*part `gobpm:"m"`
			NM dict             `gobpm:"nm"`
			V  valueList        `gobpm:"v"`
			V2 valueList        `gobpm:"v2"`
			A  data.Value       `gobpm:"a"`
			A2 data.Value       `gobpm:"a2"`
			X  data.Value       `gobpm:"x"`
			Y  data.Value       `gobpm:"y"`
		}
	)

	p := &part{"a"}
	l, m := []*part{p}, map[string]*part{"k": p}
	v := valueList{1}
	odd := &strayValue{values.NewVariable(1)}

	got, ok := adapters.MustWrap(&box{P: p, R: p, R2: p, L: l, NL: l, M: m, NM: m,
		V: v, V2: v, A: odd, A2: odd,
		X: v, Y: listValue(v)}).Clone().Get(ctxb()).(box)
	require.True(t, ok)

	require.NotSame(t, p, got.P)
	require.Same(t, got.P, (*part)(got.R))
	require.Same(t, got.P, (*part)(got.R2))
	require.Same(t, &got.L[0], &got.NL[0])
	require.Same(t, &got.V[0], &got.V2[0])
	require.NotSame(t, &v[0], &got.V[0])
	require.Same(t, got.A, got.A2)
	require.IsType(t, valueList{}, got.X)
	require.IsType(t, listValue{}, got.Y)

	got.M["new"] = p
	require.Contains(t, got.NM, "new")
	require.NotContains(t, m, "new")

	root := &ringOfNamed{X: 1}
	root.Next = root
	c := adapters.MustWrap(root).Clone().(data.Record)
	require.NoError(t, c.SetField(ctxb(), "X", values.NewVariable(2)))
	require.Equal(t, 2,
		fieldOf(t, fieldOf(t, c, "Next").(data.Record), "X").Get(ctxb()))
}

type (
	ringRef     *ringOfNamed
	ringOfNamed struct {
		Next ringRef
		X    int
	}
)

// cell is a data.Value by its pointer, tag by itself; both have a hidden part that only
// their own Clone copies.
type (
	cell struct {
		Label int
		buf   []byte
	}
	cellRef *cell
	tag     struct{ buf []byte }
	tagRef  *tag
)

func (c *cell) Get(context.Context) any           { return string(c.buf) }
func (c *cell) Update(context.Context, any) error { return nil }
func (c *cell) Lock()                             {}
func (c *cell) Unlock()                           {}
func (c *cell) Type() string                      { return "cell" }
func (c *cell) Clone() data.Value                 { return &cell{c.Label, append([]byte{}, c.buf...)} }

func (g tag) Get(context.Context) any           { return string(g.buf) }
func (g tag) Update(context.Context, any) error { return nil }
func (g tag) Lock()                             {}
func (g tag) Unlock()                           {}
func (g tag) Type() string                      { return "tag" }
func (g tag) Clone() data.Value                 { return tag{append([]byte{}, g.buf...)} }

// textKeys and intKeys are maps that are data.Value; the clone of the first is the second.
type (
	textKeys map[string]int
	intKeys  map[int]int
)

func (textKeys) Get(context.Context) any           { return nil }
func (textKeys) Update(context.Context, any) error { return nil }
func (textKeys) Lock()                             {}
func (textKeys) Unlock()                           {}
func (textKeys) Type() string                      { return "" }
func (textKeys) Clone() data.Value                 { return intKeys{1: 1} }

func (intKeys) Get(context.Context) any           { return nil }
func (intKeys) Update(context.Context, any) error { return nil }
func (intKeys) Lock()                             {}
func (intKeys) Unlock()                           {}
func (intKeys) Type() string                      { return "" }
func (k intKeys) Clone() data.Value               { return k }

// TestValueIsClonedByItself: what a data.Value hides is cloned by its own Clone, also if a
// part that sees only the fields has met the object before, and if a pointer without
// methods leads to it. A clone of another type goes only where it fits.
func TestValueIsClonedByItself(t *testing.T) {
	type box struct {
		Ref  cellRef
		Own  *cell
		Any  []any
		Tag  tagRef
		Text data.Value
		Same textKeys
	}

	c, g, m := &cell{1, []byte("a")}, &tag{[]byte("a")}, textKeys{"k": 1}

	got, ok := adapters.MustWrap(&box{Ref: c, Own: c, Any: []any{c}, Tag: g,
		Text: m, Same: m}).Clone().Get(ctxb()).(box)
	require.True(t, ok)

	c.buf[0], g.buf[0] = 'b', 'b'

	require.Equal(t, "a", got.Own.Get(ctxb()))
	require.Same(t, got.Own, got.Any[0])
	require.Equal(t, "a", (*tag)(got.Tag).Get(ctxb()))
	require.IsType(t, intKeys{}, got.Text)
	require.Equal(t, m, got.Same)
}

// ownRing is a data.Value that is built on its own adapter and leads to itself.
type ownRing struct {
	data.Value
	Self *ownRing `gobpm:"self"`
	N    int      `gobpm:"n"`
}

func (r *ownRing) Clone() data.Value {
	got, ok := adapters.MustWrap(r).Clone().Get(ctxb()).(ownRing)
	if !ok {
		return nil
	}

	return &got
}

// TestRingOfWrappedValue: a data.Value whose Clone wraps itself, and that leads to itself,
// is cloned to its end.
func TestRingOfWrappedValue(t *testing.T) {
	r := &ownRing{N: 1}
	r.Self = r

	c, ok := adapters.MustWrap(r).Clone().(data.Record)
	require.True(t, ok)
	require.NoError(t, c.SetField(ctxb(), "n", values.NewVariable(2)))

	self, ok := fieldOf(t, c, "self").(*ownRing)
	require.True(t, ok)
	require.Equal(t, 2, self.N)
	require.Equal(t, 1, r.N)
}

// knot holds views of itself; knotD has a table.
type (
	knot struct {
		N    int                   `gobpm:"n"`
		V    data.Value            `gobpm:"v"`
		Vals []data.Value          `gobpm:"vals"`
		Map  map[string]data.Value `gobpm:"map"`
		Nums []int                 `gobpm:"nums"`
		Dict map[string]int        `gobpm:"dict"`
	}
	knotD knot
)

func init() {
	adapters.MustDescribe(
		adapters.Field("n", func(k *knotD) *int { return &k.N }),
		adapters.Part("v", func(k *knotD) *data.Value { return &k.V },
			adapters.Of[data.Value]()),
		adapters.Part("vals", func(k *knotD) *[]data.Value { return &k.Vals },
			adapters.List[[]data.Value](adapters.Of[data.Value]())),
		adapters.Part("map", func(k *knotD) *map[string]data.Value { return &k.Map },
			adapters.Map[map[string]data.Value](adapters.Of[data.Value]())),
		adapters.Part("nums", func(k *knotD) *[]int { return &k.Nums },
			adapters.List[[]int](adapters.Scalar[int]())),
		adapters.Part("dict", func(k *knotD) *map[string]int { return &k.Dict },
			adapters.Map[map[string]int](adapters.Scalar[int]())))
}

// TestCloneOfOwnViews: an object that holds views of itself, stored by an Update with a
// whole struct, is read and cloned without waiting for its own lock, and the views in the
// clone show the clone.
func TestCloneOfOwnViews(t *testing.T) {
	own := knot{N: 1, Nums: []int{1}, Dict: map[string]int{"k": 1}}
	ownD := knotD(own)
	ownD.Nums, ownD.Dict = []int{1}, map[string]int{"k": 1}

	for name, tt := range map[string]struct {
		rec  data.Record
		with func(k knot) any
		back func(v any) (knot, bool)
	}{
		"reflection": {adapters.MustWrap(&own).(data.Record),
			func(k knot) any { return k },
			func(v any) (knot, bool) { k, ok := v.(knot); return k, ok }},
		"table": {adapters.MustWrap(&ownD).(data.Record),
			func(k knot) any { return knotD(k) },
			func(v any) (knot, bool) { k, ok := v.(knotD); return knot(k), ok }},
	} {
		t.Run(name, func(t *testing.T) {
			n, nums, dict := fieldOf(t, tt.rec, "n"), fieldOf(t, tt.rec, "nums"),
				fieldOf(t, tt.rec, "dict")

			entry, err := fieldOf(t, tt.rec, "map").(data.Map).Entry(ctxb(), "none")
			require.Error(t, err)
			require.Nil(t, entry)

			require.NoError(t, tt.rec.(data.Value).Update(ctxb(), tt.with(knot{
				N: 1, V: tt.rec.(data.Value), Vals: []data.Value{n, nums, dict, nums},
				Map:  map[string]data.Value{"n": n, "all": tt.rec.(data.Value)},
				Nums: []int{1}, Dict: map[string]int{"k": 1}})))

			type result struct {
				clone data.Record
				vals  []data.Value
				dict  map[string]data.Value
				list  data.Collection
			}

			vals, m := fieldOf(t, tt.rec, "vals"), fieldOf(t, tt.rec, "map")

			var r result

			soon(t, func() {
				r.clone, _ = tt.rec.(data.Value).Clone().(data.Record)
				r.vals, _ = vals.Get(ctxb()).([]data.Value)
				r.dict, _ = m.Get(ctxb()).(map[string]data.Value)
				r.list, _ = vals.Clone().(data.Collection)
			})

			// what was cloned doesn't follow the original
			require.NoError(t, tt.rec.SetField(ctxb(), "n", values.NewVariable(2)))
			require.NoError(t, nums.(data.Collection).SetAt(ctxb(), 0, 2))
			require.NoError(t, dict.(data.Map).SetEntry(ctxb(), "k", 2))

			k, ok := tt.back(r.clone.(data.Value).Get(ctxb()))
			require.True(t, ok)

			// every view in the clone has the lock of the clone
			tt.rec.(data.Value).Lock()
			soon(t, func() {
				for _, v := range append(k.Vals, k.V, r.clone.(data.Value)) {
					_ = v.Get(ctxb())
				}
			})
			tt.rec.(data.Value).Unlock()

			for _, v := range k.Vals {
				r.clone.(data.Value).Lock()
				require.Same(t, r.clone, k.V)

				read := make(chan struct{})

				go func() {
					defer close(read)

					_ = v.Get(ctxb())
				}()

				select {
				case <-read:
					t.Error("a view in the clone has a lock of its own")
				case <-time.After(10 * time.Millisecond):
				}

				r.clone.(data.Value).Unlock()
				<-read
			}

			for _, vs := range [][]data.Value{k.Vals, r.vals} {
				require.Equal(t, 1, vs[0].Get(ctxb()))
				require.Equal(t, []int{1}, vs[1].Get(ctxb()))
				require.Equal(t, map[string]int{"k": 1}, vs[2].Get(ctxb()))
			}

			require.Equal(t, 1, r.dict["n"].Get(ctxb()))
			require.Equal(t, 4, r.list.Count())

			// a view that is held twice is cloned once, and a view of the whole object
			// shows the clone
			require.Same(t, k.Vals[1], k.Vals[3])
			require.Same(t, r.clone, k.V)
			require.Same(t, r.clone, k.Map["all"])
			require.NoError(t, r.clone.SetField(ctxb(), "n", values.NewVariable(3)))
			require.Equal(t, 3, fieldOf(t, k.V.(data.Record), "n").Get(ctxb()))
			require.Equal(t, 2, fieldOf(t, tt.rec, "n").Get(ctxb()))
		})
	}
}

// TestCloneOfOwnFrozenViews: the same for a view of a map entry, which can't be written,
// for the target of a handle and for a view of an object that leads to the root.
func TestCloneOfOwnFrozenViews(t *testing.T) {
	type (
		inner struct{ N int }
		box   struct {
			Map   map[string]inner          `gobpm:"map"`
			Lists map[string][]int          `gobpm:"lists"`
			Maps  map[string]map[string]int `gobpm:"maps"`
			Mu    *sync.Mutex               `gobpm:"mu"`
			Vals  []data.Value              `gobpm:"vals"`
		}
	)

	src := &box{Map: map[string]inner{"k": {1}}, Mu: &sync.Mutex{},
		Lists: map[string][]int{"k": {1}}, Maps: map[string]map[string]int{"k": {"a": 1}}}
	rec := adapters.MustWrap(src).(data.Record)

	entry := func(name string) data.Value {
		e, err := fieldOf(t, rec, name).(data.Map).Entry(ctxb(), "k")
		require.NoError(t, err)

		v, ok := e.(data.Value)
		require.True(t, ok)

		return v
	}

	other := adapters.MustWrap(&inner{5})

	src.Vals = []data.Value{entry("map"), fieldOf(t, rec, "mu"), other,
		fieldOf(t, entry("map").(data.Record), "N"), entry("lists"), entry("maps")}

	var c data.Value

	soon(t, func() { c = rec.(data.Value).Clone() })

	got, ok := c.Get(ctxb()).(box)
	require.True(t, ok)
	require.Equal(t, inner{1}, got.Vals[0].Get(ctxb()))
	require.Error(t, got.Vals[0].Update(ctxb(), inner{2}))
	require.Error(t, got.Vals[1].Update(ctxb(), sync.Mutex{})) //nolint:govet // refused
	require.NoError(t, got.Vals[2].Update(ctxb(), inner{6}))

	rec.(data.Value).Lock()
	soon(t, func() { _ = got.Vals[1].Get(ctxb()) }) // it has the lock of the clone
	rec.(data.Value).Unlock()

	require.Equal(t, inner{5}, other.Get(ctxb()))
	require.Equal(t, 1, got.Vals[3].Get(ctxb()))
	require.Equal(t, []int{1}, got.Vals[4].Get(ctxb()))
	require.Equal(t, map[string]int{"a": 1}, got.Vals[5].Get(ctxb()))

	for _, v := range got.Vals[3:] {
		require.Error(t, v.Update(ctxb(), v.Get(ctxb())))
	}
}

// TestCloneOfListInsideItself: a list and a map that hold their own view hold that of the
// clone in the clone.
func TestCloneOfListInsideItself(t *testing.T) {
	src := &knot{Vals: make([]data.Value, 1), Map: map[string]data.Value{}}
	rec := adapters.MustWrap(src).(data.Record)

	vals, m := fieldOf(t, rec, "vals"), fieldOf(t, rec, "map")
	src.Vals[0], src.Map["k"] = vals, m

	var list, dict data.Value

	soon(t, func() { list, dict = vals.Clone(), m.Clone() })

	el, err := list.(data.Collection).GetAt(ctxb(), 0)
	require.NoError(t, err)
	require.Same(t, list, el)

	el, err = dict.(data.Map).Entry(ctxb(), "k")
	require.NoError(t, err)
	require.Same(t, dict, el)
}

// TestCloneOfViewOfRoot: another view of the root, which a pointer has led to, shows the
// root of the clone.
func TestCloneOfViewOfRoot(t *testing.T) {
	type box struct {
		N    int        `gobpm:"n"`
		Self *box       `gobpm:"self"`
		V    data.Value `gobpm:"v"`
	}

	src := &box{N: 1}
	src.Self = src

	rec := adapters.MustWrap(src).(data.Record)
	src.V = fieldOf(t, rec, "self")

	var c data.Record

	soon(t, func() { c, _ = rec.(data.Value).Clone().(data.Record) })

	require.NoError(t, c.SetField(ctxb(), "n", values.NewVariable(2)))
	require.Equal(t, 2, fieldOf(t, fieldOf(t, c, "v").(data.Record), "n").Get(ctxb()))
	require.Equal(t, 1, src.N)
}

// soon fails if f waits for a lock for ever.
func soon(t *testing.T, f func()) {
	t.Helper()

	ended := make(chan struct{})

	go func() {
		defer close(ended)

		f()
	}()

	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("it waits for the lock of its own object")
	}
}

// forwarding passes every call on.
type forwarding struct{ data.Value }

// TestMergeOfRing: a map that contains itself isn't merged into a ring of structs without
// end, while a deep one is.
func TestMergeOfRing(t *testing.T) {
	type node struct {
		Next *node `gobpm:"next"`
		N    int   `gobpm:"n"`
	}

	n := &node{}
	n.Next = n

	ring := map[string]any{}
	ring["next"] = ring

	err := adapters.MustWrap(n).Update(ctxb(), ring)
	require.ErrorContains(t, err, ".next.next")
	require.ErrorContains(t, err, "contains itself")

	// a value of the host that passes the Update on doesn't start the count again
	type holder struct {
		Next data.Value `gobpm:"next"`
	}

	h := &holder{}
	h.Next = forwarding{adapters.MustWrap(h)}
	require.ErrorContains(t, h.Next.Update(ctxb(), ring), "contains itself")

	deep := map[string]any{"n": 7}
	for range data.MaxDepth {
		deep = map[string]any{"next": deep}
	}

	require.NoError(t, adapters.MustWrap(n).Update(ctxb(), deep))
	require.Equal(t, 7, n.N)
	require.Error(t, adapters.MustWrap(n).Update(ctxb(), map[string]any{"next": deep}))
}

// TestFactoryOfOneField: a field whose type has a factory is cloned by it, also if another
// field has cloned the same value by its own Clone.
func TestFactoryOfOneField(t *testing.T) {
	type (
		seen interface{ data.Value }
		box  struct {
			A data.Value
			B seen
			C seen
		}
	)

	require.NoError(t, adapters.Register(func(*seen) data.Value {
		return coinView{Value: values.NewVariable(1),
			fresh: func() any { return seen(values.NewVariable("made")) }}
	}))

	v := &countValue{values.NewVariable(1)}

	got, ok := adapters.MustWrap(&box{A: v, B: v, C: v}).Clone().Get(ctxb()).(box)
	require.True(t, ok)
	require.Equal(t, 1, got.A.Get(ctxb()))

	made, ok := got.B.Get(ctxb()).(data.Value)
	require.True(t, ok)
	require.Equal(t, "made", made.Get(ctxb()))
}

// TestDiffOfUnreadable: a value that its factory can't show isn't absent: a diff names
// it and doesn't take it for an added one.
func TestDiffOfUnreadable(t *testing.T) {
	type (
		sign int
		box  struct {
			S sign `gobpm:"s"`
		}
	)

	require.NoError(t, adapters.Register(func(s *sign) data.Value {
		if *s < 0 {
			return nil
		}

		return values.NewVariable(int(*s))
	}))

	got, err := data.DiffValues("b", adapters.MustWrap(&box{-1}), adapters.MustWrap(&box{1}))
	require.ErrorContains(t, err, `"b.s"`)
	require.Nil(t, got)
}
