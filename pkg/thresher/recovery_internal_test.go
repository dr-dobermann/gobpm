package thresher

import (
	"context"
	"errors"
	"testing"
	"time"

	gerrs "github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/repository"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
	"github.com/stretchr/testify/require"
)

// claimStubRepo hands a recovery a claimable record and fails the claim Save
// with a chosen error, so the two failures that used to be indistinguishable
// can be driven apart.
type claimStubRepo struct {
	repository.Repository

	rec     repository.InstanceRecord
	saveErr error
	// winner is the engine that has the record after a refused save.
	winner string
}

func (r *claimStubRepo) Load(
	_ context.Context, _ string,
) (repository.InstanceRecord, bool, error) {
	return r.rec, true, nil
}

func (r *claimStubRepo) Save(
	_ context.Context, _ repository.InstanceRecord,
) error {
	if r.winner != "" {
		r.rec.Lease = repository.Lease{
			Owner: r.winner, Expiry: time.Now().Add(time.Hour)}
	}

	return r.saveErr
}

// TestLostClaimClassification pins the distinction FIX-038 §1.4 turns on: the
// Repository contract requires a compare-and-set mismatch to carry
// errs.ConcurrentUpdate, and nothing else may be read as one.
func TestLostClaimClassification(t *testing.T) {
	require.True(t, lostClaim(gerrs.New(
		gerrs.M("version mismatch"),
		gerrs.C(errorClass, gerrs.ConcurrentUpdate))),
		"a CAS conflict is a lost claim")

	require.False(t, lostClaim(errors.New("connection reset by peer")),
		"a transport error is NOT a lost claim")

	require.False(t, lostClaim(gerrs.New(
		gerrs.M("the store is unavailable"),
		gerrs.C(errorClass, gerrs.OperationFailed))),
		"another classified failure is NOT a lost claim")
}

// TestRecoveryReportsATransportError: a refused save means that another engine has
// been faster, and that is silence. A store failure isn't, or an instance would be left
// behind at a start with nobody told.
func TestRecoveryReportsATransportError(t *testing.T) {
	newEngine := func(name, winner string, saveErr error) *Thresher {
		repo := &claimStubRepo{
			Repository: memrepo.New(), saveErr: saveErr, winner: winner}

		th, err := New(name, WithoutBanner(), WithoutStartupConfig(),
			WithRepository(repo))
		require.NoError(t, err)

		repo.rec = waitingRecord(t, th, "i-recover")
		repo.rec.Lease = repository.Lease{
			Owner: "gone", Expiry: time.Now().Add(-time.Hour)}

		return th
	}

	t.Run("another engine was faster", func(t *testing.T) {
		th := newEngine("rec-cas", "faster", gerrs.New(
			gerrs.M("stored version moved"),
			gerrs.C(errorClass, gerrs.ConcurrentUpdate)))

		require.NoError(t, th.recoverListed(t.Context(), "i-recover"))
		require.False(t, th.hasInstance("i-recover"))
	})

	t.Run("a transport error is reported", func(t *testing.T) {
		th := newEngine("rec-transport", "",
			errors.New("connection reset by peer"))

		err := th.recoverListed(t.Context(), "i-recover")
		require.ErrorContains(t, err, "couldn't claim the record")
		require.ErrorContains(t, err, "connection reset by peer")
	})
}
