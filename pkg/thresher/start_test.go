package thresher_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/messaging"
	"github.com/dr-dobermann/gobpm/pkg/messaging/membroker"
	"github.com/dr-dobermann/gobpm/pkg/model/activities"
	"github.com/dr-dobermann/gobpm/pkg/model/bpmncommon"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/goexpr"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
	"github.com/dr-dobermann/gobpm/pkg/model/events"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
	"github.com/dr-dobermann/gobpm/pkg/model/foundation"
	"github.com/dr-dobermann/gobpm/pkg/model/options"
	"github.com/dr-dobermann/gobpm/pkg/model/process"
	"github.com/dr-dobermann/gobpm/pkg/repository"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/dr-dobermann/gobpm/pkg/thresher"
)

// hostSteps is what an engine asks of its host, in this order. A hook of a step runs
// before it and may refuse it.
type hostSteps struct {
	// last is an instance that the store lists after all others, and doesn't have.
	last  string
	hooks map[string]func() error
	seen  []string
	mu    sync.Mutex
}

func (s *hostSteps) on(step string, do func() error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.hooks == nil {
		s.hooks = map[string]func() error{}
	}

	s.hooks[step] = do
}

func (s *hostSteps) refuseOnce(step string) {
	var refused atomic.Bool

	s.on(step, func() error {
		if refused.CompareAndSwap(false, true) {
			return errors.New(step + " refused")
		}

		return nil
	})
}

func (s *hostSteps) step(name string) error {
	s.mu.Lock()
	s.seen = append(s.seen, name)
	do := s.hooks[name]
	s.mu.Unlock()

	if do == nil {
		return nil
	}

	return do()
}

func (s *hostSteps) all() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Clone(s.seen)
}

type steppedStore struct {
	repository.Repository
	*hostSteps
}

func (r steppedStore) Start(context.Context) error   { return r.step("store start") }
func (r steppedStore) Stop(context.Context) error    { return r.step("store stop") }
func (r steppedStore) Migrate(context.Context) error { return r.step("migrate") }

func (r steppedStore) RegisterGroup(ctx context.Context, group string) error {
	if err := r.step("group"); err != nil {
		return err
	}

	return r.Repository.RegisterGroup(ctx, group)
}

func (r steppedStore) ListInFlight(
	ctx context.Context, group string, now time.Time,
) ([]string, error) {
	if err := r.step("list"); err != nil {
		return nil, err
	}

	ids, err := r.Repository.ListInFlight(ctx, group, now)
	if r.last != "" {
		ids = append(ids, r.last)
	}

	return ids, err
}

func (r steppedStore) Load(
	ctx context.Context, id string,
) (repository.InstanceRecord, bool, error) {
	if r.last != "" && id == r.last {
		if err := r.step("last"); err != nil {
			return repository.InstanceRecord{}, false, err
		}
	}

	return r.Repository.Load(ctx, id)
}

type steppedBroker struct {
	messaging.MessageBroker
	*hostSteps
}

func (b steppedBroker) Start(context.Context) error { return b.step("broker start") }
func (b steppedBroker) Stop(context.Context) error  { return b.step("broker stop") }

func (b steppedBroker) Subscribe(
	ctx context.Context, name string, keys ...string,
) (messaging.Subscription, error) {
	if err := b.step("subscribe " + name); err != nil {
		return nil, err
	}

	return b.MessageBroker.Subscribe(ctx, name, keys...)
}

// steppedEngine has not run yet.
func steppedEngine(
	t *testing.T, steps *hostSteps, repo repository.Repository,
	broker messaging.MessageBroker, ps ...*process.Process,
) *thresher.Thresher {
	t.Helper()

	th, err := thresher.New("stepped",
		thresher.WithoutBanner(), thresher.WithoutStartupConfig(),
		thresher.WithRepository(steppedStore{repo, steps}),
		thresher.WithMessageBroker(steppedBroker{broker, steps}),
		thresher.WithEngineGroup(recoveryGroup))
	require.NoError(t, err)

	for _, p := range ps {
		_, err = th.RegisterProcess(p)
		require.NoError(t, err)
	}

	return th
}

// run runs the engine until the test ends.
func run(t *testing.T, th *thresher.Thresher) {
	t.Helper()

	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	require.NoError(t, th.Run(ctx))
}

// startsBy is started by the trigger, runs the steps and tells who has got what.
func startsBy(
	t *testing.T, id string, trigger []options.Option, got chan<- string,
	steps ...flow.Element,
) *process.Process {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	p, err := process.New(id, foundation.WithID(id), data.WithProperties(
		data.MustProperty("items", data.MustItemDefinition(
			values.NewArray(id), foundation.WithID("items")), data.ReadyDataState)))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start", trigger...)
	require.NoError(t, err)

	end, err := events.NewEndEvent("end")
	require.NoError(t, err)

	chain := append([]flow.Element{start}, steps...)
	addChain(t, p, append(chain, tell(t, id+"-tell", "items", "order_in", got), end)...)

	return p
}

// ordered is started by the message of the name.
func ordered(
	t *testing.T, id, name string, got chan<- string, steps ...flow.Element,
) *process.Process {
	t.Helper()

	return startsBy(t, id, []options.Option{
		events.WithMessageTrigger(messageOf(name, "order_in"))}, got, steps...)
}

func publish(t *testing.T, broker messaging.MessageBroker, name, payload string) {
	t.Helper()
	require.NoError(t, broker.Publish(shortCtx(t),
		messaging.Envelope{Name: name, Payload: payload}))
}

func silent(t *testing.T, got <-chan string) {
	t.Helper()
	require.Never(t, func() bool { return len(got) > 0 },
		100*time.Millisecond, 5*time.Millisecond)
}

func refused(t *testing.T, err error) {
	t.Helper()

	var ae *errs.ApplicationError

	require.ErrorAs(t, err, &ae)
	require.True(t, ae.HasClass(errs.InvalidState), err.Error())
}

// FIX-073 T-1 and T-2: a start fails, what has been started is stopped, and the next start
// succeeds.
func TestAFailedStartIsRepeated(t *testing.T) {
	both := []string{"broker stop", "store stop"}

	for step, stopped := range map[string][]string{
		"store start":     nil,
		"broker start":    {"store stop"},
		"migrate":         both,
		"group":           both,
		"subscribe order": both,
	} {
		t.Run(step, func(t *testing.T) {
			got, broker, steps := make(chan string, 2), membroker.New(), &hostSteps{}
			th := steppedEngine(t, steps, memrepo.New(), broker,
				ordered(t, "rep", "order", got))

			steps.refuseOnce(step)
			require.ErrorContains(t, th.Run(context.Background()), step+" refused")
			require.Equal(t, thresher.NotStarted, th.State())

			seen := steps.all()
			at := slices.Index(seen, step)
			require.Equal(t, stopped, append([]string(nil), seen[at+1:]...))

			run(t, th)
			require.Equal(t, thresher.Started, th.State())
			publish(t, broker, "order", "m")
			served(t, got, "[rep]=m")
			silent(t, got)
		})
	}
}

// startUntil runs the engine and returns when it has come to the step. The start goes on
// when proceed is called, which returns after the end of it.
func startUntil(
	t *testing.T, th *thresher.Thresher, steps *hostSteps, step string,
) (proceed func() error) {
	t.Helper()

	reached, gate, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)

	var once sync.Once

	steps.on(step, func() error {
		once.Do(func() { close(reached) })
		<-gate

		return nil
	})

	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)

	go func() { done <- th.Run(ctx) }()

	select {
	case <-reached:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the start hasn't come to: "+step)
	}

	return func() error {
		close(gate)

		return <-done
	}
}

// FIX-073 T-3: a message that comes during the start is served after it.
func TestAMessageDuringTheStart(t *testing.T) {
	for _, step := range []string{"broker start", "list"} {
		t.Run(step, func(t *testing.T) {
			got, broker, steps := make(chan string, 2), membroker.New(), &hostSteps{}
			th := steppedEngine(t, steps, memrepo.New(), broker,
				ordered(t, "early", "order", got))
			proceed := startUntil(t, th, steps, step)

			publish(t, broker, "order", "m")
			silent(t, got)
			require.Equal(t, thresher.Starting, th.State())

			require.NoError(t, proceed())
			served(t, got, "[early]=m")
			silent(t, got)
		})
	}
}

// keyed is a start by "order", correlated by its payload.
func keyed(t *testing.T, read func()) options.Option {
	t.Helper()
	require.NoError(t, data.CreateDefaultStates())

	expr := goexpr.Must(nil, data.MustItemDefinition(values.NewVariable("")),
		func(ctx context.Context, ds data.Source) (data.Value, error) {
			d, err := ds.Find(ctx, "order_in")
			if err != nil {
				return nil, err
			}

			if read != nil {
				read()
			}

			if d.Value().Get(ctx) == "unfit" {
				return nil, errors.New("the message has no order")
			}

			return values.NewVariable(fmt.Sprint(d.Value().Get(ctx))), nil
		})

	re, err := bpmncommon.NewCorrelationPropertyRetrievalExpression(expr,
		messageOf("order", "order_in").Message())
	require.NoError(t, err)

	prop, err := bpmncommon.NewCorrelationProperty("orderId", "string",
		[]bpmncommon.CorrelationPropertyRetrievalExpression{*re})
	require.NoError(t, err)

	key, err := bpmncommon.NewCorrelationKey("orderKey",
		[]bpmncommon.CorrelationProperty{*prop})
	require.NoError(t, err)

	return events.WithCorrelationKey(key)
}

// correlated is started by "order" and correlates it.
func correlated(
	t *testing.T, id string, read func(), got chan<- string, steps ...flow.Element,
) *process.Process {
	t.Helper()

	return startsBy(t, id, []options.Option{
		events.WithMessageTrigger(messageOf("order", "order_in")), keyed(t, read)},
		got, steps...)
}

// FIX-073 T-4: the message has the key of an instance that isn't recovered yet.
func TestAnEarlyMessageJoinsARecoveredInstance(t *testing.T) {
	got, broker, repo := make(chan string, 2), membroker.New(), memrepo.New()
	link := &storeLink{Repository: repo}
	p := func() *process.Process {
		wait, err := events.NewIntermediateCatchEvent("wait", sigDef(t, "go"),
			foundation.WithID("wait"))
		require.NoError(t, err)

		return correlated(t, "joined", nil, got, wait)
	}()

	th, _, stop := iterCorrEngine(t, "engine-1", link, broker, 80*time.Millisecond, p)
	publish(t, broker, "order", "A")

	id := launched(t, th, "joined")
	recordedAt(t, repo, id, "wait")
	crash(link, stop)
	time.Sleep(100 * time.Millisecond) // the lease ends

	steps := &hostSteps{}
	th = steppedEngine(t, steps, repo, broker, p)
	proceed := startUntil(t, th, steps, "list")

	publish(t, broker, "order", "A")
	require.NoError(t, proceed())
	require.Equal(t, id, launched(t, th, "joined"))

	require.Eventually(t, func() bool {
		return thresher.SignalCatchers(th, "go") == 1
	}, 5*time.Second, time.Millisecond)
	require.NoError(t, th.PropagateEvent(shortCtx(t), sigDef(t, "go")))
	served(t, got, "[joined]=A")
	silent(t, got)
}

// launched returns the only instance of the process.
func launched(t *testing.T, th *thresher.Thresher, processID string) string {
	t.Helper()

	var ids []string

	require.Eventually(t, func() bool {
		var err error
		ids, err = th.Instances(thresher.InstanceQuery{ProcessID: processID})
		require.NoError(t, err)

		return len(ids) > 0
	}, 5*time.Second, time.Millisecond)
	require.Len(t, ids, 1)

	return ids[0]
}

// recordedAt waits for a record in which the instance is at the node, or anywhere.
func recordedAt(t *testing.T, repo repository.Repository, id, node string) {
	t.Helper()

	require.Eventually(t, func() bool {
		rec, ok, err := repo.Load(context.Background(), id)
		if err != nil || !ok {
			return false
		}

		doc, err := checkpoint.Unmarshal(rec.Payload)

		return err == nil && slices.ContainsFunc(doc.Tracks,
			func(r checkpoint.TrackRecord) bool { return node == "" || r.NodeID == node })
	}, 5*time.Second, time.Millisecond)
}

// FIX-073 T-5: an instance that is recovered goes on while the engine starts: it throws,
// calls and waits.
func TestARecoveredInstanceWorksDuringTheStart(t *testing.T) {
	got, broker, repo := make(chan string, 3), membroker.New(), memrepo.New()
	link := &storeLink{Repository: repo}
	hold := make(chan struct{})

	var runs atomic.Int32

	require.NoError(t, data.CreateDefaultStates())

	caller := func() *process.Process { // one process: its ids are the same after the restart
		step := countingTask(t, "step", &runs, func() error {
			if runs.Load() == 1 {
				<-hold
			}

			return nil
		})

		throw, err := events.NewIntermediateThrowEvent("throw", sigDef(t, "wake"))
		require.NoError(t, err)

		call, err := activities.NewCallActivity("call", "called")
		require.NoError(t, err)

		wait, err := events.NewIntermediateCatchEvent("wait",
			messageOf("confirm", "confirm_in"))
		require.NoError(t, err)

		return plain(t, "caller", step, throw, call, wait,
			tell(t, "caller-tell", "items", "confirm_in", got))
	}()

	th, _, stop := iterCorrEngine(t, "engine-1", link, broker, 80*time.Millisecond, caller)
	h, err := th.StartLatest("caller")
	require.NoError(t, err)
	laneRuns(t, &runs, 1)
	recordedAt(t, repo, h.ID(), "")
	crash(link, stop)
	close(hold)
	time.Sleep(100 * time.Millisecond) // the lease ends

	var called atomic.Int32

	woken := make(chan string, 2)
	steps := &hostSteps{last: "last"}
	th = steppedEngine(t, steps, repo, broker, caller,
		plain(t, "called", countingTask(t, "called-step", &called, nil)),
		signalStartProcess(t, "woken", "wake", "woken", woken))
	proceed := startUntil(t, th, steps, "last")

	publish(t, broker, "confirm", "m")
	served(t, got, "[caller]=m")
	require.EqualValues(t, 1, called.Load())
	silent(t, woken)
	require.Equal(t, thresher.Starting, th.State())

	require.NoError(t, proceed())
	served(t, woken, "woken")
	silent(t, woken)
}

// nobody is a processor of the host.
type nobody struct{}

func (nobody) ID() string { return "nobody" }

func (nobody) ProcessEvent(context.Context, flow.EventDefinition) error { return nil }

// FIX-073 T-6: the host has to wait for the end of the start.
func TestTheHostWaitsForTheStart(t *testing.T) {
	steps := &hostSteps{}
	th := steppedEngine(t, steps, memrepo.New(), membroker.New(), plain(t, "hosted"))
	proceed := startUntil(t, th, steps, "list")

	_, err := th.StartLatest("hosted")
	refused(t, err)
	refused(t, th.PropagateEvent(shortCtx(t), sigDef(t, "s")))
	refused(t, th.RegisterEvent(nobody{}, sigDef(t, "s")))
	refused(t, th.UnregisterEvent(nobody{}, "s"))
	refused(t, th.Shutdown(shortCtx(t)))

	require.NoError(t, proceed())
	_, err = th.StartLatest("hosted")
	require.NoError(t, err)
}

// FIX-073 T-7: a process registered during the start subscribes once.
func TestAProcessRegisteredDuringTheStart(t *testing.T) {
	for _, step := range []string{"broker start", "subscribe first", "list"} {
		t.Run(step, func(t *testing.T) {
			got, broker, steps := make(chan string, 2), membroker.New(), &hostSteps{}
			th := steppedEngine(t, steps, memrepo.New(), broker,
				ordered(t, "first", "first", got))
			proceed := startUntil(t, th, steps, step)

			_, err := th.RegisterProcess(ordered(t, "second", "second", got))
			require.NoError(t, err)
			require.NoError(t, proceed())

			for _, name := range []string{"first", "second"} {
				publish(t, broker, name, "m")
				served(t, got, "["+name+"]=m")
			}

			silent(t, got)

			n := 0

			for _, s := range steps.all() {
				if s == "subscribe second" {
					n++
				}
			}

			require.Equal(t, 1, n)
		})
	}
}

// FIX-073 T-8: a start event has taken a message when the start fails.
func TestAMessageOfAFailedStart(t *testing.T) {
	got, broker, steps := make(chan string, 2), membroker.New(), &hostSteps{}
	th := steppedEngine(t, steps, memrepo.New(), broker,
		ordered(t, "a", "a", got), ordered(t, "b", "b", got))

	var failed atomic.Bool

	steps.on("subscribe b", func() error {
		if failed.Swap(true) {
			return nil
		}

		publish(t, broker, "a", "m")
		time.Sleep(50 * time.Millisecond) // it is delivered

		return errors.New("b refused")
	})

	require.ErrorContains(t, th.Run(context.Background()), "b refused")
	silent(t, got)

	run(t, th)
	served(t, got, "[a]=m")
	silent(t, got)
}

// FIX-076 T-1: one message can't be read. The next one starts an instance.
func TestAnUnfitMessage(t *testing.T) {
	got, broker := make(chan string, 2), membroker.New()
	log := &errorLog{}
	th, err := thresher.New("unfit", thresher.WithoutBanner(),
		thresher.WithoutStartupConfig(), thresher.WithMessageBroker(broker),
		thresher.WithLogger(slog.New(slog.NewTextHandler(log,
			&slog.HandlerOptions{Level: slog.LevelError}))))
	require.NoError(t, err)
	_, err = th.RegisterProcess(correlated(t, "fit", nil, got))
	require.NoError(t, err)
	run(t, th)

	publish(t, broker, "order", "unfit")
	publish(t, broker, "order", "m")
	served(t, got, "[fit]=m")
	silent(t, got)

	for _, part := range []string{"started no instance", "process_id=fit",
		"message_name=order", "the message has no order"} {
		require.Contains(t, log.String(), part)
	}
}

type errorLog struct {
	buf bytes.Buffer
	mu  sync.Mutex
}

func (l *errorLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.buf.Write(p)
}

func (l *errorLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.buf.String()
}

// FIX-076 T-2: a signal starts one process and is no use to another one.
func TestASignalThatFitsOneProcess(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	signal := func(payload data.Value) *events.SignalEventDefinition {
		t.Helper()

		sig, err := events.NewSignal("wake",
			data.MustItemDefinition(payload, foundation.WithID("order_in")))
		require.NoError(t, err)

		return events.MustSignalEventDefinition(sig)
	}

	got := make(chan string, 4)
	strict, err := process.New("strict", foundation.WithID("strict"),
		data.WithInputs(ioParam(t, "order")))
	require.NoError(t, err)

	start, err := events.NewStartEvent("start",
		events.WithSignalTrigger(signal(values.NewVariable(0))))
	require.NoError(t, err)

	end, err := events.NewEndEvent("end")
	require.NoError(t, err)
	addChain(t, strict, start, ebMarkerService(t, "strict", "strict", got), end)
	require.NoError(t, strict.AssociateInput("order", start, start.Outputs()[0].ID()))

	th := receiveEngine(t, membroker.New(), nil, strict,
		signalStartProcess(t, "easy", "wake", "easy", got))

	require.NoError(t, th.PropagateEvent(shortCtx(t), signal(values.NewVariable("no number"))))
	served(t, got, "easy")
	silent(t, got)

	require.NoError(t, th.PropagateEvent(shortCtx(t), signal(values.NewVariable(1))))
	require.ElementsMatch(t, []string{"easy", "strict"}, []string{<-got, <-got})
	silent(t, got)
}
