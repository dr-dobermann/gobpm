package hinteraction

// RoleKind identifies which level of BPMN's ResourceRole chain a role occupies.
//
// The chain PotentialOwner → HumanPerformer → Performer → ResourceRole adds no
// attributes at any level, so the whole hierarchy carries exactly one bit of
// information: which role this is. The kind is that bit, which is why gobpm
// models the chain as a discriminator rather than as four types that would
// differ in no field (ADR-020, §2.5.4).
type RoleKind string

const (
	// RoleResource is a bare ResourceRole: a resource associated with the
	// activity, human or not. Declarative — it grants no authorization.
	RoleResource RoleKind = "ResourceRole"

	// RolePerformer is BPMN 1.2's generic performer — "the resource that will
	// perform or will be responsible for the Activity" (ADR-020, §2.5.4), which
	// the standard does not restrict to people. Declarative.
	RolePerformer RoleKind = "Performer"

	// RoleHumanPerformer is the human specialization BPMN 2.0 added beside the
	// generic Performer, "allowing specifying more specific human roles"
	// (ADR-020, §2.5.4). It grants authorization.
	RoleHumanPerformer RoleKind = "HumanPerformer"

	// RolePotentialOwner names the "persons who can claim and work on" a User
	// Task, one of whom "becomes the actual owner of a Task, usually by
	// explicitly claiming it" (ADR-020, §2.5.4). It grants authorization.
	RolePotentialOwner RoleKind = "PotentialOwner"
)

// authorizingKinds are the role kinds that contribute human eligibility.
//
// A bare ResourceRole or a Performer may name a machine, a system or an
// organization — which is precisely why BPMN 2.0 introduced HumanPerformer
// beside the generic role. Treating either as a grant of human authorization
// would read a claim into the standard that its own rationale denies, and
// would do so in the permissive direction (ADR-020, §2.5.4).
var authorizingKinds = map[RoleKind]bool{
	RoleHumanPerformer: true,
	RolePotentialOwner: true,
}

// Authorizes reports whether a role of this kind contributes to a task's
// eligible set (ADR-020, §2.5.4). An unknown kind authorizes nothing.
func (k RoleKind) Authorizes() bool {
	return authorizingKinds[k]
}
