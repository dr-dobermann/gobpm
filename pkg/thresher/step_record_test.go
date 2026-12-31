package thresher_test

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/pkg/clock/clocktest"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/model/service/gooper"
	"github.com/dr-dobermann/gobpm/pkg/repository"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
)

// TestACompletedStepDoesNotRunAgainAfterACrash covers FIX-089 T-1: a crash in the third of
// three steps repeats this step only. Nothing in the process waits, so only the end of
// each step gives the engine an occasion to save.
func TestACompletedStepDoesNotRunAgainAfterACrash(t *testing.T) {
	for name, inside := range map[string]bool{
		"in the process": false, "in a Sub-Process": true,
	} {
		t.Run(name, func(t *testing.T) {
			var first, second, third atomic.Int32

			gate := make(chan struct{})
			steps := []flow.Element{
				countingTask(t, "first", &first, nil),
				countingTask(t, "second", &second, nil),
				heldStep(t, "third", &third, gate, nil),
			}

			p, err := process.New("steps", foundation.WithID("steps"))
			require.NoError(t, err)

			if inside {
				sp, err := activities.NewSubProcess("sp", foundation.WithID("sp"))
				require.NoError(t, err)

				fillChain(t, sp, steps...)
				steps = []flow.Element{sp}
			}

			fillChain(t, p, steps...)

			repo, clk := memrepo.New(), clocktest.New(dehydrationEpoch)
			cord := &storeLink{Repository: repo}

			th1, stop := waitEngine(t, "engine-1", cord, clk, membroker.New(),
				&annCollector{}, p)
			h, err := th1.StartLatest(p.ID())
			require.NoError(t, err)

			require.Eventually(t, func() bool {
				_, doc, err := loadDoc(repo, h.ID())
				if err != nil {
					return false
				}

				for i := range doc.Tracks {
					if doc.Tracks[i].NodeID == "third" {
						return true
					}
				}

				return false
			}, 5*time.Second, time.Millisecond, "the record shows the token at the third step")
			running(t, &third, 1)
			crash(cord, stop)

			clk.Advance(2 * leaseWindow)

			th2, _ := waitEngine(t, "engine-2", repo, clk, membroker.New(),
				&annCollector{}, p)
			running(t, &third, 2)
			close(gate)

			back, ok := th2.Instance(h.ID())
			require.True(t, ok)
			_, err = back.WaitCompletion(t.Context())
			require.NoError(t, err)

			require.EqualValues(t, 1, first.Load())
			require.EqualValues(t, 1, second.Load())
			require.EqualValues(t, 2, third.Load())
		})
	}
}

// TestACompletedPassDoesNotRunAgainAfterACrash covers FIX-089 T-2: the passes of a looped
// task are saved one by one, whichever way it iterates.
func TestACompletedPassDoesNotRunAgainAfterACrash(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	loop, err := activities.NewStandardLoop(loopCounterLt(t, 4))
	require.NoError(t, err)

	mi, err := activities.NewMultiInstance(activities.WithSequential(),
		activities.WithCardinality(intExpr(t, 4)))
	require.NoError(t, err)

	for name, lc := range map[string]activities.LoopCharacteristics{
		"a Standard Loop": loop, "a sequential Multi-Instance": mi,
	} {
		t.Run(name, func(t *testing.T) {
			var runs atomic.Int32

			gate, second := make(chan struct{}), make(chan struct{})
			op, err := gooper.New("work",
				func(context.Context, service.DataReader, *data.ItemDefinition,
				) (*data.ItemDefinition, error) {
					switch n := runs.Add(1); {
					case n == 2:
						<-second
					case n >= 3:
						<-gate
					}

					return nil, nil
				})
			require.NoError(t, err)

			work, err := activities.NewServiceTask("work", op,
				activities.WithoutParams(), activities.WithLoop(lc),
				foundation.WithID("work"))
			require.NoError(t, err)

			p, err := process.New("passes", foundation.WithID("passes"))
			require.NoError(t, err)
			fillChain(t, p, work)

			repo, clk := memrepo.New(), clocktest.New(dehydrationEpoch)
			cord := &storeLink{Repository: repo}

			th1, stop := waitEngine(t, "engine-1", cord, clk, membroker.New(),
				&annCollector{}, p)
			h, err := th1.StartLatest(p.ID())
			require.NoError(t, err)

			// the arrival at the task is saved too, at any moment of the first passes, so
			// the second one is held until its own save is there
			passesDone(t, repo, h.ID(), 1)
			close(second)
			running(t, &runs, 3)
			passesDone(t, repo, h.ID(), 2)
			crash(cord, stop)

			clk.Advance(2 * leaseWindow)

			th2, _ := waitEngine(t, "engine-2", repo, clk, membroker.New(),
				&annCollector{}, p)
			running(t, &runs, 4) // the third pass again
			close(gate)

			back, ok := th2.Instance(h.ID())
			require.True(t, ok)
			_, err = back.WaitCompletion(t.Context())
			require.NoError(t, err)
			require.EqualValues(t, 5, runs.Load())
		})
	}
}

// passesDone waits until the record says that n passes of the only token's task are over.
func passesDone(t *testing.T, repo repository.Repository, id string, n int) {
	t.Helper()

	require.Eventually(t, func() bool {
		_, doc, err := loadDoc(repo, id)
		if err != nil || len(doc.Tracks) != 1 {
			return false
		}

		tr := &doc.Tracks[0]

		return tr.Pass != nil && tr.Pass.Ordinal == n ||
			tr.Iteration != nil && tr.Iteration.Completed == n
	}, 5*time.Second, time.Millisecond, "the record shows %d passes", n)
}

// tornSpy counts the records whose data isn't that of the steps which the record shows as
// over. Each step writes data of its own, because parallel ones end in any order.
type tornSpy struct {
	repository.Repository
	saves atomic.Int32
	torn  atomic.Int32
}

func (s *tornSpy) Save(ctx context.Context, rec repository.InstanceRecord) error {
	doc, err := checkpoint.Unmarshal(rec.Payload)
	if err != nil {
		return err
	}

	s.saves.Add(1)

	total := 0

	for _, sc := range doc.Scopes {
		dd, err := checkpoint.DecodeData(ctx, sc.Data)
		if err != nil {
			return err
		}

		for _, d := range dd {
			if strings.HasPrefix(d.Name(), "result-") {
				total++
			}
		}
	}

	for i := range doc.Tracks {
		tr, done := &doc.Tracks[i], 0

		if _, err := fmt.Sscanf(tr.NodeID, "step-%d", &done); err != nil {
			continue
		}

		if tr.Pass != nil {
			done = tr.Pass.Ordinal
		}

		if tr.Iteration != nil {
			done = max(done, tr.Iteration.Completed)
		}

		if total != done {
			s.torn.Add(1)
		}
	}

	return s.Repository.Save(ctx, rec)
}

// TestARecordHoldsTheDataOfItsSteps covers FIX-089 T-3: a token works on while the record is
// read, and the record must have the data of a step and the position behind it, or neither. A
// large property makes the reading slow, so a token gets ahead in nearly every record.
func TestARecordHoldsTheDataOfItsSteps(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	const steps = 20

	loop, err := activities.NewStandardLoop(loopCounterLt(t, steps))
	require.NoError(t, err)

	mi, err := activities.NewMultiInstance(activities.WithSequential(),
		activities.WithCardinality(intExpr(t, steps)))
	require.NoError(t, err)

	par, err := activities.NewMultiInstance(activities.WithCardinality(intExpr(t, steps)))
	require.NoError(t, err)

	for name, how := range map[string][]options.Option{
		"tasks in a row":              nil,
		"a Standard Loop":             {activities.WithLoop(loop)},
		"a sequential Multi-Instance": {activities.WithLoop(mi)},
		"a parallel Multi-Instance":   {activities.WithLoop(par)},
	} {
		t.Run(name, func(t *testing.T) {
			var total atomic.Int32

			tasks := steps
			if how != nil {
				tasks = 1
			}

			chain := make([]flow.Element, 0, tasks)

			for i := range tasks {
				id := fmt.Sprintf("step-%d", i)
				op, err := gooper.New(id,
					func(context.Context, service.DataReader, *data.ItemDefinition,
					) (*data.ItemDefinition, error) {
						n := int(total.Add(1))

						return data.MustItemDefinition(values.NewVariable(n),
							foundation.WithID(fmt.Sprintf("result-%d", n))), nil
					})
				require.NoError(t, err)

				st, err := activities.NewServiceTask(id, op, append([]options.Option{
					activities.WithoutParams(), foundation.WithID(id),
				}, how...)...)
				require.NoError(t, err)

				chain = append(chain, st)
			}

			p, err := process.New("torn", foundation.WithID("torn"),
				data.WithProperties(data.MustProperty("ballast",
					data.MustItemDefinition(values.NewArray(make([]int, 1000)...)),
					data.ReadyDataState)))
			require.NoError(t, err)
			fillChain(t, p, chain...)

			spy := &tornSpy{Repository: memrepo.New()}
			th, _ := waitEngine(t, "engine-1", spy, clocktest.New(dehydrationEpoch),
				membroker.New(), &annCollector{}, p)

			h, err := th.StartLatest(p.ID())
			require.NoError(t, err)
			_, err = h.WaitCompletion(t.Context())
			require.NoError(t, err)

			require.EqualValues(t, steps, total.Load())
			require.Greater(t, spy.saves.Load(), int32(5))
			require.Zero(t, spy.torn.Load())
		})
	}
}
