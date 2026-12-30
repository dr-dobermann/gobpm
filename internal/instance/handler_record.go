package instance

import (
	"slices"

	"github.com/dr-dobermann/gobpm/internal/instance/checkpoint"
	"github.com/dr-dobermann/gobpm/internal/scope"
	"github.com/dr-dobermann/gobpm/pkg/errs"
	"github.com/dr-dobermann/gobpm/pkg/exec"
)

// withoutHandlers returns the document without what a running compensation handler has
// opened. The record of its sweep starts the handler anew, so its scopes with everything
// in them must not come back beside it (ADR-033, §2.10). The called instances of the
// handler go into the record of the sweep: the restore ends them.
//
// A capture and a restore use it alike, because a record of an earlier engine has these
// scopes. A handler is known by its host: a sweep runs in the scope around it, and the
// host isn't among the tracks. A document without such a scope or call is returned as
// it is.
func withoutHandlers(doc *checkpoint.Document) *checkpoint.Document {
	if len(doc.Sweeps) == 0 {
		return doc
	}

	out := *doc
	known := recordedTracks(doc)
	inside := handlerScopes(doc, known)

	out.Scopes = slices.DeleteFunc(slices.Clone(doc.Scopes),
		func(r checkpoint.ScopeRecord) bool { return inside(r.Path) })
	out.Tracks = slices.DeleteFunc(slices.Clone(doc.Tracks),
		func(r checkpoint.TrackRecord) bool { return inside(r.ScopePath) })
	out.Ledgers = slices.DeleteFunc(slices.Clone(doc.Ledgers),
		func(r checkpoint.LedgerRecord) bool { return inside(r.ScopePath) })
	out.AdHoc = slices.DeleteFunc(slices.Clone(doc.AdHoc),
		func(r checkpoint.AdHocRecord) bool { return inside(r.ScopePath) })
	out.Incidents = slices.DeleteFunc(slices.Clone(doc.Incidents),
		func(r checkpoint.IncidentRecord) bool {
			// an earlier run of the scope has left it, and it isn't of this handler
			return !r.ScopeGone && inside(r.ScopePath)
		})
	out.Boundaries = slices.DeleteFunc(slices.Clone(doc.Boundaries),
		func(r checkpoint.BoundaryRecord) bool { return inside(known[r.HostTrack]) })
	out.Handlers = slices.DeleteFunc(slices.Clone(doc.Handlers),
		func(r checkpoint.HandlerRecord) bool { return inside(r.ScopePath) })
	out.Interrupted = slices.DeleteFunc(slices.Clone(doc.Interrupted), inside)
	out.Sweeps = slices.DeleteFunc(slices.Clone(doc.Sweeps),
		func(r checkpoint.SweepRecord) bool { return inside(r.ScopePath) })

	// a handler may compensate too, and its own sweep is left out: then its calls go to
	// the sweep around it. Any sweep there will do, all their calls are ended.
	give := func(path string, children ...string) {
		i := slices.IndexFunc(out.Sweeps, func(s checkpoint.SweepRecord) bool {
			return underScope(scope.DataPath(path), scope.DataPath(s.ScopePath))
		})
		out.Sweeps[i].Calls = append(slices.Clone(out.Sweeps[i].Calls), children...)
	}

	for i := range doc.Sweeps {
		if s := &doc.Sweeps[i]; inside(s.ScopePath) {
			give(s.ScopePath, s.Calls...)
		}
	}

	out.Calls = nil

	for _, call := range doc.Calls {
		if path, handler := handlerOfCall(doc, call, known, inside); handler {
			give(path, call.ChildID)
		} else {
			out.Calls = append(out.Calls, call)
		}
	}

	return &out
}

// recordedTracks returns the scope of each track that the document knows, that of an
// incident included.
func recordedTracks(doc *checkpoint.Document) map[string]string {
	known := map[string]string{}

	for i := range doc.Incidents {
		known[doc.Incidents[i].TrackID] = doc.Incidents[i].ScopePath
	}

	for i := range doc.Tracks {
		known[doc.Tracks[i].ID] = doc.Tracks[i].ScopePath
	}

	return known
}

// handlerScopes returns the check whether a scope belongs to a compensation handler.
func handlerScopes(
	doc *checkpoint.Document, known map[string]string,
) func(path string) bool {
	var opened []scope.DataPath

	for i := range doc.Scopes {
		rec := &doc.Scopes[i]
		path := scope.DataPath(rec.Path)

		if _, ok := known[rec.HostTrack]; ok || rec.HostTrack == "" {
			continue
		}

		parent, err := path.DropTail()
		if err == nil && slices.ContainsFunc(doc.Sweeps,
			func(s checkpoint.SweepRecord) bool {
				return s.Running != nil && s.ScopePath == string(parent)
			}) {
			opened = append(opened, path)
		}
	}

	return func(path string) bool {
		return slices.ContainsFunc(opened, func(o scope.DataPath) bool {
			return underScope(scope.DataPath(path), o)
		})
	}
}

// handlerOfCall returns the scope in which the handler that has made the call works, and
// false if no handler has made it. The caller is either in a scope of the handler, or it is
// the handler itself: then it is in no table, and a sweep runs its node.
func handlerOfCall(
	doc *checkpoint.Document, call checkpoint.CallRecord,
	known map[string]string, inside func(path string) bool,
) (path string, found bool) {
	if path, ok := known[call.TrackID]; ok {
		return path, inside(path)
	}

	i := slices.IndexFunc(doc.Sweeps, func(s checkpoint.SweepRecord) bool {
		return s.Running != nil && s.Running.HandlerID == call.NodeID
	})
	if i < 0 {
		return "", false
	}

	return doc.Sweeps[i].ScopePath, true
}

// endHandlerCalls ends what the compensation handlers had called before the restart: a
// handler that runs again calls anew. A child that has ended stays as it is.
func (ls *loopState) endHandlerCalls() error {
	for i := range ls.inst.restoredSweeps {
		for _, id := range ls.inst.restoredSweeps[i].Calls {
			child, err := ls.reattachCall(id)
			if err != nil {
				return err
			}

			child.Terminate()
		}
	}

	return nil
}

// reattachCall finds the called instance of a record through the engine.
func (ls *loopState) reattachCall(childID string) (exec.ChildProcess, error) {
	if ls.inst.callReattach == nil {
		return nil, errs.New(
			errs.M("restored call to child %q: no call re-attach seam "+
				"is wired (the engine must pass WithCallReattacher)", childID),
			errs.C(errorClass, errs.InvalidState))
	}

	child, err := ls.inst.callReattach(childID)
	if err != nil {
		return nil, errs.New(
			errs.M("restored call: child %q didn't re-attach", childID),
			errs.C(errorClass, errs.OperationFailed),
			errs.E(err))
	}

	if child == nil {
		return nil, errs.New(
			errs.M("restored call: the re-attach seam returned no child %q", childID),
			errs.C(errorClass, errs.InvalidState))
	}

	return child, nil
}
