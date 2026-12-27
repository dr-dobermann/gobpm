package thresher

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	gerrs "github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/repository"
	"github.com/dr-dobermann/gobpm/pkg/repository/memrepo"
)

// seedDoc stores a minimal document for id with the given linkage.
func seedDoc(
	t *testing.T, repo repository.Repository,
	group, id, parentID string, children ...string,
) {
	t.Helper()

	doc := &checkpoint.Document{
		InstanceID: id, ProcessID: "p", Version: 1, Status: "Active",
		ParentID: parentID,
	}

	for _, c := range children {
		doc.Calls = append(doc.Calls,
			checkpoint.CallRecord{ChildID: c, NodeID: "call", TrackID: "t"})
	}

	raw, err := doc.Marshal()
	require.NoError(t, err)

	require.NoError(t, repo.Save(t.Context(), repository.InstanceRecord{
		ID: id, Payload: raw, Group: group, Status: repository.StatusActive,
	}))
}

// TestRecoveryLeavesChildrenToTheirCaller pins SRD-087 FR-1: a listed child is never
// brought back by itself. What can't be read is reported, and a record that has gone
// since the listing is not.
func TestRecoveryLeavesChildrenToTheirCaller(t *testing.T) {
	repo := memrepo.New()
	require.NoError(t, repo.RegisterGroup(t.Context(), "roots"))

	th, err := New("roots", WithRepository(repo))
	require.NoError(t, err)

	seedDoc(t, repo, "roots", "P", "", "C")
	seedDoc(t, repo, "roots", "C", "P")
	seedDoc(t, repo, "roots", "orphan", "gone-parent")

	require.NoError(t, repo.Save(t.Context(), repository.InstanceRecord{
		ID: "garbage", Payload: []byte("{not json"), Group: "roots",
		Status: repository.StatusActive,
	}))

	require.NoError(t, th.recoverListed(t.Context(), "C"))
	require.NoError(t, th.recoverListed(t.Context(), "missing"))
	require.ErrorContains(t, th.recoverListed(t.Context(), "orphan"),
		"never runs orphaned")
	require.ErrorContains(t, th.recoverListed(t.Context(), "garbage"),
		"doesn't decode")

	rec, found, err := repo.Load(t.Context(), "C")
	require.NoError(t, err)
	require.True(t, found)
	require.Empty(t, rec.Lease.Owner, "the child is not claimed")
}

// TestACyclicCallTreeIsClaimedOnce pins SRD-087 FR-5: A calls B and B calls A, and each
// is claimed once.
func TestACyclicCallTreeIsClaimedOnce(t *testing.T) {
	base := memrepo.New()
	require.NoError(t, base.RegisterGroup(t.Context(), "cycle"))

	repo := &countingRepo{Repository: base, loads: map[string]int{}}

	th, err := New("cycle", WithRepository(repo))
	require.NoError(t, err)

	_, err = th.RegisterProcess(shortTimerProcess(t, "p"))
	require.NoError(t, err)

	seedDoc(t, repo, "cycle", "A", "", "B")
	seedDoc(t, repo, "cycle", "B", "A", "A")

	tree := &callTree{thr: th, seen: map[string]struct{}{}}
	defer tree.releaseLatches()

	require.NoError(t, tree.claim(t.Context(), "A", claimToRecover, nil))

	require.Len(t, tree.claims, 2)
	require.Equal(t, "A", tree.claims[0].doc.InstanceID)
	require.Equal(t, "B", tree.claims[1].doc.InstanceID)

	require.Equal(t, 2, repo.loadCount("A"),
		"A is read by its claim and as the caller of B")
	require.Equal(t, 1, repo.loadCount("B"))
}

// countingRepo counts Load calls per id so a walk that revisits a
// record is visible as a number rather than inferred from the fact that
// the test did not hang.
type countingRepo struct {
	repository.Repository

	mu    sync.Mutex
	loads map[string]int
}

func (cr *countingRepo) Load(
	ctx context.Context, id string,
) (repository.InstanceRecord, bool, error) {
	cr.mu.Lock()
	cr.loads[id]++
	cr.mu.Unlock()

	return cr.Repository.Load(ctx, id)
}

func (cr *countingRepo) loadCount(id string) int {
	cr.mu.Lock()
	defer cr.mu.Unlock()

	return cr.loads[id]
}

// failingSaveRepo fails Save for one id with a chosen error, so the two
// halves of a rejected claim can be told apart.
type failingSaveRepo struct {
	repository.Repository

	id  string
	err error
}

func (fr *failingSaveRepo) Save(
	ctx context.Context, rec repository.InstanceRecord,
) error {
	if rec.ID == fr.id {
		return fr.err
	}

	return fr.Repository.Save(ctx, rec)
}

// TestACallTreeIsGivenBackWhenAChildCannotBeClaimed pins SRD-087 FR-3 and the giving
// back of ADR-033, §2.8: the caller is claimed first, and the child then isn't to be had.
func TestACallTreeIsGivenBackWhenAChildCannotBeClaimed(t *testing.T) {
	base := memrepo.New()
	require.NoError(t, base.RegisterGroup(t.Context(), "lost"))
	seedDoc(t, base, "lost", "P", "", "C")
	seedDoc(t, base, "lost", "C", "P")

	repo := &failingSaveRepo{
		Repository: base,
		id:         "C",
		err: gerrs.New(gerrs.M("the child was claimed elsewhere"),
			gerrs.C(errorClass, gerrs.ConcurrentUpdate)),
	}

	th, err := New("lost", WithRepository(repo))
	require.NoError(t, err)

	_, err = th.RegisterProcess(shortTimerProcess(t, "p"))
	require.NoError(t, err)

	err = th.recoverListed(t.Context(), "P")
	require.ErrorContains(t, err, `the called instance "C" doesn't come back`)
	require.False(t, th.hasInstance("P"))

	rec, _, err := base.Load(t.Context(), "P")
	require.NoError(t, err)
	require.Empty(t, rec.Lease.Owner, "the caller is given back")
	require.EqualValues(t, 1, rec.Lease.Incarnation,
		"and its incarnation stays raised")
}
