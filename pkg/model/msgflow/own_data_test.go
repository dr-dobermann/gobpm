package msgflow_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/messaging"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/msgflow"
	"github.com/dr-dobermann/gobpm/pkg/renv"
)

// ownerBroker counts the messages of one sender, and those that carry the data of
// another.
type ownerBroker struct {
	messaging.MessageBroker
	want      int
	sent, bad *atomic.Int32
}

func (b *ownerBroker) Publish(_ context.Context, e messaging.Envelope) error {
	b.sent.Add(1)

	if e.Payload != b.want {
		b.bad.Add(1)
	}

	return nil
}

// ownEnv is the environment of one sender, with its own datum.
type ownEnv struct {
	renv.RuntimeEnvironment
	d data.Data
	b messaging.MessageBroker
}

func (e *ownEnv) GetDataByID(string) (data.Data, error)  { return e.d, nil }
func (e *ownEnv) MessageBroker() messaging.MessageBroker { return e.b }

// FIX-051 T-5: parallel iterations share the message of their Send Task, and each sends
// its own data.
func TestEachSenderSendsItsOwnData(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	msg := bpmncommon.MustMessage("m", data.MustItemDefinition(
		values.NewVariable(0), foundation.WithID("i")))

	var (
		bad  atomic.Int32
		sent [8]atomic.Int32
		wg   sync.WaitGroup
	)

	for g := range sent {
		re := &ownEnv{
			d: readyParam("i", g+1),
			b: &ownerBroker{want: g + 1, sent: &sent[g], bad: &bad},
		}

		wg.Go(func() {
			for range 5000 {
				if err := msgflow.Send(context.Background(), re, msg, nil); err != nil {
					t.Error(err)

					return
				}
			}
		})
	}

	wg.Wait()
	require.Zero(t, bad.Load(), "messages with the data of another sender")

	for g := range sent {
		require.EqualValues(t, 5000, sent[g].Load(), "the messages of sender %d", g)
	}
}
