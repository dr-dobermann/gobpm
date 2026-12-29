# FIX-054 «Comments name the landing and not the reason»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-29.
**Author:** Ruslan Gabitov.
**Branch:** `refactor/comment-references`.
**Issues:** #409.
**Paired doc:** none.
**Upstream:** self-contained (comments and the form of references). Decisions that
turn out to stand in no SAD or ADR are added there (§3.3.2).

**Grounded in (internal artifacts):**
- a parse of every Go file that is not a test on `cf5bd243`, and a prototype of the
  check of §3.4 on every file that it reads;
- `CLAUDE.md`, *Design docs — references*.

---

## §1 Symptoms

### §1.1 Comments refer to the record of a change

| Comments in Go files without the tests | Count |
|---|---|
| name an SRD or a FIX and no SAD or ADR | 1242 |
| name both | 360 |
| name a SAD or an ADR only | 790 |

The first two lines are in 269 files, 750 of the comments under `internal/instance`.
Another 21 files that are not Go do the same: `Makefile`, the workflows, scripts,
the SQL migrations.

A reader who follows `(SRD-049 FR-9)` in `internal/instance/scope_runtime.go` comes
to a requirement of a change that landed long ago. Nobody updates that text, and
nothing tells the reader whether it still holds.

### §1.2 A section without its document can't be followed

846 places in comments and strings name a section and not, directly before it, the
document it belongs to. The same sign stands for three things:

| Place | What it means |
|---|---|
| `§13.3.7` in `internal/instance/mi.go` | a section of BPMN |
| `§2.7` in `internal/instance/activity_exec.go` | a section of an ADR |
| `§4.7` in `pkg/convert/bpmn/eventdefs.go` | a section of an SRD |

About 60 more comments name a requirement or a milestone, `FR-3` in
`adapters/lua/engine.go`, without its document.

### §1.3 Users see it too

`UnsupportedElementError` prints `spec §13.3.4`, and other errors of
`pkg/convert/bpmn` print `(§10.4.1)`: the user can't know that BPMN is meant. Three
failures of the conformance suite `pkg/repository/repositorytest` and the help of
three examples name an SRD.

### §1.4 Some decisions stand nowhere else

60 comments were taken at random and followed to their documents. For 7 of them no
SAD or ADR with the decision was found: for example, that canceling a scope makes
its completed activities no longer compensable
(`internal/instance/scope_runtime.go`), or that a parameter without a type takes the
item of its association partner (`pkg/convert/bpmn/dataflow.go`). Several others
were untrue: the comment of `ErrRejected` in `internal/eventproc/eventproc.go` says
how a message waiter treats it, and only the waiter of signals looks at it.

## §2 Root Cause Analysis

- **The comment was written from the document at hand.** An SRD or a FIX was open
  while the code was written, so its number went into the comment.
- **The rule came later.** `CLAUDE.md` asks for the reason since FIX-044, for new
  and changed code only.
- **Nothing checks it.** `make ref-check` reads references to a SAD or an ADR.

## §3 Solution

### §3.1 Alternatives considered

| Question | Alternative | Decision |
|---|---|---|
| References to an SRD or a FIX | Check that they lead somewhere, and keep them | Rejected: they would still name how and not why. |
| | Remove them all by a program | Rejected: a decision that only the SRD holds would be lost, and nobody would know. |
| | **Decide each one (§3.2)** | Chosen. |
| References to BPMN | Keep all, with the word BPMN | Rejected: where an ADR decides, the reader needs the decision, and the ADR cites the standard. |
| | None in code | Rejected: many small rules of the import would have to move into ADRs only to be cited. |
| | **Only where the code carries out the text of the standard itself (§3.2, rule 3)** | Chosen by the owner. |
| Files that are not Go | Leave them out | Rejected: the rule speaks of code, and the check would have an exception for 21 files. |
| | **Include them; tooling has no ADR, so its reasons stand in words** | Chosen by the owner. |
| Texts that the program prints | Comments only, as #409 says | Rejected: a user can follow `§10.4.1` even less than a reader of the code. |
| | **The same rule for them** | Chosen. |
| Landing | A PR for each package | Rejected: the check could be turned on only by the last one, and this document could not change after the first. |
| | **One PR, a milestone for each group of packages** | Chosen by the owner. |
| The check | Extend `refcheck` | Rejected: what may be named in code is a rule of this repository, not of the utility. |
| | **A test in `internal/lintcfg`** | Chosen: `make ci` runs it already. |

### §3.2 What a comment refers to

"Code" is every file of §3.4. Each of these is a reference of its own, also if one
comment holds several:

- an SRD or a FIX, with its sections and requirements; a range or a chain,
  `SRD-035…039` or `SRD-036/037`, is one reference;
- a requirement, a milestone, an audit or another name that only the record of a
  change explains: `FR-3`, `M3f`, `RC2`;
- a section or a table without its document;
- a section or a table of BPMN, also where the word BPMN stands there already.

For each the first rule that fits holds:

1. **It tells only history**: "added by M3", "the shape before the fix". The words
   go together with the reference. A sentence that warns of a mistake keeps the
   mistake: "a lock held here deadlocks `State`".
2. **A SAD or an ADR decides what the comment speaks of.** The comment names the
   section, `ADR-023, §2.6`. The section must say what the comment relies on; the
   same subject is not enough. If the comment of the type or the function names the
   section already, a comment inside does not repeat it.
3. **The code does what the text of the standard says, and no SAD or ADR decides the
   point.** The comment names BPMN: `BPMN §10.4.1`. This is mostly the import and the
   export, and the elements of the model with their attributes. A departure from the
   standard, or a choice where it is silent, is not this case.
4. **A decision that no SAD or ADR holds**, and a user of the library sees it or
   several packages rely on it. A decision is what could have been settled in another
   way; how the code works inside is none. It goes on the list of §3.3.2. After it is
   in the SAD or the ADR, rule 2 holds.
5. **The reason is local.** It stands in words. If the comment gives it already, only
   the reference goes; if not, it is taken from the SRD or the FIX.

So where a SAD or an ADR decides, the section of the standard goes from the comment,
and the document cites it. If the document does not, the citation is added there with
the texts of §3.3.2.

A section of a SAD or an ADR that has no number and is needed gets one: the headings
"Rule 1" and "Rule 2" of ADR-017, §2, for example. A pin to a line of a Go file in a
comment becomes the name of the symbol. The numbers of issues and the paths into
`docs/bpmn-spec` stay.

A comment that proves untrue is corrected with its reference. If the code
contradicts a SAD or an ADR, neither is changed here: the owner gets the place with
both texts, and an issue is filed. The comment then says only what is true of the
code, in words, and names the issue instead of the section. §8 lists these places.

The form is that of `CLAUDE.md`. In code it becomes narrower in one point: the place
**directly follows** its document or another place of the same document, joined by a
comma, `and`, or both. `ADR-036, §2.1 and §2.4` is right. "ADR-036 decides it, see
§2.1" and `BPMN §13.4/§13.5` are not. After a place may stand its item, row, table or
page: `BPMN §10.4.1, Table 10.57`. A table alone follows BPMN too, `BPMN Table 10.14`.
The standard is written `BPMN`, without its version. The sign `§` stands only before a
number: in a sentence it is the word "section". A document is a SAD, an ADR or BPMN.
The code cites sections of no other standard today; the first one that does adds its
name to the check.

**Tests** keep their references: `*_test.go` and `testdata`. The conformance suites
in `pkg/repository/repositorytest` and `pkg/messaging/messagingtest` are packages for
the users, so they are code.

### §3.3 The work

#### §3.3.1 The decisions come first

For each package one list is made before any file changes: the file, the symbol, the
comment, the rule of §3.2, the document and the section, the new text. The files
outside the packages (§3.4) have a list of their own, with the target, the step or the
line in place of the symbol, so that every file belongs to one list. It is made by
one reader and checked by another, who opens each named section and compares it with
the comment and with the code. The list is not committed.

#### §3.3.2 The documents before the code

The entries of rule 4 are collected over all packages and grouped by document. Each
becomes a proposal: the SAD or the ADR, the place, the text. The owner approves the
texts, or decides that a reason is local. An accepted document that gets a point
gets a new version and a history row, and is a draft until the handover of the PR; one
that is a draft is only edited. A new point
stands after the last one of its section, so that no existing place moves. The twin
follows the approved text.

Only then the code follows, so that no comment names a point that does not exist.

#### §3.3.3 The code

The packages follow in groups, each a milestone. The plan of the milestones names
them after the lists exist.

#### §3.3.4 Texts that the program prints

- `UnsupportedElementError` prints `BPMN §13.3.4`. Its field `Section` keeps the
  place alone.
- Every other message follows §3.2: a rule of the standard is named `BPMN §10.4.1`, a
  decision of our own by the SAD or the ADR.
- The conformance suite and the help of the examples lose the SRD.
- `.golangci.yml` has one message of a linter rule that names an SRD; it loses it.

The changelog names the changed messages.

#### §3.3.5 `CLAUDE.md`

*Design docs — references* gets the rules of §3.2 for code: when BPMN is named, that
a place directly follows its document, and that a test checks it.

### §3.4 The check

`TestCodeNamesTheReason` in `internal/lintcfg` reads the tracked files, and the new
ones that git does not ignore. Left out are:

| Files | Reason |
|---|---|
| `*.md` | documents have rules of their own |
| `*_test.go`, `testdata` | tests keep their references |
| `docs/bpmn-spec` | the extract of the standard |
| binary files | no text |

It takes the marks of a comment (`//`, `#`, `--`, `*`, `<!--`) from the start of
each line and joins lines that follow each other and both have such a mark, so that
a reference may go over the end of a line. An empty line, a line of code and a
comment without text end it. A line without a mark, as in a docstring, stands alone.
It reports, with the file and the line:

1. an identifier of an SRD or a FIX, `SRD-049` or `FIX-013`;
2. a requirement, `FR-3` or `NFR-2`;
3. a `§`, or a table such as `Table 10.57`, that does not directly follow its document,
   as §3.2 defines it.

In a string that is put together from parts, the document and the place stand in one
part. A quoted text that holds nothing but a place, `"§13.5"`, is a value and
passes: the table `sections` of `pkg/convert/bpmn/dispatch.go` holds such.

Whether a named section of a SAD or an ADR exists stays with `make ref-check`.

## §4 Verification

### §4.1 Tests of the check

`TestLandingReferences` runs the search on texts of its own:

| Case | Expected |
|---|---|
| `SRD-049 FR-9`, `SRD-090.A`, `FIX-013 §1.4` | reported |
| `FR-3`, `NFR-2` | reported |
| `ADR-023, §2.6`; `ADR-036, §2.1 and §2.4`; `ADR-033, §2.1, item 3`; `ADR-036, §2.1, BPMN §13.5` | passes |
| `ADR-023,` at the end of a line and `§2.6` on the next, in `//`, `#` and `--` | passes |
| the same two lines with an empty line, an empty comment or code between them | reported |
| `BPMN §10.4.1, Table 10.57` | passes |
| `BPMN Table 10.14` | passes |
| `Table 10.14`; `the § of an element`; `BPMN 2.0 §13.5` | reported |
| `(§10.4.1)`; `BPMN §13.4/§13.5`; `the spec §13.4`; `ADR-036 decides it, see §2.1` | reported |
| `"§13.5"` in quotes, in code and in a comment | passes |
| the Go string `"at most one (§10.4.1)"` | reported |
| `"BPMN " +` and `"§10.4.1"` on the next line | passes, the limit of §5 |
| two wrong places on one line | both reported |
| a file with no text, an empty file | passes |

A second test puts a file of each kind into a repository of its own: a Go file, a
`Makefile`, a workflow and a migration are read; a Markdown file, a test, `testdata`,
an ignored file and one of `docs/bpmn-spec` are not.

### §4.2 Only comments change

A program that takes no part in the rewrite compares every changed file with
`origin/master`:

| File | What must be equal |
|---|---|
| Go | the sequence of tokens without comments; the directives `//go:`, `//line`, `//nolint` and `// +build` with their arguments and in their places between the tokens, `//nolint` without its explanation |
| YAML | the parsed value |
| XML (`.bpmn`) | the elements, attributes and texts without comments |
| `Makefile`, shell, SQL, others | the lines without those that hold only a comment. The first line of a script (`#!`) and the lines of a here-document or of a string are no comments |
| Python | the syntax tree without docstrings |

Where lines are compared, a line of code whose comment at the end has changed is
shown to a reader, who confirms that the code before it is the same. The strings of
§3.3.4, and the tests that expect one of them, are the only exceptions. They are in
a list: the file, the old text, the new one. The new test, `CLAUDE.md`, the
documents and the changelog are not compared.

### §4.3 The gate

- The comments in the branch equal those of the checked lists (§3.3.1). A comment or a
  section that was changed after the check is checked again.
- `make ci` passes, judged by `.ci/last-run.json`; `make docs-build` passes.

## §5 Prevention

- The check is part of the required gate.
- Known limits, which stay with the reader:
  - a section that exists and says something else;
  - a milestone, `M3b`, and other names that only the record of a change explains:
    such letters and numbers have other meanings too. They are searched for by hand
    once, in this change;
  - a page without its document, `p217`;
  - a string put together from `"BPMN "` and `"§10.4.1"`: the second part looks like a
    value; so does a place that a program prints alone;
  - a comment without any reference that gives no reason.

## §6 Regressions and side effects

- **Messages of errors change** (§3.3.4). A program that compares their text notices;
  the types and the fields stay.
- **The SQL migrations** change in their comments only. The adapters record the
  version of a migration and not its text, so an existing database is not affected.
- **`git blame`** shows this change for the comments. The old reference is one step
  behind it, and the SRDs and FIXes themselves stay.
- **Open branches** that add a reference to an SRD or a FIX fail the check after they
  are merged with `master`. It is corrected there.
- **Rollback:** revert the merge.

## §7 Related

- FIX-044, FIX-053 — the form of a reference and its check.
- #426 — ADR-002, ADR-003 and ADR-013 describe code that has changed. A comment that
  needs such a point names it only if the point still holds.

## §8 Implementation summary

### §8.1 Stages by commit

| Stage | Commit | Scope |
|---|---|---|
| M1 | `daae13f3` | the search for references, `TestLandingReferences`, `TestCodeFiles` |
| M2, M3 | `99c48625` | the missing decisions in 28 documents |
| M4 | `b0417ee9` | the Russian texts |
| M5 | `457e3f1e` | `internal/instance` |
| M6 | `fba6f558` | `pkg/thresher`, the other packages of `internal` |
| M7 | `3bf3c2b5` | `pkg/model`, `pkg/convert`, the printed texts |
| M8 | `5cc7b4da` | the other packages, the adapters, the runtime, the examples, files that are not Go |
| M9 | `d5883b76` | `TestCodeNamesTheReason`, `CLAUDE.md` |
| review | the next commit | comments that the branch review found untrue |

2094 comments and texts were read with the code that they stand at. A comparison of
the files without their comments shows no change of code apart from the texts of
§3.3.4, the table of sections and the tests.

### §8.2 Where the work differs from §3

- **Many comments were untrue.** They are corrected or removed, and comments that
  stood above another declaration are moved. The branch review read every changed
  comment against the body of its code and found about 130 more, most of them older
  than this change: a list that misses a case, a promise that an error path breaks, a
  wrong caller or goroutine. They are corrected in the same way.
- **Code that differs from its ADR** keeps its behaviour. The document keeps the
  rule, and an issue describes the difference: #429–#442. A comment at such a place
  names the issue.
- **The table `sections` of the converter named wrong sections** for a lane, a
  participant, a message flow, a boundary event, an Ad-Hoc Sub-Process and a Call
  Activity. They follow the text of BPMN 2.0.2 now, as do four places of the guides
  that named §10.7 for a transaction.
- **`TestAdHocRunsACallActivity` is new.** ADR-035, §2.8 now states that a Router can
  select a Call Activity; the code admitted it, and no test did.
- **The Russian texts of ADR-013, ADR-020 and ADR-036** were older than their base text
  and are complete now, as is the glossary of SAD-001.

### §8.3 Backlog

The Russian text of ADR-025 is at v.2, and its base text at v.5.1. It got only the
paragraph that this change added; the rest is a separate translation.

The review also found defects of the engine, which stay as they are here and go to
issues of their own.

## §9 Open questions

None.
