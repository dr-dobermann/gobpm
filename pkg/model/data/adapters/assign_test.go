package adapters_test

import (
	"context"
	"sync"
	"testing"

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
		held = *countValue
		box  struct {
			L []held          `gobpm:"l"`
			M map[string]held `gobpm:"m"`
		}
	)

	v := &countValue{values.NewVariable(1)}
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
