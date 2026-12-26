package lua_test

import (
	"testing"
	"time"

	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/adapters"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/stretchr/testify/require"
)

type node struct {
	Next *node  `gobpm:"next"`
	Name string `gobpm:"name"`
}

type opaque struct {
	Ch   chan int  `gobpm:"ch"`
	When time.Time `gobpm:"when"`
}

// TestLuaReadsLists (FIX-043): every process value reaches a script as a table.
func TestLuaReadsLists(t *testing.T) {
	ring := &node{}
	ring.Next = ring

	raw := map[string]any{}
	raw["list"] = []any{raw}

	r := &valueReader{countingReader: rdr(nil), vv: map[string]data.Value{
		"raw":   values.NewVariable(raw),
		"rawel": values.NewArray[any](raw),
		"tags":  values.NewArray("a", "b"),
		"none":  values.NewArray[string](),
		"gaps":  values.NewArray[any](nil, "x"),
		"items": values.NewArray[data.Value](
			values.MustRecord(values.F("price", values.NewVariable(5)))),
		"rates": values.MustMap(map[string]float64{"EUR": 2}),
		"node":  adapters.MustWrap(&node{Name: "n"}),
		"ring":  adapters.MustWrap(ring),
		"chans": values.NewArray(make(chan int)),
		"odd":   adapters.MustWrap(&opaque{}),
		"empty": values.EmptyRecord(),
	}}

	for expr, want := range map[string]any{
		"#data.tags":            2.0,
		"data.tags[2]":          "b",
		"#data.none":            0.0,
		"data.gaps[2]":          "x",
		"data.gaps[1] == nil":   true,
		"data.items[1].price":   5.0,
		"data.rates.EUR":        2.0,
		"data.node.name":        "n",
		"data.node.next == nil": true,
		"type(data.empty)":      "table",
	} {
		t.Run(expr, func(t *testing.T) {
			outs, err := run(t, "return {x = "+expr+"}", r)
			require.NoError(t, err)
			require.Equal(t, want, outs["x"].Get(ctx))
		})
	}

	for _, script := range []string{
		"local t = {}; t.me = t; return {x = t}",
		"local t = {}; t[1] = t; return {x = t}",
	} {
		_, err := run(t, script, r)
		require.ErrorContains(t, err, "contains itself")
	}

	for name, want := range map[string]string{
		"raw": "contains itself", "rawel": "contains itself",
		"ring": "contains itself", "chans": "chans[0]", "odd": "odd.ch",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := run(t, "return {x = data."+name+"}", r)
			require.ErrorContains(t, err, want)
		})
	}
}

// valueReader serves ready values under their names.
type valueReader struct {
	*countingReader
	vv map[string]data.Value
}

func (r *valueReader) GetData(name string) (data.Data, error) {
	return data.ReadyValueParameter(name, r.vv[name])
}
