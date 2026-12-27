package lua

import (
	"context"
	"fmt"

	"github.com/dr-dobermann/gobpm/pkg/model/data"
	glua "github.com/yuin/gopher-lua"
)

// toLua bridges a Go value (what data.Value.Get yields) into a Lua value.
// bool, integers, floats and strings map directly; string-keyed maps and
// slices recurse into tables. Anything else is a loud error — never a
// silent nil (ADR-031, §2.4). path and depth say where v is, so a map that contains
// itself ends in an error.
func toLua(l *glua.LState, path string, depth int, v any) (glua.LValue, error) {
	if err := data.CheckDepth(path, depth); err != nil {
		return nil, err
	}

	switch tv := v.(type) {
	case nil:
		return glua.LNil, nil

	case bool:
		return glua.LBool(tv), nil

	case int:
		return glua.LNumber(tv), nil

	case int64:
		return glua.LNumber(tv), nil

	case float64:
		return glua.LNumber(tv), nil

	case string:
		return glua.LString(tv), nil

	case map[string]any:
		t := l.NewTable()

		for k, mv := range tv {
			lv, err := toLua(l, path+data.KeyLabel(k), depth+1, mv)
			if err != nil {
				return nil, err
			}

			t.RawSetString(k, lv)
		}

		return t, nil

	case []any:
		t := l.NewTable()

		for i, sv := range tv {
			lv, err := toLua(l, fmt.Sprintf("%s[%d]", path, i), depth+1, sv)
			if err != nil {
				return nil, err
			}

			t.Append(lv)
		}

		return t, nil
	}

	return nil, fmt.Errorf("lua: unmappable Go value of type %T", v)
}

// valueToLua bridges a process value. A record and a map become tables with
// string keys, a list a sequence; they are read part by part, so a typed list or
// a wrapped struct needs no conversion of its own. An absent part is nil. A
// scalar goes through toLua, which is loud about a type it doesn't know.
func valueToLua(
	ctx context.Context, l *glua.LState, path string, depth int, v data.Value,
) (glua.LValue, error) {
	if data.IsNil(v) {
		return glua.LNil, nil
	}

	if err := data.CheckDepth(path, depth); err != nil {
		return nil, err
	}

	if !data.IsComposite(v) {
		return partToLua(ctx, l, path, depth, v.Get(ctx))
	}

	t := &tableFiller{ctx: ctx, l: l, path: path, depth: depth, t: l.NewTable()}

	switch n := v.(type) {
	case data.Record:
		for _, k := range n.Keys() {
			f, err := n.Field(ctx, k)
			t.put("."+k, glua.LString(k), f, err)
		}

	case data.Collection:
		for i := range n.Count() {
			el, err := n.GetAt(ctx, i)
			t.put(fmt.Sprintf("[%d]", i), glua.LNumber(i+1), el, err)
		}

	case data.Map:
		for _, k := range n.Keys() {
			el, err := n.Entry(ctx, k)
			t.put(data.KeyLabel(k), glua.LString(k), el, err)
		}
	}

	if t.err != nil {
		return nil, t.err
	}

	return t.t, nil
}

// tableFiller fills a table with the parts of the value at path. It keeps the
// first error and stores nothing after it.
type tableFiller struct {
	ctx   context.Context
	err   error
	l     *glua.LState
	t     *glua.LTable
	path  string
	depth int
}

// put converts one part, read with the given error, and stores it under key. An
// absent part is nil, which a table doesn't hold.
func (f *tableFiller) put(step string, key glua.LValue, part any, readErr error) {
	if f.err != nil || data.IsAbsent(readErr) {
		return
	}

	if readErr != nil {
		f.err = readErr

		return
	}

	lv, err := partToLua(f.ctx, f.l, f.path+step, f.depth+1, part)
	if err != nil {
		f.err = err

		return
	}

	f.l.RawSet(f.t, key, lv)
}

// partToLua converts a part of a value: a value itself or a raw Go scalar.
func partToLua(
	ctx context.Context, l *glua.LState, path string, depth int, p any,
) (glua.LValue, error) {
	if v, ok := p.(data.Value); ok {
		return valueToLua(ctx, l, path, depth, v)
	}

	lv, err := toLua(l, path, depth, p)
	if err != nil {
		return nil, fmt.Errorf("%q: %w", path, err)
	}

	return lv, nil
}

// toGo bridges a Lua value into a Go value for the script's outputs.
// Numbers land as float64 — Lua's single number type (documented on the
// engine). A sequence table becomes []any, any other table map[string]any
// with string keys required; functions, userdata and channels are loud
// errors. path and depth say where v is, so a table that contains itself ends in an
// error.
func toGo(path string, depth int, v glua.LValue) (any, error) {
	if err := data.CheckDepth(path, depth); err != nil {
		return nil, err
	}

	switch tv := v.(type) {
	case *glua.LNilType:
		return nil, nil

	case glua.LBool:
		return bool(tv), nil

	case glua.LNumber:
		return float64(tv), nil

	case glua.LString:
		return string(tv), nil

	case *glua.LTable:
		return tableToGo(path, depth, tv)
	}

	return nil, fmt.Errorf("lua: unmappable Lua value of type %s",
		v.Type().String())
}

// tableToGo converts a table: a pure sequence (1..N) becomes []any, else a
// string-keyed map.
func tableToGo(path string, depth int, t *glua.LTable) (any, error) {
	seqLen := t.Len()

	// a pure sequence: exactly seqLen entries, keys 1..N.
	entries := 0
	t.ForEach(func(glua.LValue, glua.LValue) { entries++ })

	if seqLen > 0 && entries == seqLen {
		out := make([]any, 0, seqLen)

		for i := 1; i <= seqLen; i++ {
			gv, err := toGo(
				fmt.Sprintf("%s[%d]", path, i), depth+1, t.RawGetInt(i))
			if err != nil {
				return nil, err
			}

			out = append(out, gv)
		}

		return out, nil
	}

	out := make(map[string]any, entries)

	var convErr error

	t.ForEach(func(k, v glua.LValue) {
		if convErr != nil {
			return
		}

		ks, ok := k.(glua.LString)
		if !ok {
			convErr = fmt.Errorf(
				"lua: a table key of type %s isn't mappable "+
					"(string keys required)", k.Type().String())

			return
		}

		gv, err := toGo(path+data.KeyLabel(string(ks)), depth+1, v)
		if err != nil {
			convErr = err

			return
		}

		out[string(ks)] = gv
	})

	if convErr != nil {
		return nil, convErr
	}

	return out, nil
}
