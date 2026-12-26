package adapters_test

import (
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/adapters"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/stretchr/testify/require"
)

type part struct {
	Name string `gobpm:"name"`
}

type tree struct {
	Self  *tree            `gobpm:"self"`
	One   *part            `gobpm:"one"`
	Again *part            `gobpm:"again"`
	List  []*part          `gobpm:"list"`
	Map   map[string]*part `gobpm:"map"`
	Any   data.Value       `gobpm:"any"`
	Mu    *sync.Mutex      `gobpm:"mu"`
}

// TestCloneSharesNothing (FIX-043): a clone of a wrapped struct shares nothing a path can
// reach, so a later change of the original shows in the diff.
func TestCloneSharesNothing(t *testing.T) {
	src := &tree{
		One:  &part{"one"},
		List: []*part{{"l0"}, nil},
		Map:  map[string]*part{"k": {"m"}, "none": nil},
		Any:  values.NewArray(1),
		Mu:   &sync.Mutex{},
	}
	src.Again = src.One

	v, err := adapters.Wrap(src)
	require.NoError(t, err)

	c := v.Clone()

	diff, err := data.DiffValues("t", c, v)
	require.NoError(t, err)
	require.Empty(t, diff)

	src.One.Name = "x"
	src.List[0].Name = "x"
	src.Map["k"].Name = "x"
	require.NoError(t, src.Any.Update(ctxb(), []int{2}))

	diff, err = data.DiffValues("t", c, v)
	require.NoError(t, err)

	paths := make([]string, 0, len(diff))
	for _, ch := range diff {
		paths = append(paths, ch.Path)
	}

	require.ElementsMatch(t, []string{
		"t.one.name", "t.again.name", "t.list[0].name",
		`t.map["k"].name`, "t.any[0]",
	}, paths)

	got, ok := c.Get(ctxb()).(tree)
	require.True(t, ok)
	require.Same(t, got.One, got.Again) // shared inside stays shared inside
	require.Same(t, src.Mu, got.Mu)     // a handle is not copied
	require.Nil(t, got.Self)
	require.Nil(t, got.List[1])
}

// TestCloneSharesNothingInRing (FIX-043): the clone of a ring is a ring of its own.
func TestCloneSharesNothingInRing(t *testing.T) {
	src := &tree{}
	src.Self = src

	v, err := adapters.Wrap(src)
	require.NoError(t, err)

	got, ok := v.Clone().Get(ctxb()).(tree)
	require.True(t, ok)
	require.NotSame(t, src, got.Self)
	require.Same(t, got.Self, got.Self.Self)
}

type names []string

type shapes struct {
	Named   names           `gobpm:"named"`
	Structs map[string]part `gobpm:"structs"`
	Boxed   boxed           `gobpm:"boxed"`
	Lost    lost            `gobpm:"lost"`
}

// boxed is Register-ed with a view whose Get gives the Go type back; the view
// of lost doesn't.
type boxed struct{ P *int }

type lost struct{ P *int }

type boxedView struct{ data.Value }

func (v boxedView) Clone() data.Value {
	n := *v.Get(ctxb()).(boxed).P

	return boxedView{values.NewVariable(boxed{P: &n})}
}

// TestCloneOfRegisteredType (FIX-043): a registered type is cloned through its
// view; one whose view doesn't give the Go type back stays as Go assigns it.
func TestCloneOfRegisteredType(t *testing.T) {
	require.NoError(t, adapters.Register(func(b *boxed) data.Value {
		return boxedView{values.NewVariable(*b)}
	}))
	require.NoError(t, adapters.Register(func(*lost) data.Value {
		return values.NewVariable("lost")
	}))

	one, two := 1, 2
	src := &shapes{
		Named:   names{"a"},
		Structs: map[string]part{"k": {"m"}},
		Boxed:   boxed{&one},
		Lost:    lost{&two},
	}

	v, err := adapters.Wrap(src)
	require.NoError(t, err)

	got, ok := v.Clone().Get(ctxb()).(shapes)
	require.True(t, ok)

	src.Named[0] = "x"
	src.Structs["k"] = part{"x"}
	one = 99

	require.Equal(t, names{"a"}, got.Named)
	require.Equal(t, part{"m"}, got.Structs["k"])
	require.Equal(t, 1, *got.Boxed.P)
	require.Same(t, src.Lost.P, got.Lost.P)
}

// TestSliceShortenedByHost (FIX-043): the view reads the slice as it is now; a
// host that shortened it causes an error and not a panic.
func TestSliceShortenedByHost(t *testing.T) {
	o, col := itemsOf(t)

	o.Items = o.Items[:1]
	_, err := col.GetAt(ctxb(), 1)
	require.True(t, data.IsAbsent(err))
	require.Len(t, col.Get(ctxb()), 1)

	o.Items = nil
	_, err = col.GetAt(ctxb(), 0)
	require.True(t, data.IsAbsent(err))
	require.Equal(t, []Item{}, col.Get(ctxb()))

	require.NoError(t, col.Update(ctxb(), []Item{{SKU: "new"}}))
	require.Equal(t, "new", o.Items[0].SKU)
}

type twins struct {
	A int `gobpm:"same"`
	B int `gobpm:"same"`
}

type noView struct{ N int }

// TestCloneOfClosedParts (FIX-043): a part no path can enter — its type can't be
// adapted, or its view is nil — is copied as Go assigns it.
func TestCloneOfClosedParts(t *testing.T) {
	require.NoError(t, adapters.Register(func(*noView) data.Value { return nil }))

	type holder struct {
		Two  twins  `gobpm:"two"`
		None noView `gobpm:"none"`
	}

	v, err := adapters.Wrap(&holder{Two: twins{1, 2}, None: noView{3}})
	require.NoError(t, err)
	require.Equal(t, holder{Two: twins{1, 2}, None: noView{3}},
		v.Clone().Get(ctxb()))
}

// TestSliceOfValuesIsDetached (FIX-043): Get and Update of a wrapped slice share
// no data.Value with the host.
func TestSliceOfValuesIsDetached(t *testing.T) {
	type bag struct {
		Vals []data.Value `gobpm:"vals"`
	}

	inner := values.NewVariable(1)

	v, err := adapters.Wrap(&bag{Vals: []data.Value{inner, nil}})
	require.NoError(t, err)
	vals, err := v.(data.Record).Field(ctxb(), "vals")
	require.NoError(t, err)

	got, ok := vals.Get(ctxb()).([]data.Value)
	require.True(t, ok)
	require.Nil(t, got[1])

	other := values.NewVariable(5)
	require.NoError(t, vals.Update(ctxb(), []data.Value{other}))

	require.NoError(t, inner.Update(ctxb(), 99))
	require.NoError(t, other.Update(ctxb(), 99))
	require.Equal(t, 1, got[0].Get(ctxb()))

	el, err := vals.(data.Collection).GetAt(ctxb(), 0)
	require.NoError(t, err)
	require.Equal(t, 5, el.(data.Value).Get(ctxb()))
}

// TestValuesHeldAsAny (FIX-043): a data.Value in a slice or a map of type
// any is reachable by a path, so neither a clone nor Get shares it.
func TestValuesHeldAsAny(t *testing.T) {
	type box struct {
		L []any          `gobpm:"l"`
		M map[string]any `gobpm:"m"`
	}

	inner := values.NewVariable(1)
	live := adapters.MustWrap(&box{L: []any{inner, 7, nil},
		M: map[string]any{"k": inner, "n": 7}})
	part := func(name string) data.Value {
		v, err := live.(data.Record).Field(ctxb(), name)
		require.NoError(t, err)

		return v
	}

	clone := live.Clone()
	list, ok := part("l").Get(ctxb()).([]any)
	require.True(t, ok)
	m, ok := part("m").Get(ctxb()).(map[string]any)
	require.True(t, ok)

	fresh := values.NewVariable(5)
	require.NoError(t, part("m").Update(ctxb(), map[string]any{"f": fresh}))
	require.NoError(t, fresh.Update(ctxb(), 99))
	require.Equal(t, 5, part("m").Get(ctxb()).(map[string]any)["f"].(data.Value).
		Get(ctxb()))

	require.NoError(t, inner.Update(ctxb(), 99))
	require.Equal(t, 1, list[0].(data.Value).Get(ctxb()))
	require.Equal(t, []any{7, nil}, list[1:])
	require.Equal(t, 1, m["k"].(data.Value).Get(ctxb()))
	require.Equal(t, 7, m["n"])

	held, ok := clone.Get(ctxb()).(box)
	require.True(t, ok)
	require.Equal(t, 1, held.L[0].(data.Value).Get(ctxb()))
	require.Equal(t, 1, held.M["k"].(data.Value).Get(ctxb()))
}

// TestStructWithoutFieldsIsScalar (FIX-043): a path can't enter a time.Time, so
// it is a scalar: its change is reported, and it is no composite value.
func TestStructWithoutFieldsIsScalar(t *testing.T) {
	type visit struct {
		At time.Time `gobpm:"at"`
	}

	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	was := adapters.MustWrap(&visit{at})
	now := adapters.MustWrap(&visit{at.Add(time.Hour)})

	got, err := data.DiffValues("v", was, now)
	require.NoError(t, err)
	require.Equal(t, []data.Change{{Path: "v.at", Type: data.ValueUpdated}}, got)

	got, err = data.DiffValues("v", was, was.Clone())
	require.NoError(t, err)
	require.Empty(t, got)

	shape, err := data.SchemaAt(ctxb(), was, "")
	require.NoError(t, err)
	require.Equal(t,
		[]data.FieldInfo{{Name: "at", Kind: "scalar", Type: "time.Time"}}, shape)

	require.False(t, data.IsComposite(adapters.MustWrap(&at)))
	require.True(t, data.IsComposite(values.EmptyRecord()))
}

// TestViewStoredInItsStruct (FIX-043): a view may be stored in the struct it looks
// into. It shares the lock of the struct, so each write takes a clone of it before
// the lock; nothing blocks, and the stored value doesn't follow the original.
func TestViewStoredInItsStruct(t *testing.T) {
	type bag struct {
		M    map[string]data.Value `gobpm:"m"`
		One  data.Value            `gobpm:"one"`
		Vals []data.Value          `gobpm:"vals"`
		Ints []int                 `gobpm:"ints"`
		N    int                   `gobpm:"n"`
	}

	for name, write := range map[string]func(b data.Record, n data.Value) error{
		"slice Update": func(b data.Record, n data.Value) error {
			return fieldOf(t, b, "vals").Update(ctxb(), []data.Value{n})
		},
		"slice Add": func(b data.Record, n data.Value) error {
			return fieldOf(t, b, "vals").(data.Collection).Add(ctxb(), n)
		},
		"slice SetAt": func(b data.Record, n data.Value) error {
			return fieldOf(t, b, "vals").(data.Collection).SetAt(ctxb(), 0, n)
		},
		"slice Insert": func(b data.Record, n data.Value) error {
			return fieldOf(t, b, "vals").(data.Collection).Insert(ctxb(), n, 0)
		},
		"scalar SetAt": func(b data.Record, n data.Value) error {
			return fieldOf(t, b, "ints").(data.Collection).SetAt(ctxb(), 0, n)
		},
		"map Update": func(b data.Record, n data.Value) error {
			return fieldOf(t, b, "m").Update(ctxb(), map[string]data.Value{"k": n})
		},
		"map SetEntry": func(b data.Record, n data.Value) error {
			return fieldOf(t, b, "m").(data.Map).SetEntry(ctxb(), "k", n)
		},
		"SetField": func(b data.Record, n data.Value) error {
			return b.SetField(ctxb(), "one", n)
		},
		"the struct itself": func(b data.Record, _ data.Value) error {
			return b.SetField(ctxb(), "one", b)
		},
		"record Update": func(b data.Record, n data.Value) error {
			return b.Update(ctxb(), map[string]any{
				"one": n, "vals": []data.Value{n},
				"m": map[string]data.Value{"k": n},
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			live := adapters.MustWrap(&bag{N: 1})
			b, ok := live.(data.Record)
			require.True(t, ok)

			ended := make(chan error, 1)

			go func() {
				err := write(b, fieldOf(t, b, "n"))
				live.Clone()
				ended <- err
			}()

			select {
			case err := <-ended:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("the write blocks on the lock of its own struct")
			}
		})
	}
}

func fieldOf(t *testing.T, r data.Record, name string) data.Value {
	t.Helper()

	v, err := r.Field(ctxb(), name)
	require.NoError(t, err)

	return v
}

// TestPointerToOpaqueStruct (FIX-043): a *time.Time is data, so a clone gets its
// own; a *sync.Mutex is shared by the clones, so a write through it is refused.
func TestPointerToOpaqueStruct(t *testing.T) {
	type job struct {
		At  *time.Time    `gobpm:"at"`
		Mu  *sync.Mutex   `gobpm:"mu"`
		Mus []*sync.Mutex `gobpm:"mus"`
	}

	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	was := at
	mu := &sync.Mutex{}

	live, ok := adapters.MustWrap(
		&job{At: &at, Mu: mu, Mus: []*sync.Mutex{mu}}).(data.Record)
	require.True(t, ok)
	clone, ok := live.Clone().(data.Record)
	require.True(t, ok)

	require.NoError(t, fieldOf(t, clone, "at").Update(ctxb(), at.Add(time.Hour)))
	require.Equal(t, was, at)

	got, err := data.DiffValues("j", live, clone)
	require.NoError(t, err)
	require.Equal(t, []data.Change{{Path: "j.at", Type: data.ValueUpdated}}, got)

	el, err := fieldOf(t, clone, "mus").(data.Collection).GetAt(ctxb(), 0)
	require.NoError(t, err)

	empty := reflect.ValueOf(&sync.Mutex{}).Elem().Interface()
	for _, v := range []data.Value{fieldOf(t, clone, "mu"),
		fieldOf(t, clone, "mu").Clone(), el.(data.Value)} {
		require.ErrorContains(t, v.Update(ctxb(), empty), "shared by the clones")
	}
}

// TestSetPathCreatesInStruct (FIX-043): a wrapped struct keeps a clone of what it is
// given, so a path that creates its parents writes into what the struct holds.
func TestSetPathCreatesInStruct(t *testing.T) {
	type bag struct {
		M    map[string]data.Value `gobpm:"m"`
		Any  map[string]any        `gobpm:"any"`
		Vals []data.Value          `gobpm:"vals"`
	}

	require.NoError(t, data.CreateDefaultStates())

	b := &bag{}
	live := adapters.MustWrap(b)

	for _, path := range []string{
		`m["k"].price`, `m["k"].tags[0]`, `any["k"].in["x"].n`,
		"vals[0].price", "vals[1][0].n",
	} {
		require.NoError(t, values.SetPath(ctxb(), live, path, values.NewVariable(7)))

		got, err := data.ResolvePath(ctxb(), "b."+path,
			func(string) (data.Data, error) {
				return data.ReadyValueParameter("b", live)
			})
		require.NoError(t, err, path)
		require.Equal(t, 7, got.Value().Get(ctxb()), path)
	}

	require.Len(t, b.Vals, 2)
}

// TestPointerToRegisteredType (FIX-043): behind a pointer a registered type is read
// through its factory and cloned, as it is without one; it is no handle.
func TestPointerToRegisteredType(t *testing.T) {
	require.NoError(t, adapters.Register(func(b *boxed) data.Value {
		return boxedView{values.NewVariable(*b)}
	}))

	type job struct {
		M    map[string]*boxed `gobpm:"m"`
		One  *boxed            `gobpm:"one"`
		List []*boxed          `gobpm:"list"`
	}

	n := func() *boxed { v := 1; return &boxed{&v} }
	src := &job{One: n(), List: []*boxed{n()}, M: map[string]*boxed{"k": n()}}
	live, ok := adapters.MustWrap(src).(data.Record)
	require.True(t, ok)

	require.IsType(t, boxedView{}, fieldOf(t, live, "one"))

	el, err := fieldOf(t, live, "list").(data.Collection).GetAt(ctxb(), 0)
	require.NoError(t, err)
	require.IsType(t, boxedView{}, el)

	got, ok := live.Clone().Get(ctxb()).(job)
	require.True(t, ok)

	for _, b := range []*boxed{src.One, src.List[0], src.M["k"]} {
		*b.P = 99
	}

	for _, b := range []*boxed{got.One, got.List[0], got.M["k"]} {
		require.Equal(t, 1, *b.P)
	}
}

type blind struct{ N int }

// TestFactoryWithoutView (FIX-043 T-37): a registered factory that returns nil is an
// error wherever its value is read, and nothing calls a method of the missing view.
func TestFactoryWithoutView(t *testing.T) {
	require.NoError(t, adapters.Register(func(*blind) data.Value { return nil }))

	type holder struct {
		Map   map[string]blind  `gobpm:"map"`
		PMap  map[string]*blind `gobpm:"pmap"`
		Ptr   *blind            `gobpm:"ptr"`
		List  []blind           `gobpm:"list"`
		PList []*blind          `gobpm:"plist"`
		One   blind             `gobpm:"one"`
	}

	src := &holder{
		Map: map[string]blind{"k": {1}}, PMap: map[string]*blind{"k": {1}},
		Ptr: &blind{1}, List: []blind{{1}}, PList: []*blind{{1}},
	}

	live, ok := adapters.MustWrap(src).(data.Record)
	require.True(t, ok)

	for _, name := range []string{"one", "ptr"} {
		_, err := live.Field(ctxb(), name)
		require.ErrorContains(t, err, "blind", name)
	}

	for _, name := range []string{"list", "plist"} {
		_, err := fieldOf(t, live, name).(data.Collection).GetAt(ctxb(), 0)
		require.ErrorContains(t, err, "blind", name)
	}

	for _, name := range []string{"map", "pmap"} {
		_, err := fieldOf(t, live, name).(data.Map).Entry(ctxb(), "k")
		require.ErrorContains(t, err, "blind", name)
	}

	_, err := adapters.Wrap(&blind{1})
	require.ErrorContains(t, err, "blind")

	got, ok := live.Clone().Get(ctxb()).(holder)
	require.True(t, ok)
	require.Same(t, src.Ptr, got.Ptr)
}

// TestPointerToTypeThatCannotBeCloned (FIX-043 T-37): behind a pointer, a value its
// factory can't clone stays shared as a whole; it isn't copied halfway.
func TestPointerToTypeThatCannotBeCloned(t *testing.T) {
	require.NoError(t, adapters.Register(func(*lost) data.Value {
		return values.NewVariable("lost")
	}))

	type job struct {
		M    map[string]*lost `gobpm:"m"`
		One  *lost            `gobpm:"one"`
		List []*lost          `gobpm:"list"`
	}

	src := &job{One: &lost{}, List: []*lost{{}}, M: map[string]*lost{"k": {}}}

	got, ok := adapters.MustWrap(src).Clone().Get(ctxb()).(job)
	require.True(t, ok)

	require.Same(t, src.One, got.One)
	require.Same(t, src.List[0], got.List[0])
	require.Same(t, src.M["k"], got.M["k"])
}

// TestMapEntryBehindPointer (FIX-043 T-37): the view of a map entry that is a
// pointer can't be written, but follows the host's struct.
func TestMapEntryBehindPointer(t *testing.T) {
	type job struct {
		M map[string]*part `gobpm:"m"`
	}

	src := &job{M: map[string]*part{"k": {"old"}}}
	live, ok := adapters.MustWrap(src).(data.Record)
	require.True(t, ok)

	got, err := fieldOf(t, live, "m").(data.Map).Entry(ctxb(), "k")
	require.NoError(t, err)

	entry, ok := got.(data.Value)
	require.True(t, ok)
	require.Error(t, entry.Update(ctxb(), part{"new"}))

	*src.M["k"] = part{"changed"}
	require.Equal(t, part{"changed"}, entry.Get(ctxb()))
}
