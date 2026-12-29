package adapters_test

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	gen "github.com/dr-dobermann/gobpm/internal/adaptergen/testdata/shapes"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/adapters"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/stretchr/testify/require"
)

// The two lines are the same but for their names; only the second has a table.
type (
	reflLine struct {
		SKU   string `gobpm:"sku"`
		Price int    `gobpm:"price"`
	}
	descLine struct {
		SKU   string `gobpm:"sku"`
		Price int    `gobpm:"price"`
	}
)

// goods has a field of every shape. goods[reflLine] is read by reflection,
// goods[descLine] has the table below, and goods[gen.Line] the one that the generator
// has written.
type (
	goods[L any] = gen.Goods[L]
	rates        = gen.Rates
	code         = gen.Code
)

func init() {
	adapters.MustDescribe(
		adapters.Field("sku", func(l *descLine) *string { return &l.SKU }),
		adapters.Field("price", func(l *descLine) *int { return &l.Price }))

	type g = goods[descLine]

	line := adapters.Of[descLine]()

	adapters.MustDescribe(
		adapters.Field("id", func(v *g) *string { return &v.ID }),
		adapters.Field("total", func(v *g) *int { return &v.Total }),
		adapters.Part("named", func(v *g) *gen.Names { return &v.Named },
			adapters.List[gen.Names](adapters.Scalar[string]())),
		adapters.Part("lines", func(v *g) *[]descLine { return &v.Lines },
			adapters.List[[]descLine](line)),
		adapters.Part("ptrs", func(v *g) *[]*descLine { return &v.Ptrs },
			adapters.List[[]*descLine](adapters.Pointer[*descLine](line))),
		adapters.Part("nest", func(v *g) *[][]int { return &v.Nest },
			adapters.List[[][]int](adapters.List[[]int](adapters.Scalar[int]()))),
		adapters.Part("rates", func(v *g) *map[string]float64 { return &v.Rates },
			adapters.Map[map[string]float64](adapters.Scalar[float64]())),
		adapters.Part("book", func(v *g) *map[code]descLine { return &v.Book },
			adapters.Map[map[code]descLine](line)),
		adapters.Part("pbook", func(v *g) *map[string]*descLine { return &v.PBook },
			adapters.Map[map[string]*descLine](adapters.Pointer[*descLine](line))),
		adapters.Part("deep", func(v *g) *map[string][]descLine { return &v.Deep },
			adapters.Map[map[string][]descLine](adapters.List[[]descLine](line))),
		adapters.Part("maps", func(v *g) *map[string]rates { return &v.Maps },
			adapters.Map[map[string]rates](adapters.Map[rates](adapters.Scalar[int]()))),
		adapters.Part("extra", func(v *g) *data.Value { return &v.Extra },
			adapters.Of[data.Value]()),
		adapters.Part("none", func(v *g) *data.Value { return &v.None },
			adapters.Of[data.Value]()),
		adapters.Part("vals", func(v *g) *[]data.Value { return &v.Vals },
			adapters.List[[]data.Value](adapters.Of[data.Value]())),
		adapters.Part("vmap", func(v *g) *map[string]data.Value { return &v.VMap },
			adapters.Map[map[string]data.Value](adapters.Of[data.Value]())),
		adapters.Field("any", func(v *g) *any { return &v.Any }),
		adapters.Part("anys", func(v *g) *[]any { return &v.Anys },
			adapters.List[[]any](adapters.Scalar[any]())),
		adapters.Part("anymap", func(v *g) *map[string]any { return &v.AnyMap },
			adapters.Map[map[string]any](adapters.Scalar[any]())),
		adapters.Part("sub", func(v *g) *descLine { return &v.Sub }, line),
		adapters.Part("ship", func(v *g) **descLine { return &v.Ship },
			adapters.Pointer[*descLine](line)),
		adapters.Part("noship", func(v *g) **descLine { return &v.NoShip },
			adapters.Pointer[*descLine](line)),
		adapters.Field("at", func(v *g) *time.Time { return &v.At }),
		adapters.Part("atp", func(v *g) **time.Time { return &v.AtP },
			adapters.Pointer[*time.Time](adapters.Scalar[time.Time]())),
		adapters.Part("mu", func(v *g) **sync.Mutex { return &v.Mu },
			adapters.Pointer[*sync.Mutex](adapters.Scalar[sync.Mutex]())),
		adapters.Field("num", func(v *g) **int { return &v.Num }),
		adapters.Part("self", func(v *g) **g { return &v.Self },
			adapters.Pointer[*g](adapters.Of[g]())),
		adapters.Part("nolist", func(v *g) *[]int { return &v.NoList },
			adapters.List[[]int](adapters.Scalar[int]())),
		adapters.Part("nomap", func(v *g) *map[string]int { return &v.NoMap },
			adapters.Map[map[string]int](adapters.Scalar[int]())))
}

// newGoods builds the same goods for both lines.
func newGoods[L any](line func(sku string, price int) L) *goods[L] {
	l := func(sku string) L { return line(sku, 5) }
	p := func(sku string) *L { v := l(sku); return &v }
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	g := &goods[L]{
		ID: "o-1", Total: 7, Named: gen.Names{"a", "b"},
		Lines: []L{l("l0"), l("l1")}, Ptrs: []*L{p("p0"), nil},
		Nest: [][]int{{1, 2}, nil}, Rates: map[string]float64{"k": 1.5, "l": 2},
		Book: map[code]L{"k": l("b")}, PBook: map[string]*L{"k": p("pb"), "l": nil},
		Deep:  map[string][]L{"k": {l("d")}},
		Maps:  map[string]rates{"k": {"k": 1}},
		Extra: values.MustRecord(values.F("note", values.NewVariable("x"))),
		Vals:  []data.Value{values.NewVariable(1), nil},
		VMap:  map[string]data.Value{"k": values.NewVariable(1), "l": nil},
		Any:   3, Anys: []any{1, values.NewVariable(2), nil},
		AnyMap: map[string]any{"k": 1, "l": values.NewVariable(2)},
		Sub:    l("s"), Ship: p("sh"), At: at, AtP: &at, Mu: &sync.Mutex{},
		Num: newInt(4), Self: &goods[L]{ID: "inner", Lines: []L{l("i")}},
		Secret: "secret",
	}
	g.Hide(1)

	return g
}

func reflGoods() *goods[reflLine] {
	return newGoods(func(s string, p int) reflLine { return reflLine{s, p} })
}

func descGoods() *goods[descLine] {
	return newGoods(func(s string, p int) descLine { return descLine{s, p} })
}

var (
	addresses = regexp.MustCompile(`0x[0-9a-f]+`)
	lineNames = regexp.MustCompile(`[\w./-]*\.(descLine|reflLine|Line|Plain)\b`)
)

// journal writes down what the views of an object answer. Addresses and the names of
// the two lines are made equal, everything else has to be.
type journal struct{ lines []string }

func (j *journal) log(path, op string, result ...any) {
	var sb strings.Builder

	for _, r := range result {
		var ae *errs.ApplicationError

		if err, ok := r.(error); ok && errors.As(err, &ae) {
			fmt.Fprintf(&sb, " | error %v %s", ae.Classes, err)

			continue
		}

		if v, ok := r.(data.Value); ok && !data.IsNil(v) {
			fmt.Fprintf(&sb, " | %s %T %+v", v.Type(), v.Get(ctxb()), v.Get(ctxb()))

			continue
		}

		fmt.Fprintf(&sb, " | %T %+v", r, r)
	}

	line := addresses.ReplaceAllString(sb.String(), "ADDR")
	j.lines = append(j.lines,
		path+" "+op+lineNames.ReplaceAllString(line, "LINE"))
}

// walk calls every method of v and of everything it leads to: usual calls and calls to
// refuse. What it writes, it writes into v.
func (j *journal) walk(path string, v data.Value, depth int) {
	if depth > 4 {
		return
	}

	j.log(path, "read", v, v.Clone())
	j.log(path, "composite", data.IsComposite(v))

	switch v := v.(type) {
	case data.Record:
		j.walkRecord(path, v, depth)
	case data.Collection:
		j.walkList(path, v, depth)
	case data.Map:
		j.walkMap(path, v, depth)
	}

	j.log(path, "update junk", v.Update(ctxb(), struct{ Junk int }{1}))
	j.log(path, "update nil", v.Update(ctxb(), nil))
	j.log(path, "update self", v.Update(ctxb(), v.Get(ctxb())))
	j.log(path, "after", v)
}

func (j *journal) walkPart(path string, part any, err error, depth int) {
	j.log(path, "part", part, err)

	if v, ok := part.(data.Value); ok && !data.IsNil(v) {
		j.walk(path, v, depth+1)
	}
}

func (j *journal) walkRecord(path string, r data.Record, depth int) {
	j.log(path, "keys", r.Keys())

	_, err := r.Field(ctxb(), "nope")
	j.log(path, "field nope", err)
	j.log(path, "set nope", r.SetField(ctxb(), "nope", values.NewVariable(1)))
	j.log(path, "merge nope", r.Update(ctxb(), map[string]any{"nope": 1}))

	for _, k := range r.Keys() {
		p := path + "." + k

		f, err := r.Field(ctxb(), k)
		j.walkPart(p, f, err, depth)

		j.log(p, "set nil", r.SetField(ctxb(), k, nil))
		j.log(p, "set void", r.SetField(ctxb(), k, values.NewVariable[any](nil)))
		j.log(p, "set junk", r.SetField(ctxb(), k, values.NewVariable(struct{}{})))
		j.log(p, "merge junk", r.Update(ctxb(), map[string]any{k: struct{}{}}))
		j.log(p, "merge nil", r.Update(ctxb(), map[string]any{k: nil}))

		if err == nil {
			j.log(p, "set same", r.SetField(ctxb(), k, f))
			j.log(p, "merge same", r.Update(ctxb(), map[string]any{k: f.Get(ctxb())}))
		}
	}
}

func (j *journal) walkList(path string, l data.Collection, depth int) {
	n := l.Count()
	j.log(path, "keys", l.GetKeys())
	j.log(path, "all", l.GetAll(ctxb())...)

	for _, i := range []any{-1, n, "x"} {
		el, err := l.GetAt(ctxb(), i)
		j.log(path, fmt.Sprint("get at ", i), el, err)
		j.log(path, fmt.Sprint("delete ", i), l.Delete(ctxb(), i))
	}

	for i := range n {
		el, err := l.GetAt(ctxb(), i)
		j.walkPart(fmt.Sprint(path, "[", i, "]"), el, err, depth)
	}

	j.log(path, "add nil", l.Add(ctxb(), nil))
	j.log(path, "add void", l.Add(ctxb(), values.NewVariable[any](nil)))
	j.log(path, "add junk", l.Add(ctxb(), struct{}{}))
	j.log(path, "set junk", l.SetAt(ctxb(), 0, struct{}{}))
	j.log(path, "insert junk", l.Insert(ctxb(), struct{}{}, 0))
	j.log(path, "update list", l.Update(ctxb(), []any{struct{}{}}))
	j.log(path, "update gap", l.Update(ctxb(), []any{nil}))
	j.log(path, "gap", l)

	if n == 0 {
		return
	}

	// a part of the list may be a view into it
	el, err := l.GetAt(ctxb(), 0)
	j.log(path, "first", el, err)
	j.log(path, "add", l.Add(ctxb(), el))
	j.log(path, "append", l.SetAt(ctxb(), l.Count(), el))
	j.log(path, "set", l.SetAt(ctxb(), 1, el))
	j.log(path, "set past", l.SetAt(ctxb(), 99, el))
	j.log(path, "insert past", l.Insert(ctxb(), el, 99))
	j.log(path, "insert x", l.Insert(ctxb(), el, "x"))
	j.log(path, "set x", l.SetAt(ctxb(), "x", el))
	j.log(path, "insert", l.Insert(ctxb(), el, 1))
	j.log(path, "inserted", l)
	j.log(path, "delete", l.Delete(ctxb(), 0))
	j.log(path, "deleted", l)

	c, ok := l.Clone().(data.Collection)
	c.Clear()
	j.log(path, "cleared clone", ok, c, l)
}

func (j *journal) walkMap(path string, m data.Map, depth int) {
	j.log(path, "keys", m.Keys())

	_, err := m.Entry(ctxb(), "nope")
	j.log(path, "entry nope", err)
	j.log(path, "delete nope", m.DeleteEntry(ctxb(), "nope"))
	j.log(path, "set empty", m.SetEntry(ctxb(), "", 1))
	j.log(path, "set nil", m.SetEntry(ctxb(), "nil", nil))
	j.log(path, "set void", m.SetEntry(ctxb(), "void", values.NewVariable[any](nil)))
	j.log(path, "set junk", m.SetEntry(ctxb(), "k", struct{}{}))
	j.log(path, "update junk", m.Update(ctxb(), map[string]struct{}{}))

	for _, k := range m.Keys() {
		p := path + data.KeyLabel(k)

		e, err := m.Entry(ctxb(), k)
		j.walkPart(p, e, err, depth)

		if err == nil {
			j.log(p, "copy", m.SetEntry(ctxb(), "copy of "+k, e))
			j.log(p, "delete", m.DeleteEntry(ctxb(), k))
		}
	}

	j.log(path, "after", m)
}

// TestTableAnswersAsReflection (SRD-098 T-5, T-8): every method of every view of a
// described type answers as that of its twin without a table, and leaves the same object.
// This holds for a table by hand and for a generated one.
func TestTableAnswersAsReflection(t *testing.T) {
	journalOf := func(v data.Value) []string {
		var j journal

		j.walk("g", v, 0)

		return j.lines
	}

	line := func(s string, p int) gen.Line { return gen.Line{SKU: s, Price: p} }
	plain := func(s string, p int) gen.Plain { return gen.Plain{SKU: s, Price: p} }

	want := journalOf(adapters.MustWrap(reflGoods()))
	require.Greater(t, len(want), 1000)
	require.Equal(t, want, journalOf(adapters.MustWrap(descGoods())))
	require.Equal(t, want, journalOf(adapters.MustWrap(newGoods(line))))
	require.Equal(t, want, journalOf(adapters.MustWrap(newGoods(plain))))

	// the views behind the answers are of the two kinds
	for v, has := range map[any]bool{reflGoods(): false, descGoods(): true,
		newGoods(line): true, newGoods(plain): false} {
		require.Equal(t, has,
			strings.Contains(fmt.Sprintf("%T", adapters.MustWrap(v)), "table"))
	}
}

// TestTableWritesThrough (SRD-098 T-5): the views of a described object are windows into
// it: a write shows in the object, a change of the object in the views.
func TestTableWritesThrough(t *testing.T) {
	g := descGoods()
	rec := adapters.MustWrap(g).(data.Record)

	for path, v := range map[string]any{
		"total": 100, "named[0]": "n", "lines[1].price": 101, "ptrs[0].sku": "x",
		`rates["k"]`: 9.5, `rates["new"]`: 1.0, "sub.price": 102, "ship.sku": "y",
		`book["k"]`: descLine{"z", 1}, "self.lines[0].sku": "w", "nolist[0]": 3,
		`nomap["a"]`: 4,
	} {
		require.NoError(t,
			values.SetPath(ctxb(), rec.(data.Value), path, values.NewVariable(v)), path)
	}

	require.Equal(t, 100, g.Total)
	require.Equal(t, gen.Names{"n", "b"}, g.Named)
	require.Equal(t, 101, g.Lines[1].Price)
	require.Equal(t, "x", g.Ptrs[0].SKU)
	require.Equal(t, map[string]float64{"k": 9.5, "l": 2, "new": 1}, g.Rates)
	require.Equal(t, 102, g.Sub.Price)
	require.Equal(t, "y", g.Ship.SKU)
	require.Equal(t, map[code]descLine{"k": {"z", 1}}, g.Book)
	require.Equal(t, "w", g.Self.Lines[0].SKU)
	require.Equal(t, []int{3}, g.NoList)
	require.Equal(t, map[string]int{"a": 4}, g.NoMap)

	g.Lines[0].SKU = "changed"
	el, err := fieldOf(t, rec, "lines").(data.Collection).GetAt(ctxb(), 0)
	require.NoError(t, err)
	require.Equal(t, descLine{"changed", 5}, el.(data.Value).Get(ctxb()))
}

// changeAll changes everything of g that a path can reach; sku leads to a field of L.
func changeAll[L any](g *goods[L], sku func(*L) *string) {
	set := func(l *L) L { *sku(l) = "changed"; return *l }
	entry := func(l L) L { return set(&l) }

	g.ID, g.Total, g.Named[0] = "x", 99, "x"
	set(&g.Lines[1])
	set(g.Ptrs[0])
	g.Nest[0][1] = 99
	g.Rates["k"], g.Rates["new"] = 99, 1
	g.Book["k"] = entry(g.Book["k"])
	set(g.PBook["k"])
	set(&g.Deep["k"][0])
	g.Maps["k"]["k"] = 99

	for _, v := range []data.Value{
		g.Vals[0], g.VMap["k"], g.Anys[1].(data.Value), g.AnyMap["l"].(data.Value),
	} {
		_ = v.Update(ctxb(), 99)
	}

	_ = g.Extra.Update(ctxb(), map[string]any{"note": "changed"})
	set(&g.Sub)
	set(g.Ship)
	*g.AtP = g.At.Add(time.Hour)
	g.Self.ID = "x"
	set(&g.Self.Lines[0])
	g.Secret = "x"
	g.Hide(99)
}

// TestCloneOfDescribed (SRD-098 T-5): a clone shares nothing a path can reach, and the
// diff names what the host has changed, in the order of the struct. Both twins give the
// same list.
func TestCloneOfDescribed(t *testing.T) {
	d, r := descGoods(), reflGoods()

	for name, tt := range map[string]struct {
		v      data.Value
		change func()
	}{
		"table": {adapters.MustWrap(d),
			func() { changeAll(d, func(l *descLine) *string { return &l.SKU }) }},
		"reflection": {adapters.MustWrap(r),
			func() { changeAll(r, func(l *reflLine) *string { return &l.SKU }) }},
	} {
		c := tt.v.Clone()

		got, err := data.DiffValues("g", c, tt.v)
		require.NoError(t, err, name)
		require.Empty(t, got, name)

		tt.change()

		got, err = data.DiffValues("g", c, tt.v)
		require.NoError(t, err, name)

		paths := make([]string, 0, len(got))
		for _, ch := range got {
			paths = append(paths, ch.Path)

			want := data.ValueUpdated
			if ch.Path == `g.rates["new"]` {
				want = data.ValueAdded
			}

			require.Equal(t, want, ch.Type, ch.Path)
		}

		require.Equal(t, []string{
			"g.id", "g.total", "g.named[0]", "g.lines[1].sku", "g.ptrs[0].sku",
			"g.nest[0]", `g.rates["k"]`, `g.rates["new"]`, `g.book["k"].sku`,
			`g.pbook["k"].sku`, `g.deep["k"][0].sku`, `g.maps["k"]["k"]`,
			"g.extra.note", "g.vals[0]", `g.vmap["k"]`, "g.anys[1]", `g.anymap["l"]`,
			"g.sub.sku", "g.ship.sku", "g.atp", "g.self.id", "g.self.lines[0].sku",
		}, paths, name)
	}

	got, ok := adapters.MustWrap(d).Clone().Get(ctxb()).(goods[descLine])
	require.True(t, ok)
	require.Same(t, d.Mu, got.Mu) // a handle isn't copied
	require.NotSame(t, d.AtP, got.AtP)
	require.Equal(t, 99, got.Hidden()) // what no path enters is copied by Go
}

// The ring and the shared parts of TestCloneAcrossAdapters: ringD has a table, ringR
// has none.
type (
	ringD struct {
		Name string  `gobpm:"name"`
		Next *ringR  `gobpm:"next"`
		One  *part   `gobpm:"one"`
		List []*part `gobpm:"list"`
		Same []*part `gobpm:"same"`
		Map  dictP   `gobpm:"map"`
	}
	ringR struct {
		Next *ringD  `gobpm:"next"`
		One  *part   `gobpm:"one"`
		List []*part `gobpm:"list"`
		Map  dictP   `gobpm:"map"`
	}
	dictP map[string]*part
)

func init() {
	parts := adapters.Pointer[*part](adapters.Of[part]())

	adapters.MustDescribe(
		adapters.Field("name", func(r *ringD) *string { return &r.Name }),
		adapters.Part("next", func(r *ringD) **ringR { return &r.Next },
			adapters.Pointer[*ringR](adapters.Of[ringR]())),
		adapters.Part("one", func(r *ringD) **part { return &r.One }, parts),
		adapters.Part("list", func(r *ringD) *[]*part { return &r.List },
			adapters.List[[]*part](parts)),
		adapters.Part("same", func(r *ringD) *[]*part { return &r.Same },
			adapters.List[[]*part](parts)),
		adapters.Part("map", func(r *ringD) *dictP { return &r.Map },
			adapters.Map[dictP](parts)))
}

// TestCloneAcrossAdapters (SRD-098 T-6): a ring that leads through a described and an
// undescribed struct stays one ring, and what both share is cloned once, wherever the
// clone starts.
func TestCloneAcrossAdapters(t *testing.T) {
	p := &part{"a"}
	d := &ringD{Name: "d", One: p, List: []*part{p}, Map: dictP{"k": p}}
	r := &ringR{Next: d, One: p, List: d.List, Map: d.Map}
	d.Next, d.Same = r, d.List

	check := func(gd *ringD, gr *ringR) {
		t.Helper()

		require.NotSame(t, d, gd)
		require.NotSame(t, r, gr)
		require.Same(t, gr, gd.Next)
		require.Same(t, gd, gr.Next)

		require.NotSame(t, p, gd.One)
		require.Same(t, gd.One, gr.One)
		require.Same(t, gd.One, gd.List[0])
		require.Same(t, gd.One, gd.Map["k"])
		require.Same(t, &gd.List[0], &gd.Same[0])
		require.Same(t, &gd.List[0], &gr.List[0])

		gd.Map["new"] = p
		require.Contains(t, gr.Map, "new")
		require.NotContains(t, d.Map, "new")
	}

	fromR, ok := adapters.MustWrap(r).Clone().Get(ctxb()).(ringR)
	require.True(t, ok)
	check(fromR.Next, fromR.Next.Next)

	fromD, ok := adapters.MustWrap(d).Clone().Get(ctxb()).(ringD)
	require.True(t, ok)
	check(fromD.Next.Next, fromD.Next)

	// the ring leads to the root of the clone, not to one more copy of it
	c, ok := adapters.MustWrap(d).Clone().(data.Record)
	require.True(t, ok)
	require.NoError(t, c.SetField(ctxb(), "name", values.NewVariable("root")))

	back := fieldOf(t, fieldOf(t, c, "next").(data.Record), "next").(data.Record)
	require.Equal(t, "root", fieldOf(t, back, "name").Get(ctxb()))

	c, ok = adapters.MustWrap(r).Clone().(data.Record)
	require.True(t, ok)

	fresh := &part{"root"}
	require.NoError(t, c.SetField(ctxb(), "one", values.NewVariable(fresh)))

	back = fieldOf(t, fieldOf(t, c, "next").(data.Record), "next").(data.Record)

	atRoot, ok := back.(data.Value).Get(ctxb()).(ringR)
	require.True(t, ok)
	require.Same(t, fresh, atRoot.One)
}

// TestViewStoredInDescribed (SRD-098 T-5): a view into a described struct, stored in a
// field of the same struct, neither blocks nor follows its source.
func TestViewStoredInDescribed(t *testing.T) {
	g := descGoods()
	rec := adapters.MustWrap(g).(data.Record)
	total := fieldOf(t, rec, "total")

	vals, vmap := fieldOf(t, rec, "vals"), fieldOf(t, rec, "vmap").(data.Map)

	var added data.Value

	ended := make(chan error, 1)

	go func() {
		err := vals.(data.Collection).Add(ctxb(), total)
		added = g.Vals[len(g.Vals)-1]

		ended <- errors.Join(err,
			rec.SetField(ctxb(), "none", total),
			vals.Update(ctxb(), []data.Value{total}),
			vmap.SetEntry(ctxb(), "t", total),
			rec.(data.Value).Update(ctxb(), map[string]any{"extra": total}))
	}()

	select {
	case err := <-ended:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the write blocks on the lock of its own struct")
	}

	g.Total = 1000

	for _, v := range []data.Value{added, g.None, g.Vals[0], g.VMap["t"], g.Extra} {
		require.Equal(t, 7, v.Get(ctxb()))
	}
}

// TestDescribedRace (SRD-098 T-7) reads, writes, clones and compares one described
// object at once; the race detector tells whether all its views share a lock.
func TestDescribedRace(t *testing.T) {
	rec := adapters.MustWrap(descGoods()).(data.Record)
	v := rec.(data.Value)

	var wg sync.WaitGroup

	for i := range 4 {
		wg.Go(func() {
			for n := range 20 {
				for _, p := range []string{"total", "lines[0].price", `rates["k"]`,
					"ship.price", "sub.price", "ptrs[0].price", "self.total"} {
					var x any = i * n
					if p == `rates["k"]` {
						x = float64(i * n)
					}

					if err := values.SetPath(ctxb(), v, p, values.NewVariable(x)); err != nil {
						t.Error(p, err)
					}
				}

				_, _ = data.DiffValues("g", v, v.Clone())
				_ = v.Get(ctxb())
				_, _ = fieldOf(t, rec, "pbook").(data.Map).Entry(ctxb(), "k")
			}
		})
	}

	wg.Wait()
}

// astray has a function that leads to a field only at the registration of its table.
type astray struct {
	Keep int
	Tags []*part
}

// TestFunctionThatReturnsNil (SRD-098 T-5, §3.2): what a function doesn't lead to any
// more is absent: a read and a write are refused, a clone keeps what Go has copied.
func TestFunctionThatReturnsNil(t *testing.T) {
	gone := false

	require.NoError(t, adapters.Describe(
		adapters.Part("tags", func(a *astray) *[]*part {
			if gone {
				return nil
			}

			return &a.Tags
		}, adapters.List[[]*part](adapters.Pointer[*part](adapters.Of[part]()))),
		adapters.Field("keep", func(a *astray) *int { return &a.Keep })))

	gone = true
	src := &astray{Keep: 1, Tags: []*part{{"a"}}}
	rec := adapters.MustWrap(src).(data.Record)

	_, err := rec.Field(ctxb(), "tags")
	require.True(t, data.IsAbsent(err))

	for _, err := range []error{err,
		rec.SetField(ctxb(), "tags", values.NewVariable([]*part{})),
		rec.(data.Value).Update(ctxb(), map[string]any{"tags": []*part{}}),
	} {
		require.ErrorContains(t, err, `"tags"`)
		require.True(t, data.IsAbsent(err))
	}

	got, ok := rec.(data.Value).Clone().Get(ctxb()).(astray)
	require.True(t, ok)
	require.Same(t, src.Tags[0], got.Tags[0])
	require.Equal(t, 1, got.Keep)
}

// TestDescribedCollections (SRD-098 T-5): the list and the map of a described struct
// give and take copies, and are cloned with their parts.
func TestDescribedCollections(t *testing.T) {
	g := descGoods()
	rec := adapters.MustWrap(g).(data.Record)
	ptrs, pbook := fieldOf(t, rec, "ptrs"), fieldOf(t, rec, "pbook")
	vals, vmap := fieldOf(t, rec, "vals"), fieldOf(t, rec, "vmap")

	ptrsClone, pbookClone := ptrs.Clone(), pbook.Clone()
	g.Ptrs[0].SKU, g.PBook["k"].SKU = "changed", "changed"
	require.Equal(t, "p0", ptrsClone.Get(ctxb()).([]*descLine)[0].SKU)
	require.Equal(t, "pb", pbookClone.Get(ctxb()).(map[string]*descLine)["k"].SKU)

	// what Get has returned doesn't follow the object
	valsGot := vals.Get(ctxb()).([]data.Value)
	vmapGot := vmap.Get(ctxb()).(map[string]data.Value)

	require.NoError(t, g.Vals[0].Update(ctxb(), 2))
	require.NoError(t, g.VMap["k"].Update(ctxb(), 2))
	require.Equal(t, 1, valsGot[0].Get(ctxb()))
	require.Equal(t, 1, vmapGot["k"].Get(ctxb()))

	// the object doesn't follow what Update has got
	v := values.NewVariable(3)
	src := map[string]data.Value{"new": v}

	require.NoError(t, vals.Update(ctxb(), []any{v}))
	require.NoError(t, vmap.Update(ctxb(), src))
	require.NoError(t, v.Update(ctxb(), 4))
	src["late"] = v

	require.Equal(t, 3, g.Vals[0].Get(ctxb()))
	require.Equal(t, 3, g.VMap["new"].Get(ctxb()))
	require.NotContains(t, g.VMap, "late")

	// an empty list isn't an absent one
	vals.(data.Collection).Clear()
	require.NotNil(t, g.Vals)
	require.Empty(t, g.Vals)

	got, ok := rec.(data.Value).Clone().Get(ctxb()).(goods[descLine])
	require.True(t, ok)
	require.Nil(t, got.NoList)
	require.Nil(t, got.NoMap)
}

// TestDescribedInDescribed (SRD-098 T-6): a list of described structs is cloned with what
// they point to, and a ring of described types only stays a ring.
func TestDescribedInDescribed(t *testing.T) {
	type (
		node struct {
			Next *node
			N    *part
		}
		box struct {
			Nodes []node
			Ring  *node
		}
	)

	require.NoError(t, adapters.Describe(
		adapters.Part("next", func(n *node) **node { return &n.Next },
			adapters.Pointer[*node](adapters.Of[node]())),
		adapters.Part("n", func(n *node) **part { return &n.N },
			adapters.Pointer[*part](adapters.Of[part]()))))
	require.NoError(t, adapters.Describe(
		adapters.Part("nodes", func(b *box) *[]node { return &b.Nodes },
			adapters.List[[]node](adapters.Of[node]())),
		adapters.Part("ring", func(b *box) **node { return &b.Ring },
			adapters.Pointer[*node](adapters.Of[node]()))))

	src := &box{Nodes: []node{{N: &part{"a"}}}, Ring: &node{}}
	src.Ring.Next = src.Ring

	got, ok := adapters.MustWrap(src).Clone().Get(ctxb()).(box)
	require.True(t, ok)

	src.Nodes[0].N.Name = "b"
	require.Equal(t, "a", got.Nodes[0].N.Name)
	require.NotSame(t, src.Ring, got.Ring)
	require.Same(t, got.Ring, got.Ring.Next)
}

// TestListInsideItself: a list and a map that contain themselves are read, cloned and
// compared to their end, with a table and without one.
func TestListInsideItself(t *testing.T) {
	type box struct {
		Tree gen.Tree
		Dict gen.Dict
	}

	type boxT box

	require.NoError(t, adapters.Describe(
		adapters.Part("Tree", func(r *boxT) *gen.Tree { return &r.Tree },
			adapters.List[gen.Tree](adapters.Of[gen.Tree]())),
		adapters.Part("Dict", func(r *boxT) *gen.Dict { return &r.Dict },
			adapters.Map[gen.Dict](adapters.List[[]gen.Dict](adapters.Of[gen.Dict]())))))

	tree := func() gen.Tree { return gen.Tree{{}, {{}, {}}} }
	dict := func() gen.Dict { return gen.Dict{"a": {{"b": nil}}} }

	for _, root := range []any{&box{tree(), dict()}, &boxT{Tree: tree(), Dict: dict()}} {
		v := adapters.MustWrap(root)

		got, err := data.DiffValues("b", v, v.Clone())
		require.NoError(t, err)
		require.Empty(t, got)
		require.Equal(t, []gen.Tree(tree()),
			fieldOf(t, v.Clone().(data.Record), "Tree").Get(ctxb()))
	}
}
