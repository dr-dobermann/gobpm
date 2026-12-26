package values

import (
	"context"
	"strconv"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
)

// SetPath sets v at the structural path within root — a path relative to root,
// "items[0].price" or "[0].total" (ADR-011 v.6 §2.9.3). It walks to the parent
// of the last step, creating missing intermediate records/lists on a permissive
// dynamic target (a following ".field" → a values.Record, a following "[i]" → a
// values.Array), then sets the last step via Record.SetField or
// Collection.SetAt. An empty path is an error — a whole-value write is
// Value.Update.
//
// It lives in `values` (not `data`) because auto-vivify constructs concrete
// values.Record / values.Array, and `data` cannot import `values`.
func SetPath(
	ctx context.Context, root data.Value, path string, v data.Value,
) error {
	steps, err := data.ParsePath(path)
	if err != nil {
		return err
	}

	if len(steps) == 0 {
		return errs.New(
			errs.M("SetPath: an empty path — a whole-value write is Value.Update"),
			errs.C(errorClass, errs.InvalidParameter))
	}

	parent, err := walkToParent(ctx, root, steps)
	if err != nil {
		return err
	}

	return setLast(ctx, parent, steps[len(steps)-1], v)
}

// walkToParent descends steps[:len-1] from root, creating a missing intermediate
// per the NEXT step's kind on a permissive dynamic parent, and returns the owner
// of the last step.
func walkToParent(
	ctx context.Context, root data.Value, steps []data.Step,
) (data.Value, error) {
	cur := root

	for i := 0; i < len(steps)-1; i++ {
		child, err := descendOrVivify(ctx, cur, steps[i], steps[i+1])
		if err != nil {
			return nil, err
		}

		cur = child
	}

	return cur, nil
}

// descendOrVivify takes one step into cur, creating the child (typed per next)
// when it is missing on a permissive dynamic parent. A typed parent that refuses
// the new child surfaces its own error.
//
// The new child is read back from cur: a container may keep a clone of what it is
// given, as a wrapped struct does, and a write into the original would be lost.
func descendOrVivify(
	ctx context.Context, cur data.Value, step, next data.Step,
) (data.Value, error) {
	child, found, err := descend(ctx, cur, step)
	if found || err != nil {
		return child, err
	}

	err = setLast(ctx, cur, step, vivify(next))
	if err != nil {
		return nil, err
	}

	child, found, err = descend(ctx, cur, step)
	if err == nil && !found {
		return nil, notWritable(stepLabel(step),
			"keeping what is stored into it", cur)
	}

	return child, err
}

// descend takes one step into cur. It is false if cur has no such child, and an
// error if the child can't be entered.
func descend(
	ctx context.Context, cur data.Value, step data.Step,
) (data.Value, bool, error) {
	var (
		raw  any
		err  error
		want string
	)

	switch c := cur.(type) {
	case data.Record:
		if step.Field == "" {
			return nil, false, wrongContainer(step, cur)
		}

		raw, err = c.Field(ctx, step.Field)
		want = "a navigable field"

	case data.Map:
		if step.Key == "" {
			return nil, false, wrongContainer(step, cur)
		}

		raw, err = c.Entry(ctx, step.Key)
		want = "a navigable entry"

	case data.Collection:
		if step.Field != "" || step.Key != "" {
			return nil, false, wrongContainer(step, cur)
		}

		raw, err = c.GetAt(ctx, step.Index)
		want = "a navigable element"

	default:
		return nil, false, wrongContainer(step, cur)
	}

	if err != nil {
		return nil, false, nil // missing: the caller creates it
	}

	child, ok := raw.(data.Value)
	if !ok {
		return nil, false, notWritable(stepLabel(step), want, cur)
	}

	return child, true, nil
}

// wrongContainer is the error of a step into a value of another kind.
func wrongContainer(step data.Step, got data.Value) error {
	want := "a list"

	if step.Field != "" {
		want = "a record"
	} else if step.Key != "" {
		want = "a map"
	}

	return notWritable(stepLabel(step), want, got)
}

// stepLabel renders a step as the path spells it.
func stepLabel(step data.Step) string {
	if step.Field != "" {
		return "." + step.Field
	}

	if step.Key != "" {
		return data.KeyLabel(step.Key)
	}

	return indexLabel(step.Index)
}

// setLast applies the final step as a set.
func setLast(
	ctx context.Context, parent data.Value, last data.Step, v data.Value,
) error {
	if last.Field != "" {
		rec, ok := parent.(data.Record)
		if !ok {
			return wrongContainer(last, parent)
		}

		return rec.SetField(ctx, last.Field, v)
	}

	if last.Key != "" {
		m, ok := parent.(data.Map)
		if !ok {
			return wrongContainer(last, parent)
		}

		return m.SetEntry(ctx, last.Key, v)
	}

	col, ok := parent.(data.Collection)
	if !ok {
		return wrongContainer(last, parent)
	}

	return col.SetAt(ctx, last.Index, v)
}

// vivify builds a fresh empty dynamic container for a missing intermediate: a
// following field step needs a record, a following key step needs a map, a
// following index step needs a list.
func vivify(next data.Step) data.Value {
	switch {
	case next.Field != "":
		return EmptyRecord()

	case next.Key != "":
		return EmptyMap[data.Value]()

	default:
		return NewArray[data.Value]()
	}
}

func indexLabel(i int) string {
	return "[" + strconv.Itoa(i) + "]"
}

func notWritable(step, want string, got data.Value) error {
	return errs.New(
		errs.M("cannot set %q: the container is not %s (is %s)",
			step, want, got.Type()),
		errs.C(errorClass, errs.InvalidParameter))
}
