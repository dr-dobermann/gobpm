package checkpoint

import (
	"context"
	"sort"
	"strconv"
	"time"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
)

// decErr builds the classified decode error.
func decErr(kind, msg string) error {
	return errs.New(
		errs.M("checkpoint codec: "+msg),
		errs.C(errorClass, errs.InvalidParameter),
		errs.D("kind", kind))
}

// scalarDecoders is the kind→builder table (data-over-code): each
// parses the scalar's string form back into a typed values.Variable.
var scalarDecoders = map[string]func(s string) (data.Value, error){
	kindBool: func(s string) (data.Value, error) {
		v, err := strconv.ParseBool(s)
		if err != nil {
			return nil, err
		}

		return values.NewVariable(v), nil
	},
	kindString: func(s string) (data.Value, error) {
		return values.NewVariable(s), nil
	},
	kindInt:    intDecoder(func(v int64) data.Value { return values.NewVariable(int(v)) }),
	kindInt8:   intDecoder(func(v int64) data.Value { return values.NewVariable(int8(v)) }),
	kindInt16:  intDecoder(func(v int64) data.Value { return values.NewVariable(int16(v)) }),
	kindInt32:  intDecoder(func(v int64) data.Value { return values.NewVariable(int32(v)) }),
	kindInt64:  intDecoder(func(v int64) data.Value { return values.NewVariable(v) }),
	kindUint:   uintDecoder(func(v uint64) data.Value { return values.NewVariable(uint(v)) }),
	kindUint8:  uintDecoder(func(v uint64) data.Value { return values.NewVariable(uint8(v)) }),
	kindUint16: uintDecoder(func(v uint64) data.Value { return values.NewVariable(uint16(v)) }),
	kindUint32: uintDecoder(func(v uint64) data.Value { return values.NewVariable(uint32(v)) }),
	kindUint64: uintDecoder(func(v uint64) data.Value { return values.NewVariable(v) }),
	kindFloat32: func(s string) (data.Value, error) {
		v, err := strconv.ParseFloat(s, 32)
		if err != nil {
			return nil, err
		}

		return values.NewVariable(float32(v)), nil
	},
	kindFloat64: func(s string) (data.Value, error) {
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return nil, err
		}

		return values.NewVariable(v), nil
	},
	kindTime: func(s string) (data.Value, error) {
		v, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return nil, err
		}

		return values.NewVariable(v), nil
	},
}

// intDecoder/uintDecoder fold the integer-family parsing boilerplate.
func intDecoder(wrap func(int64) data.Value) func(string) (data.Value, error) {
	return func(s string) (data.Value, error) {
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return nil, err
		}

		return wrap(v), nil
	}
}

func uintDecoder(wrap func(uint64) data.Value) func(string) (data.Value, error) {
	return func(s string) (data.Value, error) {
		v, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return nil, err
		}

		return wrap(v), nil
	}
}

// decodeNode rebuilds a data.Value from its encoded node.
func decodeNode(ctx context.Context, n node) (data.Value, error) {
	switch n.Kind {
	case kindRecord:
		return decodeRecord(ctx, n)

	case kindMap:
		return decodeMap(ctx, n)

	case kindArray:
		return decodeArray(ctx, n)

	case kindNil:
		return nil, nil // an explicit staging hole

	default:
		dec, ok := scalarDecoders[n.Kind]
		if !ok {
			return nil, decErr(n.Kind, "unknown value kind")
		}

		v, err := dec(n.Scalar)
		if err != nil {
			return nil, decErr(n.Kind,
				"scalar "+strconv.Quote(n.Scalar)+" doesn't parse: "+
					err.Error())
		}

		return v, nil
	}
}

// decodeRecord rebuilds a values.Record preserving field order.
func decodeRecord(ctx context.Context, n node) (data.Value, error) {
	ff := make([]values.RecordField, 0, len(n.Fields))

	for _, f := range n.Fields {
		fv, err := decodeNode(ctx, f.Value)
		if err != nil {
			return nil, err
		}

		ff = append(ff, values.F(f.Name, fv))
	}

	r, err := values.NewRecord(ff...)
	if err != nil {
		return nil, decErr(kindRecord, "record rebuild failed: "+err.Error())
	}

	return r, nil
}

// decodeMap rebuilds a values.Map. A homogeneous scalar entry set
// rebuilds under its raw Go element type (the shape Map[T] committed);
// mixed or composite entries rebuild as Map[data.Value].
func decodeMap(ctx context.Context, n node) (data.Value, error) {
	keys := make([]string, 0, len(n.Entries))
	for k := range n.Entries {
		keys = append(keys, k)
	}

	sort.Strings(keys)

	if kind, uniform := uniformScalarKind(mapNodes(n, keys)); uniform {
		return mapBuilders[kind](ctx, n, keys)
	}

	entries := map[string]data.Value{}

	for _, k := range keys {
		v, err := decodeNode(ctx, n.Entries[k])
		if err != nil {
			return nil, err
		}

		entries[k] = v
	}

	m, err := values.NewMap(entries)
	if err != nil {
		return nil, decErr(kindMap, "map rebuild failed: "+err.Error())
	}

	return m, nil
}

// decodeArray rebuilds a values.Array: uniform scalar elements under
// their raw Go element type, anything else as Array[data.Value].
func decodeArray(ctx context.Context, n node) (data.Value, error) {
	if kind, uniform := uniformScalarKind(n.Items); uniform {
		return arrayBuilders[kind](ctx, n.Items)
	}

	elems := make([]data.Value, 0, len(n.Items))

	for _, item := range n.Items {
		v, err := decodeNode(ctx, item)
		if err != nil {
			return nil, err
		}

		elems = append(elems, v)
	}

	return values.NewArray(elems...), nil
}

// typedArray/typedMap rebuild a composite under its concrete element
// type, keeping the committed shape's typing across the round trip.
func typedArray[T any](ctx context.Context, items []node) (data.Value, error) {
	elems := make([]T, 0, len(items))

	for _, it := range items {
		v, err := decodeNode(ctx, it)
		if err != nil {
			return nil, err
		}

		e, ok := v.Get(ctx).(T)
		if !ok {
			return nil, decErr(it.Kind, "array element type mismatch")
		}

		elems = append(elems, e)
	}

	return values.NewArray(elems...), nil
}

func typedMap[T any](
	ctx context.Context, n node, keys []string,
) (data.Value, error) {
	entries := make(map[string]T, len(keys))

	for _, k := range keys {
		v, err := decodeNode(ctx, n.Entries[k])
		if err != nil {
			return nil, err
		}

		e, ok := v.Get(ctx).(T)
		if !ok {
			return nil, decErr(n.Entries[k].Kind, "map entry type mismatch")
		}

		entries[k] = e
	}

	m, err := values.NewMap(entries)
	if err != nil {
		return nil, decErr(kindMap, "map rebuild failed: "+err.Error())
	}

	return m, nil
}

// arrayBuilders/mapBuilders dispatch a uniform scalar kind onto its
// typed rebuilder (data-over-code). Populated in init — the builders
// recurse through decodeNode, so literal initialization would cycle.
var (
	arrayBuilders map[string]func(context.Context, []node) (data.Value, error)
	mapBuilders   map[string]func(context.Context, node, []string) (data.Value, error)
)

func init() { //nolint:gochecknoinits // breaks the decodeNode init cycle
	arrayBuilders = map[string]func(context.Context, []node) (data.Value, error){
		kindBool:    typedArray[bool],
		kindString:  typedArray[string],
		kindInt:     typedArray[int],
		kindInt8:    typedArray[int8],
		kindInt16:   typedArray[int16],
		kindInt32:   typedArray[int32],
		kindInt64:   typedArray[int64],
		kindUint:    typedArray[uint],
		kindUint8:   typedArray[uint8],
		kindUint16:  typedArray[uint16],
		kindUint32:  typedArray[uint32],
		kindUint64:  typedArray[uint64],
		kindFloat32: typedArray[float32],
		kindFloat64: typedArray[float64],
		kindTime:    typedArray[time.Time],
	}

	mapBuilders = map[string]func(context.Context, node, []string) (data.Value, error){
		kindBool:    typedMap[bool],
		kindString:  typedMap[string],
		kindInt:     typedMap[int],
		kindInt8:    typedMap[int8],
		kindInt16:   typedMap[int16],
		kindInt32:   typedMap[int32],
		kindInt64:   typedMap[int64],
		kindUint:    typedMap[uint],
		kindUint8:   typedMap[uint8],
		kindUint16:  typedMap[uint16],
		kindUint32:  typedMap[uint32],
		kindUint64:  typedMap[uint64],
		kindFloat32: typedMap[float32],
		kindFloat64: typedMap[float64],
		kindTime:    typedMap[time.Time],
	}
}

// uniformScalarKind reports whether every node is a scalar of one same
// kind (composites disqualify).
func uniformScalarKind(nn []node) (string, bool) {
	kind := ""

	for _, n := range nn {
		switch n.Kind {
		case kindArray, kindRecord, kindMap, kindNil:
			return "", false
		}

		if kind == "" {
			kind = n.Kind

			continue
		}

		if n.Kind != kind {
			return "", false
		}
	}

	return kind, kind != ""
}

// mapNodes lists the entries' nodes in key order.
func mapNodes(n node, keys []string) []node {
	out := make([]node, 0, len(keys))
	for _, k := range keys {
		out = append(out, n.Entries[k])
	}

	return out
}

// defaultStates maps the engine's default data-state names onto their
// registered globals (data-over-code).
func defaultStates() map[string]*data.SrcState {
	return map[string]*data.SrcState{
		data.StateReady:       data.ReadyDataState,
		data.StateUnavailable: data.UnavailableDataState,
		data.StateUndefined:   data.UndefinedSrcState,
	}
}

// wrapDatum re-wraps a decoded value as a named parameter in its
// recorded data-state, under the recorded id of its item definition.
func wrapDatum(name, id, stateName string, v data.Value) (data.Data, error) {
	var opts []options.Option
	if id != "" {
		opts = append(opts, foundation.WithID(id))
	}

	item, err := data.NewItemDefinition(v, opts...)
	if err != nil {
		return nil, decErr("datum", name+": item rebuild failed: "+err.Error())
	}

	state, ok := defaultStates()[stateName]
	if !ok {
		state, err = data.NewSrcState(stateName)
		if err != nil {
			return nil, decErr("datum",
				name+": state rebuild failed: "+err.Error())
		}
	}

	iae, err := data.NewItemAwareElement(item, state)
	if err != nil {
		return nil, decErr("datum", name+": rebuild failed: "+err.Error())
	}

	return data.NewParameter(name, iae)
}
