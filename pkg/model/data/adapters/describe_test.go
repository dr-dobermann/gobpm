package adapters_test

import (
	"context"
	"testing"
	"time"

	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/adapters"
	"github.com/stretchr/testify/require"
)

// subject is the struct that the wrong tables describe. It never gets a table.
type subject struct {
	A      int
	B      int
	List   []int
	Subs   []part
	Map    map[string]int
	Sub    part
	Ref    *part
	Num    *int
	Val    data.Value
	Vals   valueList
	VMap   valueMap
	VPtr   valuePtr
	Arr    [2]int
	At     time.Time
	hidden int
}

// valueList, valueMap and valuePtr are data.Value themselves.
type (
	valueList []int
	valueMap  map[string]int
	valuePtr  = *countValue
)

func (valueList) Get(context.Context) any           { return nil }
func (valueList) Update(context.Context, any) error { return nil }
func (valueList) Lock()                             {}
func (valueList) Unlock()                           {}
func (valueList) Type() string                      { return "" }
func (v valueList) Clone() data.Value               { return append(valueList{}, v...) }

func (valueMap) Get(context.Context) any           { return nil }
func (valueMap) Update(context.Context, any) error { return nil }
func (valueMap) Lock()                             {}
func (valueMap) Unlock()                           {}
func (valueMap) Type() string                      { return "" }
func (v valueMap) Clone() data.Value               { return v }

// hollow embeds a shape and holds none.
type hollow struct{ adapters.Shape[int] }

// TestDescribeRefuses (SRD-098 T-3) covers every row of §3.2. The right member before the
// wrong one has to leave no trace.
func TestDescribeRefuses(t *testing.T) {
	type m = adapters.Member[subject]

	other := &subject{}
	a := func(s *subject) *int { return &s.A }
	b := func(s *subject) *int { return &s.B }
	list := func(s *subject) *[]int { return &s.List }
	mp := func(s *subject) *map[string]int { return &s.Map }

	for name, tt := range map[string]struct {
		members []m
		class   string
		says    string
	}{
		"empty name": {[]m{adapters.Field("", b)}, errs.EmptyNotAllowed, "no name"},
		"name with a dot": {[]m{adapters.Field("b.c", b)}, errs.InvalidParameter,
			"reserved character"},
		"name twice": {[]m{adapters.Field("a", b)}, errs.DuplicateObject, `"a"`},
		"no function": {[]m{adapters.Field[subject, int]("b", nil)},
			errs.EmptyNotAllowed, "no function"},
		"no shape":    {[]m{adapters.Part("b", b, nil)}, errs.EmptyNotAllowed, "no shape"},
		"zero member": {[]m{{}}, errs.EmptyNotAllowed, "member 1"},
		"hollow shape": {[]m{adapters.Part("b", b, hollow{})},
			errs.InvalidParameter, "panics"},
		"no inner shape": {[]m{adapters.Part("l", list, adapters.List[[]int, int](nil))},
			errs.EmptyNotAllowed, "no inner shape"},

		"nil address": {[]m{adapters.Field("b", func(*subject) *int { return nil })},
			errs.InvalidParameter, "returns nil"},
		"panic": {[]m{adapters.Field("b", func(s *subject) *int { return &s.List[5] })},
			errs.InvalidParameter, "panics"},
		"behind a pointer": {[]m{adapters.Field("b",
			func(s *subject) *string { return &s.Ref.Name })},
			errs.InvalidParameter, "panics"},
		"another object": {[]m{adapters.Field("b", func(*subject) *int { return &other.B })},
			errs.InvalidParameter, "of the struct itself"},
		"field of a nested struct": {[]m{adapters.Field("b",
			func(s *subject) *string { return &s.Sub.Name })},
			errs.InvalidParameter, "of the struct itself"},
		"element of an array": {[]m{adapters.Field("b",
			func(s *subject) *int { return &s.Arr[0] })},
			errs.InvalidParameter, "of the struct itself"},
		"field twice": {[]m{adapters.Field("b", a)}, errs.DuplicateObject,
			"the same field"},

		"scalar list": {[]m{adapters.Field("l", list)}, errs.InvalidParameter, "scalar"},
		"scalar map":  {[]m{adapters.Field("m", mp)}, errs.InvalidParameter, "scalar"},
		"scalar struct": {[]m{adapters.Field("s", func(s *subject) *part { return &s.Sub })},
			errs.InvalidParameter, "scalar"},
		"scalar pointer": {[]m{adapters.Field("r", func(s *subject) **part { return &s.Ref })},
			errs.InvalidParameter, "scalar"},
		"scalar value": {[]m{adapters.Field("v", func(s *subject) *data.Value { return &s.Val })},
			errs.InvalidParameter, "scalar"},
		"scalar in a list": {[]m{adapters.Part("s", func(s *subject) *[]part { return &s.Subs },
			adapters.List[[]part](adapters.Scalar[part]()))},
			errs.InvalidParameter, "part isn't a scalar"},
		"scalar behind a pointer": {[]m{adapters.Part("r",
			func(s *subject) **part { return &s.Ref },
			adapters.Pointer[*part](adapters.Scalar[part]()))},
			errs.InvalidParameter, "part isn't a scalar"},
		"no shape in a map": {[]m{adapters.Part("m", mp,
			adapters.Map[map[string]int, string, int](nil))},
			errs.EmptyNotAllowed, "no inner shape"},

		"list that is a value": {[]m{adapters.Part("v",
			func(s *subject) *valueList { return &s.Vals },
			adapters.List[valueList](adapters.Scalar[int]()))},
			errs.InvalidParameter, "by Of"},
		"map that is a value": {[]m{adapters.Part("v",
			func(s *subject) *valueMap { return &s.VMap },
			adapters.Map[valueMap](adapters.Scalar[int]()))},
			errs.InvalidParameter, "by Of"},
		"pointer that is a value": {[]m{adapters.Part("v",
			func(s *subject) *valuePtr { return &s.VPtr },
			adapters.Pointer[valuePtr](adapters.Of[countValue]()))},
			errs.InvalidParameter, "by Of"},
		"pointer to no struct": {[]m{adapters.Part("n",
			func(s *subject) **int { return &s.Num },
			adapters.Pointer[*int](adapters.Scalar[int]()))},
			errs.InvalidParameter, "point to a struct"},
	} {
		t.Run(name, func(t *testing.T) {
			err := adapters.Describe(append([]m{adapters.Field("a", a)}, tt.members...)...)

			var ae *errs.ApplicationError
			require.ErrorAs(t, err, &ae)
			require.True(t, ae.HasClass(tt.class), ae.Classes)
			require.ErrorContains(t, err, "Describe: adapters_test.subject")
			require.ErrorContains(t, err, tt.says)

			// the type is read by reflection as before
			require.Contains(t,
				adapters.MustWrap(&subject{}).(data.Record).Keys(), "List")
		})
	}
}

// TestDescribeRefusesType (SRD-098 T-3): only a struct has a table, and only one.
func TestDescribeRefusesType(t *testing.T) {
	var ae *errs.ApplicationError

	require.ErrorAs(t, adapters.Describe[int](), &ae)
	require.True(t, ae.HasClass(errs.TypeCastingError))
	require.ErrorAs(t, adapters.Describe[*part](), &ae)
	require.True(t, ae.HasClass(errs.TypeCastingError))

	type once struct{ A, B int }

	a := adapters.Field("a", func(o *once) *int { return &o.A })
	b := adapters.Field("b", func(o *once) *int { return &o.B })

	require.NoError(t, adapters.Describe(a))
	require.ErrorAs(t, adapters.Describe(b), &ae)
	require.True(t, ae.HasClass(errs.DuplicateObject))
	require.Equal(t, []string{"a"}, adapters.MustWrap(&once{}).(data.Record).Keys())

	require.Panics(t, func() { adapters.MustDescribe(b) })
}

// TestDescribeOrder (SRD-098 T-3): a process sees the fields in the order of the struct;
// fields without a size share a place and keep the order of the table.
func TestDescribeOrder(t *testing.T) {
	type (
		none    struct{}
		ordered struct {
			A      int
			N1, N2 none
			B      string
			hidden bool
		}
	)

	require.NoError(t, adapters.Describe(
		adapters.Field("hidden", func(o *ordered) *bool { return &o.hidden }),
		adapters.Field("b", func(o *ordered) *string { return &o.B }),
		adapters.Field("n2", func(o *ordered) *none { return &o.N2 }),
		adapters.Field("n1", func(o *ordered) *none { return &o.N1 }),
		adapters.Field("a", func(o *ordered) *int { return &o.A })))

	rec := adapters.MustWrap(&ordered{A: 1, B: "b", hidden: true}).(data.Record)
	require.Equal(t, []string{"a", "n2", "n1", "b", "hidden"}, rec.Keys())
	require.Equal(t, 1, fieldOf(t, rec, "a").Get(ctxb()))
	require.Equal(t, "b", fieldOf(t, rec, "b").Get(ctxb()))
	require.Equal(t, true, fieldOf(t, rec, "hidden").Get(ctxb()))

	type three struct{ N1, N2 none }

	n := adapters.Field("x", func(o *three) *none { return &o.N1 })

	var ae *errs.ApplicationError
	require.ErrorAs(t, adapters.Describe(n,
		adapters.Field("y", func(o *three) *none { return &o.N2 }),
		adapters.Field("z", func(o *three) *none { return &o.N2 })), &ae)
	require.True(t, ae.HasClass(errs.DuplicateObject))
}

// TestEmptyTable (SRD-098 T-3): a type described without members is a scalar.
func TestEmptyTable(t *testing.T) {
	type (
		money struct{ Units int }
		bill  struct {
			Sum money `gobpm:"sum"`
		}
	)

	require.NoError(t, adapters.Describe[money]())

	was := adapters.MustWrap(&bill{money{1}})
	now := adapters.MustWrap(&bill{money{2}})

	require.False(t, data.IsComposite(fieldOf(t, was.(data.Record), "sum")))

	got, err := data.DiffValues("b", was, now)
	require.NoError(t, err)
	require.Equal(t, []data.Change{{Path: "b.sum", Type: data.ValueUpdated}}, got)
}
