package instance

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/repository"
)

// ctxStore refuses a canceled context, as a database does.
type ctxStore struct {
	*scriptedStore
}

func (s ctxStore) Load(
	ctx context.Context, id string,
) (repository.InstanceRecord, bool, error) {
	if ctx.Err() != nil {
		return repository.InstanceRecord{}, false, ctx.Err()
	}

	return s.scriptedStore.Load(ctx, id)
}

func (s ctxStore) Save(ctx context.Context, r repository.InstanceRecord) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	return s.scriptedStore.Save(ctx, r)
}

// A canceled instance keeps its lease until its last step has ended, and a lease that a
// checkpoint has just written isn't written again (ADR-033, §2.8).
func TestRenewLease(t *testing.T) {
	stored := repository.InstanceRecord{ID: "i", Payload: []byte("doc")}

	for name, tc := range map[string]struct {
		ago   time.Duration
		saves int
	}{
		"due":               {ago: time.Minute / 3, saves: 1},
		"written meanwhile": {ago: time.Minute / 4},
	} {
		t.Run(name, func(t *testing.T) {
			inst, ls, _ := newArmedInstance(t)
			store := &scriptedStore{stored: &stored, saves: []error{nil}}
			inst.EngineRuntime = scriptedRuntime{
				EngineRuntime: inst.EngineRuntime, repo: ctxStore{store}}
			inst.cpTried = inst.now().Add(-tc.ago)

			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			ls.renewLease(ctx)

			require.Len(t, store.saved, tc.saves)
			require.NotNil(t, ls.renewC, "the next one is set")

			for _, r := range store.saved {
				require.Equal(t, stored.Payload, r.Payload)
				require.Equal(t, "engine-A", r.Lease.Owner)
			}
		})
	}
}

// A renewal finds a record that is gone. If the instance has never been saved, there was
// none yet.
func TestARenewalWithoutARecord(t *testing.T) {
	for _, saved := range []bool{false, true} {
		t.Run(fmt.Sprintf("saved %t", saved), func(t *testing.T) {
			inst, ls, _ := newArmedInstance(t)
			store := &scriptedStore{saves: []error{nil}}
			inst.EngineRuntime = scriptedRuntime{
				EngineRuntime: inst.EngineRuntime, repo: store}
			inst.cpTried = inst.now().Add(-inst.cpTTL)

			if saved {
				inst.cpRecVersion = 3
			}

			ls.renewLease(t.Context())
			require.Equal(t, saved, ls.detached)
			require.Equal(t, saved, inst.State() == Detached)

			if !saved {
				require.Len(t, store.saved, 1)
				require.NotEmpty(t, store.saved[0].Payload)
			}
		})
	}
}

// An instance that only waits writes the checkpoint that the store has missed with the
// next renewal. If that fails too, the lease is renewed alone and the checkpoint is
// still owed (ADR-033, §2.8).
func TestARenewalWritesWhatTheStoreMissed(t *testing.T) {
	down := errors.New("the store is down")
	inst, ls, _ := newArmedInstance(t)
	store := &scriptedStore{
		stored: &repository.InstanceRecord{ID: inst.ID(), Payload: []byte("old")},
		saves:  []error{down, down, nil, nil, nil},
	}
	inst.EngineRuntime = scriptedRuntime{
		EngineRuntime: inst.EngineRuntime, repo: store}

	renew := func() []byte {
		inst.cpTried = inst.now().Add(-inst.cpTTL)
		ls.renewLease(t.Context())

		return store.saved[len(store.saved)-1].Payload
	}

	ls.checkpointNow(t.Context())
	require.Len(t, store.saved, 1)

	require.Equal(t, []byte("old"), renew(), "it fails again, the lease doesn't")
	require.Len(t, store.saved, 3)

	require.NotEqual(t, []byte("old"), renew())
	require.Len(t, store.saved, 4)

	require.Equal(t, []byte("old"), renew(), "nothing is owed any more")
	require.Len(t, store.saved, 5)
}

// An engine that stops still releases the instances that leave memory.
func TestAStopDoesNotKeepTheLease(t *testing.T) {
	incidentOf := func(inst *Instance) {
		inst.incidents["i"] = &incident{id: "i", state: incidentOpen}
	}

	for name, leave := range map[string]func(context.Context, *loopState){
		"dehydrated": func(ctx context.Context, ls *loopState) {
			ls.dehydrating = true
			ls.exitLoop(ctx)
		},
		"incident": func(ctx context.Context, ls *loopState) {
			incidentOf(ls.inst)
			ls.exitLoop(ctx)
		},
		"restored incident": func(ctx context.Context, ls *loopState) {
			incidentOf(ls.inst)
			require.False(t, ls.loopPreflight(ctx))
		},
	} {
		t.Run(name, func(t *testing.T) {
			inst, ls, _ := newArmedInstance(t)
			store := &scriptedStore{saves: []error{nil},
				stored: &repository.InstanceRecord{ID: inst.ID(),
					Lease: repository.Lease{Owner: "engine-A",
						Incarnation: inst.cpIncarnation}}}
			inst.EngineRuntime = scriptedRuntime{
				EngineRuntime: inst.EngineRuntime, repo: ctxStore{store}}

			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			leave(ctx, ls)

			require.Len(t, store.saved, 1)
			require.Equal(t, repository.Lease{Incarnation: inst.cpIncarnation},
				store.saved[0].Lease)
		})
	}
}

// The next renewal comes a third of the window after the last attempt, whether that one
// has succeeded or not: a store that is down isn't asked without a pause.
func TestTheNextRenewalFollowsTheLastAttempt(t *testing.T) {
	due := func(ls *loopState) bool {
		select {
		case <-ls.renewC:
			return true
		case <-time.After(50 * time.Millisecond):
			return false
		}
	}

	inst, ls, _ := newArmedInstance(t)
	inst.EngineRuntime = scriptedRuntime{EngineRuntime: inst.EngineRuntime,
		repo: &scriptedStore{loadErr: errors.New("the store is down")}}

	inst.cpTried = inst.now().Add(-inst.cpTTL)
	ls.armRenewal()
	require.True(t, due(ls), "the attempt was long ago")

	ls.renewLease(t.Context())
	require.False(t, due(ls), "it has just failed")
}

// Without checkpointing there is no lease to renew, and a lost instance has none either.
func TestNoRenewalWithoutALease(t *testing.T) {
	inst, ls, _ := newArmedInstance(t)
	ls.armRenewal()
	require.NotNil(t, ls.renewC)

	ls.detached = true
	ls.armRenewal()
	require.Nil(t, ls.renewC)

	ls.detached, inst.cpOwner = false, ""
	ls.armRenewal()
	require.Nil(t, ls.renewC)
}
