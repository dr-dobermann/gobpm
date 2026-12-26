package msgflow_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/dr-dobermann/gobpm/generated/mockdata"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/goexpr"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	exprgo "github.com/dr-dobermann/gobpm/pkg/model/expression/goexpr"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/msgflow"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// fieldExpr builds a MessagePath that reads field from the payload map (which
// the payload source exposes under the message item id "order"). missing addr
// makes Find fail.
func fieldExpr(t *testing.T, field, addr string) data.FormalExpression {
	t.Helper()

	return goexpr.Must(nil,
		data.MustItemDefinition(values.NewVariable("")),
		func(ctx context.Context, ds data.Source) (data.Value, error) {
			d, err := ds.Find(ctx, addr)
			if err != nil {
				return nil, err
			}

			m, _ := d.Value().Get(ctx).(map[string]any)

			return values.NewVariable(fmt.Sprint(m[field])), nil
		})
}

// corrKey builds a CorrelationKey over msg with one property per (field, addr).
func corrKey(
	t *testing.T, msg *bpmncommon.Message, fields [][2]string,
) *bpmncommon.CorrelationKey {
	t.Helper()

	props := make([]bpmncommon.CorrelationProperty, 0, len(fields))
	for _, fa := range fields {
		re, err := bpmncommon.NewCorrelationPropertyRetrievalExpression(
			fieldExpr(t, fa[0], fa[1]), msg)
		require.NoError(t, err)

		prop, err := bpmncommon.NewCorrelationProperty(fa[0], "string",
			[]bpmncommon.CorrelationPropertyRetrievalExpression{*re})
		require.NoError(t, err)

		props = append(props, *prop)
	}

	key, err := bpmncommon.NewCorrelationKey("orderKey", props)
	require.NoError(t, err)

	return key
}

func msg(t *testing.T) *bpmncommon.Message {
	t.Helper()

	return bpmncommon.MustMessage("order placed",
		data.MustItemDefinition(values.NewVariable(map[string]any{}),
			foundation.WithID("order")))
}

func TestDeriveKey(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	ctx := context.Background()
	eng := exprgo.New()
	m := msg(t)
	payload := map[string]any{"orderId": "ORD-1", "customerId": "C-9"}

	t.Run("composite key from all properties", func(t *testing.T) {
		key := corrKey(t, m, [][2]string{{"orderId", "order"}, {"customerId", "order"}})

		k, ok, err := msgflow.DeriveKey(ctx, eng, key, m, payload)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, "ORD-1\x1fC-9", k)
	})

	t.Run("property with no expression for the message is invalid", func(t *testing.T) {
		// the retrieval expression's MessageRef is a different message.
		other := bpmncommon.MustMessage("other",
			data.MustItemDefinition(values.NewVariable(map[string]any{}),
				foundation.WithID("order")))
		key := corrKey(t, other, [][2]string{{"orderId", "order"}})

		_, ok, err := msgflow.DeriveKey(ctx, eng, key, m, payload)
		require.NoError(t, err)
		require.False(t, ok)
	})

	t.Run("evaluation failure surfaces an error", func(t *testing.T) {
		// the expression reads a non-existent source address.
		key := corrKey(t, m, [][2]string{{"orderId", "nope"}})

		_, ok, err := msgflow.DeriveKey(ctx, eng, key, m, payload)
		require.Error(t, err)
		require.False(t, ok)
	})

	t.Run("nil arguments rejected", func(t *testing.T) {
		key := corrKey(t, m, [][2]string{{"orderId", "order"}})

		_, _, err := msgflow.DeriveKey(ctx, nil, key, m, payload)
		require.Error(t, err)

		_, _, err = msgflow.DeriveKey(ctx, eng, nil, m, payload)
		require.Error(t, err)

		_, _, err = msgflow.DeriveKey(ctx, eng, key, nil, payload)
		require.Error(t, err)
	})
}

// TestDeriveKeyPresentButNilValue covers FIX-014 1.7: a retrieval expression
// that yields a present Value carrying no payload (Get == nil) fails correlation
// (ok == false) rather than stamping a "<nil>" key part.
//
// A list, a record and a map give no key either (FIX-043): printed, an empty one
// would match every other empty one.
func TestDeriveKeyPresentButNilValue(t *testing.T) {
	for name, v := range map[string]data.Value{
		"nil":    values.NewVariable[any](nil),
		"list":   values.NewArray[int](),
		"record": values.EmptyRecord(),
		"map":    values.EmptyMap[int](),
	} {
		t.Run(name, func(t *testing.T) { deriveNoKey(t, v) })
	}
}

func deriveNoKey(t *testing.T, v data.Value) {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	ctx := context.Background()
	eng := exprgo.New()
	m := msg(t)
	payload := map[string]any{"orderId": "ORD-1"}

	// a FormalExpression yielding a present Value whose Get is nil. The real
	// goexpr engine can't pass nil through its result-Update machinery, so a
	// mock models the present-but-empty optional field directly; exprgo just
	// delegates to the expression's Evaluate.
	expr := mockdata.NewMockFormalExpression(t)
	expr.EXPECT().Evaluate(mock.Anything, mock.Anything).
		Return(v, nil)

	re, err := bpmncommon.NewCorrelationPropertyRetrievalExpression(expr, m)
	require.NoError(t, err)

	prop, err := bpmncommon.NewCorrelationProperty("orderId", "string",
		[]bpmncommon.CorrelationPropertyRetrievalExpression{*re})
	require.NoError(t, err)

	key, err := bpmncommon.NewCorrelationKey("orderKey",
		[]bpmncommon.CorrelationProperty{*prop})
	require.NoError(t, err)

	_, ok, err := msgflow.DeriveKey(ctx, eng, key, m, payload)
	require.NoError(t, err)
	require.False(t, ok, "a present-but-nil value must not yield a key")
}

// TestDeriveKeyAbsentValue covers the sibling guard of FIX-014 1.7: an
// expression that yields no Value at all (nil) also fails correlation.
func TestDeriveKeyAbsentValue(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	ctx := context.Background()
	eng := exprgo.New()
	m := msg(t)
	payload := map[string]any{"orderId": "ORD-1"}

	expr := mockdata.NewMockFormalExpression(t)
	expr.EXPECT().Evaluate(mock.Anything, mock.Anything).
		Return(nil, nil)

	re, err := bpmncommon.NewCorrelationPropertyRetrievalExpression(expr, m)
	require.NoError(t, err)

	prop, err := bpmncommon.NewCorrelationProperty("orderId", "string",
		[]bpmncommon.CorrelationPropertyRetrievalExpression{*re})
	require.NoError(t, err)

	key, err := bpmncommon.NewCorrelationKey("orderKey",
		[]bpmncommon.CorrelationProperty{*prop})
	require.NoError(t, err)

	_, ok, err := msgflow.DeriveKey(ctx, eng, key, m, payload)
	require.NoError(t, err)
	require.False(t, ok, "an absent value must not yield a key")
}

// TestMissingKeyProperties covers SRD-033's static coverage check — the
// registration-time counterpart of DeriveKey's runtime ok=false: it names the
// key properties that declare no retrieval expression for a message.
func TestMissingKeyProperties(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	m := msg(t)
	key := corrKey(t, m,
		[][2]string{{"id", "order"}, {"region", "order"}})

	// every property declares an expression for m — full coverage.
	require.Empty(t, msgflow.MissingKeyProperties(key, m))

	// a foreign message covers nothing — every property is missing.
	other := bpmncommon.MustMessage("other",
		data.MustItemDefinition(values.NewVariable(map[string]any{}),
			foundation.WithID("other")))
	require.Equal(t, []string{"id", "region"},
		msgflow.MissingKeyProperties(key, other))

	// a nil key has nothing to cover; a nil message can populate nothing.
	require.Nil(t, msgflow.MissingKeyProperties(nil, m))
	require.Equal(t, []string{"id", "region"},
		msgflow.MissingKeyProperties(key, nil))
}

// TestKeyPart (FIX-043): only a scalar payload can be a part of a key.
func TestKeyPart(t *testing.T) {
	ctx := context.Background()

	for want, v := range map[string]data.Value{
		"":   values.NewVariable(""),
		"7":  values.NewVariable(7),
		"ab": values.NewVariable("ab"),
	} {
		got, ok := msgflow.KeyPart(ctx, v)
		require.True(t, ok)
		require.Equal(t, want, got)
	}

	ring := map[string]any{}
	ring["me"] = ring

	for name, v := range map[string]data.Value{
		"no value":    nil,
		"nil payload": values.NewVariable[any](nil),
		"nil pointer": values.NewVariable[*int](nil),
		"pointer":     values.NewVariable(new(int)),
		"ring":        values.NewVariable(ring),
		"raw slice":   values.NewVariable([]int{1}),
		"list":        values.NewArray(1),
	} {
		got, ok := msgflow.KeyPart(ctx, v)
		require.False(t, ok, name)
		require.Empty(t, got, name)
	}
}
