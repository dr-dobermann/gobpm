package thresher

import (
	"errors"

	"github.com/dr-dobermann/gobpm/internal/instance"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/observability"
)

// This file moves the subscriptions of the instance-starters: only the latest version of a
// process has them, and only while the engine works (ADR-015, §2.2, ADR-019, §2.5). wire,
// unwire and supersede need the lock of the key.

// hubWorks reports whether something new may subscribe: the engine has started, or it is
// starting and the hub is there already, or it is about to go on after a pause.
func (t *Thresher) hubWorks() bool {
	switch t.State() {
	case Started:
		return true

	case Starting:
		return t.hubOpen.Load()

	case Paused:
		return t.goingOn.Load() != nil
	}

	return false
}

// hubServes reports whether a subscription can be given up.
func (t *Thresher) hubServes() bool {
	return t.State() == Paused || t.hubWorks()
}

// wire subscribes the starters of the version, once.
func (t *Thresher) wire(reg *ProcessRegistration) error {
	if !t.hubWorks() || !t.claimWiringLocked(reg) {
		return nil
	}

	// an event may come before the last of them has subscribed
	setLive(reg, true)

	if err := t.registerStarters(reg.starters); err != nil {
		setLive(reg, false)
		t.releaseWiringLocked(reg)

		return err
	}

	return nil
}

// setLive says whether the starters of the version may start instances.
func setLive(reg *ProcessRegistration, live bool) {
	for _, st := range reg.starters {
		st.live.Store(live)
	}
}

// unwire withdraws the starters of the version. If that fails, they are still there.
func (t *Thresher) unwire(reg *ProcessRegistration) error {
	if !t.hubServes() || !t.isWiredLocked(reg) {
		return nil
	}

	if err := t.unregisterStarters(reg.starters); err != nil {
		return err
	}

	setLive(reg, false)
	t.releaseWiringLocked(reg)

	return nil
}

// supersede moves the automatic start from one version to another; each may be nil. If it
// fails, the first version has it again, or the error says that this failed too.
func (t *Thresher) supersede(from, to *ProcessRegistration) error {
	if from != nil {
		if err := t.unwire(from); err != nil {
			return err
		}
	}

	if to == nil {
		return nil
	}

	err := t.wire(to)
	if err == nil || from == nil {
		return err
	}

	if back := t.wire(from); back != nil {
		return errors.Join(err, errs.New(
			errs.M("couldn't restore the starters of %q v%d: the process has "+
				"no auto-start", from.key, from.version),
			errs.C(errorClass, errs.OperationFailed),
			errs.E(back)))
	}

	return err
}

// wireLatest subscribes the starters of the latest version of every process. The first
// error ends it.
func (t *Thresher) wireLatest() error {
	for _, key := range t.keysLocked() {
		var err error

		t.withKey(key, func(regs []*ProcessRegistration) {
			err = t.wire(regs[len(regs)-1])
		})

		if err != nil {
			return err
		}
	}

	return nil
}

// eachVersion calls do for every version of every process, the lock of its key held.
func (t *Thresher) eachVersion(do func(*ProcessRegistration)) {
	for _, key := range t.keysLocked() {
		t.withKey(key, func(regs []*ProcessRegistration) {
			for _, reg := range regs {
				do(reg)
			}
		})
	}
}

// withKey calls do with the versions of one process, if there are any.
func (t *Thresher) withKey(key string, do func([]*ProcessRegistration)) {
	defer t.lockKey(key)()

	if regs := t.versionsLocked(key); len(regs) > 0 {
		do(regs)
	}
}

// pause stops the engine from starting instances (ADR-013, §2.5).
func (t *Thresher) pause() error {
	// Shutdown may have moved it on
	if !t.state.CompareAndSwap(uint32(Started), uint32(Paused)) {
		return t.errEngineNotRunning("UpdateState")
	}

	err := t.withdrawStarters()
	t.reportEngineState(Paused)

	return err
}

// goOn lets a paused engine start again. It stays Paused until every starter has
// subscribed. A message that comes to one of them before that waits for the outcome
// (awaitOpen), so an attempt that fails starts nothing.
func (t *Thresher) goOn() error {
	decided := make(chan struct{})
	t.goingOn.Store(&decided)

	// what couldn't be withdrawn at the pause may be dead, or belong to an older version
	err := t.withdrawStarters()
	if err == nil {
		err = t.wireLatest()
	}

	if err == nil && !t.state.CompareAndSwap(uint32(Paused), uint32(Started)) {
		err = t.errEngineNotRunning("UpdateState") // Shutdown has come in between
	}

	t.goingOn.Store(nil)
	close(decided)

	if err == nil {
		t.reportEngineState(Started)

		return nil
	}

	return errs.New(
		errs.M("the engine can't go on"),
		errs.C(errorClass, errs.OperationFailed),
		errs.E(errors.Join(err, t.withdrawStarters())))
}

// withdrawStarters withdraws the starters of all processes, whatever fails.
func (t *Thresher) withdrawStarters() error {
	var failed []error

	t.eachVersion(func(reg *ProcessRegistration) {
		if err := t.unwire(reg); err != nil {
			failed = append(failed, err)
		}
	})

	return errors.Join(failed...)
}

// unknownToHub reports whether the hub has no such subscription.
func unknownToHub(err error) bool {
	return instance.HasClass(err, errs.ObjectNotFound)
}

// registerStarters registers each instance-starter as a persistent subscription
// on the engine EventHub.
//
// If any subscription fails, the ones this call already subscribed are
// unsubscribed before the error returns. A failure of that joins the error: then a
// part of the subscriptions is still there.
func (t *Thresher) registerStarters(starters []*instanceStarter) error {
	applied := make([]*instanceStarter, 0, len(starters))

	for _, st := range starters {
		if err := t.eventHub.RegisterPersistentEvent(st, st.eDef); err != nil {
			// roll back the ones already subscribed in this call; a rollback
			// failure joins the cause rather than being swallowed (ADR-022,
			// §2.2), so a partial-rollback leak is not silent.
			var rollback error
			for _, done := range applied {
				rollback = errors.Join(rollback,
					t.eventHub.UnregisterEvent(done, done.eDef.ID()))
			}

			return errs.New(
				errs.M("couldn't register instance-starter subscription"),
				errs.C(errorClass, errs.OperationFailed),
				errs.D(observability.AttrProcessID, st.snapshot.ProcessID),
				errs.D(observability.AttrEventDefinitionID, st.eDef.ID()),
				errs.E(errors.Join(err, rollback)))
		}

		applied = append(applied, st)
	}

	return nil
}

// unregisterStarters tears down each instance-starter's persistent subscription
// on the engine EventHub. One that the hub doesn't know any more is torn down already.
//
// If any teardown fails, the ones this call already unsubscribed are subscribed
// again before the error returns. A failure of that joins the error: then a part of
// the subscriptions is gone.
func (t *Thresher) unregisterStarters(starters []*instanceStarter) error {
	applied := make([]*instanceStarter, 0, len(starters))

	for _, st := range starters {
		if err := t.eventHub.UnregisterEvent(
			st, st.eDef.ID()); err != nil && !unknownToHub(err) {
			// roll back the ones already unsubscribed in this call; a rollback
			// failure joins the cause rather than being swallowed (ADR-022,
			// §2.2), so a partial-teardown leak is not silent.
			var rollback error
			for _, done := range applied {
				rollback = errors.Join(rollback,
					t.eventHub.RegisterPersistentEvent(done, done.eDef))
			}

			return errs.New(
				errs.M("couldn't unregister instance-starter subscription"),
				errs.C(errorClass, errs.OperationFailed),
				errs.D(observability.AttrProcessID, st.snapshot.ProcessID),
				errs.D(observability.AttrEventDefinitionID, st.eDef.ID()),
				errs.E(errors.Join(err, rollback)))
		}

		applied = append(applied, st)
	}

	return nil
}
