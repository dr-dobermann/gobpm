package instance

import (
	"slices"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/internal/instance/snapshot"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/model/flow"
)

// WaitRecorded reports whether the wait that fired is still in the record of its
// instance (ADR-033, §2.8). Several engines may hold one wait, and the first of them to
// claim the instance takes it on; the record tells the others. s is the process version
// that the record names.
func WaitRecorded(
	doc *checkpoint.Document, s *snapshot.Snapshot, p *PendingTrigger,
) (bool, error) {
	if doc == nil || s == nil || p == nil {
		return false, errs.New(
			errs.M("WaitRecorded: a nil doc, s or p isn't allowed"),
			errs.C(errorClass, errs.EmptyNotAllowed))
	}

	// the definitions have the ids of the instance, as those of the wait do
	own, err := s.Clone()
	if err != nil {
		return false, err
	}

	if err := own.PinDefinitions(doc.InstanceID); err != nil {
		return false, err
	}

	if p.Boundary {
		return boundaryRecorded(doc, own, p), nil
	}

	for i := range doc.Tracks {
		rec := &doc.Tracks[i]
		if rec.ID != p.TrackID {
			continue
		}

		if !slices.Contains(definitionsOf(own, rec.NodeID), p.ArmedID()) {
			return false, nil
		}

		d, named := rec.Timers[p.ArmedID()]
		if !named && rec.Timer != nil {
			d = *rec.Timer
		}

		return p.sameDeadline(&d), nil
	}

	return false, nil
}

// WaitOfIterations reports whether a message has fired the wait of an activity that repeats.
// The instance comes back without it then: only the activity knows which of its
// iterations waits, once it runs again. s is the process version of the record.
func WaitOfIterations(
	doc *checkpoint.Document, s *snapshot.Snapshot, p *PendingTrigger,
) bool {
	if doc == nil || s == nil || p == nil || p.Boundary || !isMessage(p.EDef) {
		return false
	}

	for i := range doc.Tracks {
		if doc.Tracks[i].ID != p.TrackID {
			continue
		}

		node, ok := s.NodeByID(doc.Tracks[i].NodeID)

		return ok && drivesOwnIteration(node)
	}

	return false
}

// boundaryRecorded reports whether the boundary that fired is armed in the record.
func boundaryRecorded(
	doc *checkpoint.Document, s *snapshot.Snapshot, p *PendingTrigger,
) bool {
	for i := range doc.Boundaries {
		rec := &doc.Boundaries[i]
		if rec.HostTrack != p.TrackID || rec.Fired {
			continue
		}

		ids := definitionsOf(s, rec.BoundaryID)
		if rec.DefIndex < 0 || rec.DefIndex >= len(ids) ||
			ids[rec.DefIndex] != p.ArmedID() {
			continue
		}

		return p.sameDeadline(rec.Timer)
	}

	return false
}

// definitionsOf lists the ids of what a node waits for.
func definitionsOf(s *snapshot.Snapshot, nodeID string) []string {
	n, ok := s.NodeByID(nodeID)
	if !ok {
		return nil
	}

	en, ok := n.(flow.EventNode)
	if !ok {
		return nil
	}

	defs := en.Definitions()
	ids := make([]string, 0, len(defs))

	for _, d := range defs {
		ids = append(ids, d.ID())
	}

	return ids
}

// ArmedID is the id of the definition that the wait was armed with.
func (p *PendingTrigger) ArmedID() string {
	if p.Armed != nil {
		return p.Armed.ID()
	}

	if p.EDef != nil {
		return p.EDef.ID()
	}

	return ""
}

// sameDeadline reports whether the record has the deadline that the wait was armed with.
// A wait without one, or a record that doesn't tell it, says nothing against the wait.
func (p *PendingTrigger) sameDeadline(d *checkpoint.TimerDescriptor) bool {
	return d == nil || d.Deadline.IsZero() || p.Deadline.IsZero() ||
		d.Deadline.Equal(p.Deadline)
}
