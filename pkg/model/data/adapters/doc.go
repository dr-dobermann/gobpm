// Package adapters lets a host's own Go struct participate directly as a
// navigable process value (ADR-011, §2.9.5): Wrap(&order) returns
// a live data.Record view — wrap, not convert — that every data seam (path
// walks, SetPath, DiffValues, conditions, mappings) consumes through the
// ordinary Record/Collection capabilities, with zero engine change.
//
// The adapter of a type answers for it, and is asked for at every use. The first that
// exists answers: a factory from Register; the value itself, if it is a data.Value; a
// table from Describe; reflection. Reflection is the default: it needs no preparation,
// finds the fields of a type once, and reaches a field by its position at every access. A
// table names the fields by functions, so a renamed field breaks the build and not a
// running process. The program cmd/gobpm-adapters writes the tables from the tags. A
// process sees no difference between the two.
//
// Concurrency invariant: after Wrap, access the value through the adapter
// (guarded by the root mutex). A host mutating the wrapped struct directly,
// concurrently with process evaluation, owns that synchronization itself —
// the same live-value posture values.Array.GetP takes.
package adapters

// errorClass identifies this package in classified errors.
const errorClass = "ADAPTERS_ERROR"
