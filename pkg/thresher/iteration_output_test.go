package thresher_test

import (
	"context"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/goexpr"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/model/service/gooper"
	"github.com/stretchr/testify/require"
)

// TestTheResultOfAnIterationIsItsOwnOutput covers FIX-091 T-1: a task declares an output whose
// name isn't the id of its item, and each iteration gives its own value, not that of another one.
func TestTheResultOfAnIterationIsItsOwnOutput(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	// the key of a result is the result itself, times ten
	key := goexpr.Must(nil, data.MustItemDefinition(values.NewVariable("")),
		func(ctx context.Context, ds data.Source) (data.Value, error) {
			d, err := ds.Find(ctx, "result")
			if err != nil {
				return nil, err
			}

			n, _ := d.Value().Get(ctx).(int)

			return values.NewVariable(strconv.Itoa(n * 10)), nil
		})

	loop := func(o activities.StandardLoopOption) activities.LoopCharacteristics {
		sl, err := activities.NewStandardLoop(loopCounterLt(t, 3), o)
		require.NoError(t, err)

		return sl
	}
	multi := func(opts ...activities.MultiInstanceOption) activities.LoopCharacteristics {
		mi, err := activities.NewMultiInstance(
			append(opts, activities.WithCardinality(intExpr(t, 3)))...)
		require.NoError(t, err)

		return mi
	}
	list := activities.WithOutputCollection("all", "result")

	for name, tc := range map[string]struct {
		lc     activities.LoopCharacteristics
		sorted bool
		keyed  bool
	}{
		"loop": {lc: loop(activities.WithLoopResultArray("all", "result")), sorted: true},
		"loop, keyed": {
			lc: loop(activities.WithLoopResultMap("all", "result", key)), keyed: true},
		"sequential": {lc: multi(list, activities.WithSequential()), sorted: true},
		"parallel":   {lc: multi(list)},
		"parallel, keyed": {
			lc: multi(activities.WithResultMap("all", "result", key)), keyed: true},
	} {
		t.Run(name, func(t *testing.T) {
			var (
				runs atomic.Int32
				mu   sync.Mutex
				got  []any
				keys = map[string]any{}
			)

			op, err := gooper.New("work",
				func(context.Context, service.DataReader, *data.ItemDefinition,
				) (*data.ItemDefinition, error) {
					return data.MustItemDefinition(
						values.NewVariable(int(runs.Add(1))), foundation.WithID("item")), nil
				})
			require.NoError(t, err)

			work, err := activities.NewServiceTask("work", op, activities.WithLoop(tc.lc),
				activities.WithParameters(data.Output, data.MustParameter("result",
					data.MustItemAwareElement(
						data.MustItemDefinition(values.NewVariable(0), foundation.WithID("item")),
						data.UnavailableDataState))))
			require.NoError(t, err)

			readOp, err := gooper.New("read",
				func(ctx context.Context, r service.DataReader, _ *data.ItemDefinition,
				) (*data.ItemDefinition, error) {
					d, err := r.GetData("all")
					if err != nil {
						return nil, err
					}

					mu.Lock()
					defer mu.Unlock()

					if m, ok := d.Value().(data.Map); ok {
						for _, k := range m.Keys() {
							v, err := m.Entry(ctx, k)
							if err != nil {
								return nil, err
							}

							keys[k] = v
						}

						return nil, nil
					}

					got = d.Value().(data.Collection).GetAll(ctx)

					return nil, nil
				})
			require.NoError(t, err)

			read, err := activities.NewServiceTask("read", readOp, activities.WithoutParams())
			require.NoError(t, err)

			p, err := process.New("results")
			require.NoError(t, err)
			fillChain(t, p, work, read)
			require.NoError(t, runFlows(t, p))

			mu.Lock()
			defer mu.Unlock()

			switch {
			case tc.keyed:
				require.Equal(t, map[string]any{"10": 1, "20": 2, "30": 3}, keys)
			case tc.sorted:
				require.Equal(t, []any{1, 2, 3}, got)
			default:
				require.ElementsMatch(t, []any{1, 2, 3}, got)
			}
		})
	}
}
