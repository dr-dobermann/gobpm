package adapters_test

import (
	"strconv"
	"testing"

	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/adapters"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/stretchr/testify/require"
)

// coin has a factory whose view clones the pointer inside. late gets such a factory
// only after a struct with a field of this type has been wrapped; without one it is a
// scalar to a path.
type (
	coin struct{ P *int }
	late [1]*int
)

type coinView struct {
	data.Value
	fresh func() any
}

func (v coinView) Clone() data.Value { return values.NewVariable(v.fresh()) }

// The elements that hold a part a path can enter one level deeper.
type (
	inRef   struct{ In struct{ Ref *part } }
	inList  struct{ In struct{ List []int } }
	inMap   struct{ In struct{ Map map[string]int } }
	inValue struct{ In struct{ Value data.Value } }
	inCoin  struct{ In struct{ Coin coin } }
	inLate  struct{ In struct{ Late late } }
)

// pair holds elements of one type in a list and in a map.
type pair[E any] struct {
	L []E          `gobpm:"l"`
	M map[string]E `gobpm:"m"`
}

// checkDetached clones a list and a map of the element that make builds, changes what
// touch reaches in the originals, and expects see to find the old value in the clones.
func checkDetached[E any](
	t *testing.T, name string, make func() E, touch func(e *E), see func(e E) any,
) {
	t.Helper()

	t.Run(name, func(t *testing.T) {
		src := &pair[E]{L: []E{make(), make()}, M: map[string]E{"k": make()}}
		want := see(make())

		v, err := adapters.Wrap(src)
		require.NoError(t, err)

		got, ok := v.Clone().Get(ctxb()).(pair[E])
		require.True(t, ok)

		touch(&src.L[1])

		e := src.M["k"]
		touch(&e)
		src.M["k"] = e

		require.NotEqual(t, want, see(src.L[1]))
		require.NotEqual(t, want, see(src.M["k"]))

		require.Len(t, got.L, 2)
		require.Len(t, got.M, 1)
		require.Equal(t, want, see(got.L[0]))
		require.Equal(t, want, see(got.L[1]))
		require.Equal(t, want, see(got.M["k"]))
	})
}

func newInt(n int) *int { return &n }

// TestCloneOfElements (SRD-098 T-2): what a clone of a list and of a map detaches
// depends on what an element can hold, at every depth.
func TestCloneOfElements(t *testing.T) {
	require.NoError(t, adapters.Register(func(c *coin) data.Value {
		return coinView{Value: values.NewVariable(*c),
			fresh: func() any { return coin{newInt(*c.P)} }}
	}))

	get := func(v data.Value) any { return v.Get(ctxb()) }
	set := func(v data.Value) { _ = v.Update(ctxb(), 2) }

	checkDetached(t, "plain", func() part { return part{"a"} },
		func(p *part) { p.Name = "b" }, func(p part) any { return p.Name })
	checkDetached(t, "scalar", func() int { return 1 },
		func(n *int) { *n = 2 }, func(n int) any { return n })
	checkDetached(t, "pointer", func() *part { return &part{"a"} },
		func(p **part) { (*p).Name = "b" }, func(p *part) any { return p.Name })
	checkDetached(t, "list", func() []int { return []int{1} },
		func(l *[]int) { (*l)[0] = 2 }, func(l []int) any { return l[0] })
	checkDetached(t, "map", func() map[string]int { return map[string]int{"n": 1} },
		func(m *map[string]int) { (*m)["n"] = 2 },
		func(m map[string]int) any { return m["n"] })
	checkDetached(t, "value", func() data.Value { return values.NewVariable(1) },
		func(v *data.Value) { set(*v) }, get)
	checkDetached(t, "any", func() any { return values.NewVariable(1) },
		func(v *any) { set((*v).(data.Value)) },
		func(v any) any { return get(v.(data.Value)) })
	checkDetached(t, "factory", func() coin { return coin{newInt(1)} },
		func(c *coin) { *c.P = 2 }, func(c coin) any { return *c.P })

	checkDetached(t, "deeper pointer",
		func() (e inRef) { e.In.Ref = &part{"a"}; return e },
		func(e *inRef) { e.In.Ref.Name = "b" },
		func(e inRef) any { return e.In.Ref.Name })
	checkDetached(t, "deeper list",
		func() (e inList) { e.In.List = []int{1}; return e },
		func(e *inList) { e.In.List[0] = 2 },
		func(e inList) any { return e.In.List[0] })
	checkDetached(t, "deeper map",
		func() (e inMap) { e.In.Map = map[string]int{"n": 1}; return e },
		func(e *inMap) { e.In.Map["n"] = 2 },
		func(e inMap) any { return e.In.Map["n"] })
	checkDetached(t, "deeper value",
		func() (e inValue) { e.In.Value = values.NewVariable(1); return e },
		func(e *inValue) { set(e.In.Value) },
		func(e inValue) any { return get(e.In.Value) })
	checkDetached(t, "deeper factory",
		func() (e inCoin) { e.In.Coin = coin{newInt(1)}; return e },
		func(e *inCoin) { *e.In.Coin.P = 2 },
		func(e inCoin) any { return *e.In.Coin.P })
}

// TestCloneAfterLateFactory (SRD-098 T-2): a factory registered after a type was
// walked is asked for by the clone of a list of that type.
func TestCloneAfterLateFactory(t *testing.T) {
	src := &pair[inLate]{L: []inLate{{}}}
	src.L[0].In.Late[0] = newInt(1)

	v, err := adapters.Wrap(src)
	require.NoError(t, err)

	_ = v.Clone() // walks inLate while late has no factory

	require.NoError(t, adapters.Register(func(l *late) data.Value {
		return coinView{Value: values.NewVariable(*l),
			fresh: func() any { return late{newInt(*l[0])} }}
	}))

	got, ok := v.Clone().Get(ctxb()).(pair[inLate])
	require.True(t, ok)

	*src.L[0].In.Late[0] = 2

	require.Equal(t, 1, *got.L[0].In.Late[0])
}

// TestDiffAllocations (SRD-098 T-12) bounds what the comparison of two equal lists
// costs, which is what a commit of unchanged data does.
func TestDiffAllocations(t *testing.T) {
	v := adapters.MustWrap(benchData(1000))
	fresh := v.Clone()

	n := testing.AllocsPerRun(5, func() {
		if cc, err := data.DiffValues("order", v, fresh); err != nil || len(cc) != 0 {
			t.Fatal(cc, err)
		}
	})

	require.LessOrEqual(t, n, 15_000.0)
}

// TestCloneOfPlainMapAllocations (SRD-098 T-2): plain entries are copied without a
// box for each: key and value of 1000 entries, and little more.
//
// A list has no such test: the walk over plain elements costs it only time, which
// BenchmarkClone shows.
func TestCloneOfPlainMapAllocations(t *testing.T) {
	m := make(map[string]part, 1000)
	for i := range 1000 {
		m[strconv.Itoa(i)] = part{"a"}
	}

	v := adapters.MustWrap(&m)

	require.Less(t, testing.AllocsPerRun(5, func() { _ = v.Clone() }), 2500.0)
}
