# FIX-053 «Nothing checks the references between living documents»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Accepted.
**Date:** 2026-12-29.
**Author:** Ruslan Gabitov.
**Branch:** `fix/document-references`.
**Issues:** #424, #423.
**Paired doc:** none.
**Upstream:** self-contained (tooling and the form of references). No decision of
a SAD or an ADR changes.

**Grounded in (internal artifacts):**
- `scripts/refcheck.sh` — the variables `code` and `living`, run on this tree with
  `living` set to the documents of §3.3.
- [`refcheck`](https://github.com/dr-dobermann/refcheck) v0.3.0 — its README,
  *References*, and probes of single forms.
- `docs/design/SAD-001-vision-and-architecture.md`, §16, *Subordinate ADRs*.
- `internal/lintcfg/toolpins_test.go` — `TestRefcheckScriptIsTheRelease`;
  `scripts/refcheck_test.go`.
- `CLAUDE.md` — *versioning and lifecycle*, *references from code*.

**Terms.** A *reference* is the identifier of a SAD or an ADR with the places named
after it. A *place* is a section, or an item of a numbered list in it. A *living
document* is one that is edited after its landing (§3.2). A *twin* is the Russian
translation of a SAD or an ADR in `docs/design/ru`. A *history row* is a row of the
table under the heading *Document History* of a SAD or an ADR, or of its
translation.

---

## §1 Symptoms

### §1.1 References name versions that are long gone

`docs/design/ADR-018-boundary-events-and-activity-interruption.md` relies on
`ADR-006 v.2 §2.6`. ADR-006 is at v.6, and its §2.6 has changed since. The rule
that a SAD, an ADR and a guide name no version is written in `CLAUDE.md`, but
nothing applies it. With `living` set, `refcheck` reports:

| | SAD and ADR | Twins |
|---|---|---|
| The reference contains a version | 674 | 625 |
| No comma before the place | 276 | 146 |
| No such document (ADR-038) | 2 | 2 |

The guides, the READMEs of the examples, `README.md`, `CONTRIBUTING.md` and
`conformance-status.md` have 151 more.

### §1.2 A changed section does not show the documents that rely on it

`make ref-check` prints a changed section with the places in the code that refer to
it. The places in other documents are not among them.

### §1.3 The table of ADRs in SAD-001 is out of date

*Subordinate ADRs* in §16 states a status and a version for each ADR. In 10 of its
21 numbered rows they differ from the ADR: ADR-006 stands as `Accepted v.1` and is
at v.6, ADR-007 stands as a draft and is accepted, ADR-013 and ADR-020 stand as
accepted and are drafts. The table ends at ADR-022; ADR-023 to ADR-040 are missing.

## §2 Root Cause Analysis

- **A version in a reference ages with every version of its target.** Of the
  references with a version in the SAD and the ADRs, more than half name one that is
  not the current one.
- **The rule had no check.** `refcheck` v0.2.0 read only files that are not
  documents. v0.3.0 has the variable `living`, and it is empty here.
- **The table repeats what each ADR says of itself.** Nobody who raises an ADR is
  told to change SAD-001, and no test compares the two.

## §3 Solution

### §3.1 Alternatives considered

| Question | Alternative | Decision |
|---|---|---|
| Which documents are checked | Only SAD and ADR, as #424 says | Rejected: guides and READMEs follow the same rule, and Markdown would have two forms of a reference side by side. |
| | **Every living document (§3.2)** | Chosen. |
| The twins | Correct them by hand and leave them unchecked | Rejected: they would drift again. |
| | **Check them too, against the English document** | Chosen: `refcheck` reads them if `living` names them. |
| A version in a history row | **Remove it, as #424 says** | Chosen: a document always relies on the current text of the others, so there is one rule without an exception. The date of the row leads to the old text in git. |
| | Put it before the identifier: `v.5 of ADR-006` | Rejected: a second form to know, and `refcheck` takes the version for one of the document before it in a list such as `v.2 of ADR-002, v.1 of ADR-007`. |
| | Leave the rows out of the check | Impossible: `refcheck` leaves out files, not lines. |
| The status in the table of SAD-001 | Remove only the version | Rejected: the status is out of date in the same way. |
| | **Remove the column** | Chosen: the header of an ADR is the one place of its status. |
| The ADRs missing in the table | Replace the table by a link to the directory | Rejected: *Scope* is the only overview of what each ADR decides. |
| | **Add them, and a test that the table is complete** | Chosen. |
| The versions of the documents | Raise the version of every changed document | Rejected, as in FIX-044: the form changes and no contract does. |
| | **Keep them, without a history row** | Chosen. |

### §3.2 The form of a reference

The rules of FIX-044 §3.2 for code hold for living documents too: a comma before
the place, no version, no slash, no range. Three rules are added.

1. **The place follows the identifier or its link directly.** `refcheck` reads
   `[ADR-006](ADR-006-….md), §2.6` and `[ADR-006, §2.6](ADR-006-….md)`. After a
   title, as in `[ADR-006 Events](ADR-006-….md), §2.6`, it takes the section for an
   explanation and checks nothing. A reference with a place therefore has no title
   in its link; one without a place may have it.
2. **A history row** follows the same rule. The place stays if the current section
   still has the point that the row speaks of. If the point has moved, the row names
   its present section. If it is gone, the row keeps the identifier and describes the
   point in words. A row that recorded only a change of versions says which
   references were updated.
3. **A sentence about an earlier text** of another document says so in words, such as
   "as ADR-002 first defined it".

A document still names its own version, in its header and in its history.

**Living** are: `docs/design/SAD-*.md`, `docs/design/ADR-*.md`, their twins,
`docs/design/index.md`, `docs/design/conformance-status.md`, `docs/guides`, the
READMEs of the examples and of the repository, and `CONTRIBUTING.md`.

**Not living**: these files are neither checked nor rewritten. Only `CLAUDE.md` is
edited, by hand, as §3.3.6 says.

| Files | Reason |
|---|---|
| `docs/srd`, `docs/fix` | records of one landing; they name the version they were written against |
| `CHANGELOG.md`, `docs/audit`, `docs/analytics`, `docs/camunda7`, `docs/backlog.md` | records and notes of their time |
| `docs/bpmn-spec` | the extract of the standard |
| `CLAUDE.md` | shows wrong forms as examples |

### §3.3 Changes by file

The reading of §3.3.2 comes first, on the text as it is now: the rewrite takes away
the version that tells which text a sentence relied on.

#### §3.3.1 The living documents — the form

A one-time program, which is not committed, rewrites the living documents:

1. it removes the version, in history rows too;
2. it puts a comma between the identifier or its link and the place, also across a
   line break;
3. it replaces a slash between two places by `and`, or by a comma in a list of
   three and more;
4. it takes the title out of a link that a place follows.

By hand: the sentences that §3.3.2 marked as true only of a version, history rows
that record a change of versions, ranges, the four references to the retired ADR-038, whose history rows
name it in words, and what `refcheck` still reports.

#### §3.3.2 The living documents — the meaning

A reference that names an older version may rely on a text that has changed. This
holds for every living document. A program takes each version of the target from git
and compares the section with the current one. For the SAD and the ADRs it gave:

| References in SAD and ADR with an older version | Count |
|---|---|
| The section reads the same today, apart from versions | 89 |
| The section has changed | 92 |
| The section did not exist under this number in that version | 2 |
| No section is named | 251 |

Every sentence whose reference has a version is read, also with the current version
and with an unchanged section: only the sentence tells whether it needs the version.
The 94 of the second and third line are also read against the current text of the
section, and so are those of the 251 that state something about the other
document. The guides, the READMEs and the other living documents are
compared and read in the same way. In a twin a reference takes the outcome of the
English one if the sentence, the version and the place are the same; every other one
is read on its own. The outcomes:

- the statement still holds: only the form changes;
- the sentence tells what happened at some time, such as when a rule was introduced
  or put off: it says so in words (§3.2, rule 3);
- it holds in another section: the reference names that section;
- the sentence tells how the engine works or what to do today, and is out of date: it
  is corrected in the document and in a twin of the same version, and listed in §8.2;
- the two documents contradict each other in a decision: the owner decides, and the
  branch does not land before that. The passage is changed then.

A twin that is at an older version than its document (ADR-013, ADR-020, ADR-025,
ADR-036) keeps its version and its text; only its references change.

Every change that the program of §3.3.1 cannot derive, those of §3.3.1 by hand and of
§3.3.3 and §3.3.6 included, is kept in one list: the file, the exact old passage and
the new one. An entry is written when the change
is decided, not taken from the finished text. The rewrite reads this list, and §4.2
compares with it. The list is not committed; §8.2 names the corrected sentences.

#### §3.3.3 SAD-001 and its twin — §16

- The column *Status* goes. *Scope* says in one or two sentences what the ADR
  decides now, without versions and without the history of its landing.
- ADR-023 to ADR-040 get a row, without the numbers that no document has. The row
  *Distribution & Scale*, which has no number, moves to the end.
- SAD-001 is a draft at v.1.3 and keeps its version.

#### §3.3.4 `scripts/refcheck.sh`

`living` names the documents of §3.2, and the comment above it gives the reasons of
the second table there. The header names two differences from the release: `code` and
`living`.

#### §3.3.5 Tests

- `scripts/refcheck_test.go`: the cases of §4.1.
- `internal/lintcfg/toolpins_test.go`: `TestRefcheckScriptIsTheRelease` knows the
  second difference.
- `internal/lintcfg`: a new test compares the identifiers in the table of SAD-001
  and of its twin with the files `ADR-*.md` in `docs/design`, both ways. It fails on
  a missing, a repeated and an unknown one.

#### §3.3.6 `CLAUDE.md`, `CONTRIBUTING.md`

- The section *references from code* becomes *references*: it holds for code and
  for living documents, with the rules of §3.2. What concerns only code (the reason
  and not the landing, the tests) stays marked as such.
- *Versioning and lifecycle* gives `ADR-020, §2.4` as the form, and no longer says
  that only code puts a comma before the section.
- The paragraph on `ref-check` names the living documents. For a changed section the
  author now also reads the places in other documents, and in their twins.
- The same section says that a section has one numbered list and no repeated names of
  rows if something refers to an item or a row.
- The section on twins says that no tool compares the languages, so the check of a
  translation compares the structure too.
- `CONTRIBUTING.md` follows the new name of the section and names what is checked.

## §4 Verification

### §4.1 Regression tests

`scripts/refcheck_test.go`, each case in a repository of its own:

| Case | Expected |
|---|---|
| A right reference in an ADR, in a twin and in a guide | code 0 |
| A wrong section in an ADR, a SAD, a twin, a guide, `conformance-status.md`, the README of an example, `README.md`, `CONTRIBUTING.md` | code 1 each, the file and the line are named |
| A version, and a missing comma, in an ADR | code 1 each |
| A version in a history row of an ADR | code 1 |
| A wrong section in an SRD, a FIX and `CHANGELOG.md` | code 0 |
| A section that an ADR refers to has changed since the base | code 0, the place in the ADR is shown |

The test of the table fails on a copy of the table with a row removed, repeated or
added.

### §4.2 The rewrite changes only the form

A program that does not share code with the rewrite compares every document with its
version on `origin/master`. It cuts both texts into references and the text between
them.

- The text between the references must be equal, character by character.
- For each pair of references the identifier, the target of the link and the ordered
  list of places must be equal. A slash, a comma and `and` between places count as
  the same separator.
- A title may be missing only if a place follows.
- No reference has a version, before or after the identifier.

Before the comparison the entries of the list are applied to the text of
`origin/master`, where each old passage must stand exactly once. The text of the
branch is only what is compared. Any other difference is an error.

### §4.3 The gate

- `make ref-check` passes on the branch.
- A search of our own in the living documents finds neither a place after a title in a
  link nor a place or a version after `'s`. `refcheck` reads neither form. Places
  after other words stay a limit (§5).
- `make ci` passes, judged by `.ci/last-run.json`; `make docs-build` passes.

## §5 Prevention

- The references of the living documents are part of the required gate, and a changed
  section names the documents that rely on it.
- A new ADR without a row in SAD-001 fails a test.
- Known limits, which stay with the reader:
  - a reference to an existing section that says something else;
  - a place after other words, such as a title: it is not checked;
  - a version after the place, `ADR-001, §1 v.2`: `refcheck` does not see it;
  - *Scope* in the table of SAD-001 can still fall behind its ADR;
  - a twin that lacks a change of its document: only its references are checked.

## §6 Regressions and side effects

- **Links.** Their targets do not change; `make link-check` and `make docs-build`
  confirm it.
- **Open branches.** A branch that adds a reference in the old form to a living
  document fails `ref-check` after it is merged with `master`. It is corrected there.
- **Accepted SRD and FIX.** They are not edited. What they say of a version stays
  true.
- **The next change of a much cited section** prints more places than before.
- **Rollback:** revert the merge. No code of the engine changes.

## §7 Related

- FIX-044 — the same check for code, and the rules of a reference.
- #409 — comments that refer only to an SRD or a FIX.

## §8 Implementation summary

### §8.1 Milestones

| Commit | What |
|---|---|
| `616fad74` | this document |
| `4968cb02` | the English documents: sentences that were out of date (§3.3.2), the table of SAD-001 (§3.3.3) |
| `af1ebb4c` | the outcome of an uncaught error, the twins, the test of the table, comments in Go |
| `364ab8a9` | the same outcome, grounded in the text of BPMN 2.0.2 |
| `66d45eec` | the form of every reference (§3.3.1) |
| `f816480b` | `living`, its tests, `CLAUDE.md`, `CONTRIBUTING.md` (§3.3.4 to §3.3.6) |
| `70f64e3c` | the findings of the branch review |

`make ci` passes on the tree of `70f64e3c`, 16 of 16 steps. The comparison of §4.2
read 3255 references in 222 documents and found no difference; it caught all 14
defects that were put in on purpose. `make docs-build` passes. Each of ten breaks of
the script failed a test.

### §8.2 What differs from the plan

- **Two decisions contradicted each other.** ADR-006, ADR-013, ADR-018, ADR-021 and
  ADR-023 said that an uncaught Error ends the instance. ADR-036, §2.1 says that the
  one of an activity opens an incident and the instance lives, and that an uncaught
  Error End Event ends the instance in error. The owner decided for ADR-036, which the
  code follows. The guides on errors, escalations, call activities and observability,
  both READMEs and the comments in five Go files said the old outcome too.
- **The extract of the standard claimed more than the standard.** BPMN 2.0.2 leaves
  the behavior of the Process unspecified after an uncaught Error End Event (§10.5.3,
  Table 10.88). ADR-036 and `docs/bpmn-spec` now say so.
- **Sentences about the future that has come.** ADR-001, 002, 004, 005, 006, 009, 010,
  011, 013, 014, 015, 016, 018, 021, 026, 027, 028, 030 and SAD-001 called decisions
  open that a later ADR has made. They now name it.
- **Wrong sections.** `examples/structural-output-mapping` and `examples/README.md`
  meant ADR-011, §2.9.3; ADR-026 meant ADR-006, §2.2; ADR-040 named rows that stand in
  the register of the import epic and not in ADR-024, §2.16.
- **A version in a history row** was first moved before the identifier. `refcheck`
  took it for a version of the document before it in a list, and the owner dropped
  the exception: a document relies on the current text of the others (§3.2, rule 2).
- **The branch review added three things.** `living` also names `docs/index.md`,
  `SECURITY.md` and the READMEs under `internal`; §3.3 did not list them. The test of
  the table reports a line that it can't read as a row, where it skipped it. The
  comments of `BpmnError` and `PhaseIncident` name every outcome and kind.

### §8.3 Not in this change

- #426: ADR-002, ADR-003 and ADR-013 describe code that has changed.
- #427: an Error boundary without a code catches nothing; the standard says any Error.

## §9 Open questions

None.
