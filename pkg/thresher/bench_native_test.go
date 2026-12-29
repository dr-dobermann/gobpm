package thresher_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/adapters"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/model/service/gooper"
	"github.com/dr-dobermann/gobpm/pkg/observability"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// benchLine and benchDoc are the document that a task stores.
type benchLine struct {
	SKU   string
	Price int
}
type benchDoc struct {
	Lines []benchLine
	Total int
}

// muteLog drops the records of the engine.
type muteLog struct{ observability.Logger }

func (muteLog) Debug(string, ...any) {}
func (muteLog) Info(string, ...any)  {}
func (muteLog) Warn(string, ...any)  {}
func (muteLog) Error(string, ...any) {}

// BenchmarkInstance runs an instance of five tasks, each of which stores a wrapped
// document of so many lines; 0 lines stand for a plain number.
func BenchmarkInstance(b *testing.B) {
	for _, n := range []int{0, 10, 1000} {
		b.Run(fmt.Sprint("lines ", n), func(b *testing.B) {
			ctx := b.Context()
			doc := func(i int) data.Value {
				if n == 0 {
					return values.NewVariable(i)
				}
				d := &benchDoc{Total: i, Lines: make([]benchLine, n)}
				return adapters.MustWrap(d)
			}
			must := func(err error) {
				if err != nil {
					b.Fatal(err)
				}
			}
			must(data.CreateDefaultStates())
			p, err := process.New("bench", foundation.WithID("bench"))
			must(err)
			start, err := events.NewStartEvent("start")
			must(err)
			must(p.Add(start))
			var last flow.SequenceSource = start
			for i := range 5 {
				op, err := gooper.New(fmt.Sprint("op", i), func(context.Context, service.DataReader, *data.ItemDefinition) (*data.ItemDefinition, error) {
					return data.NewItemDefinition(doc(i), foundation.WithID("doc"))
				})
				must(err)
				t, err := activities.NewServiceTask(fmt.Sprint("t", i), op, activities.WithoutParams())
				must(err)
				must(p.Add(t))
				_, err = flow.Link(last, t)
				must(err)
				last = t
			}
			end, err := events.NewEndEvent("end")
			must(err)
			must(p.Add(end))
			_, err = flow.Link(last, end)
			must(err)
			th, err := thresher.New("bench", thresher.WithoutBanner(), thresher.WithoutStartupConfig(), thresher.WithLogger(muteLog{}))
			must(err)
			must(th.Run(ctx))
			_, err = th.RegisterProcess(p)
			must(err)
			b.ReportAllocs()
			for b.Loop() {
				h, err := th.StartLatest("bench")
				must(err)
				_, err = h.WaitCompletion(ctx)
				must(err)
			}
		})
	}
}
