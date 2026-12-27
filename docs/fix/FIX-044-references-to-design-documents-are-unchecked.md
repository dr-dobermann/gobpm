# FIX-044 «Nothing checks the references from code to design documents»

**Type:** FIX (one-shot; not rewritten after landing).
**Status:** Accepted.
**Date:** 2026-12-27.
**Author:** Ruslan Gabitov.
**Branch:** `fix/design-references`.
**Issue:** #403.
**Paired doc:** none.
**Upstream:** self-contained (tooling and the form of references). No decision of
a SAD or an ADR changes.

**Grounded in (internal artifacts):**
- `Makefile` — the `*_VERSION` pins, `require-go-tool`, `tools`, `link-check`,
  `COVER_BASE`, `CI_CORE_STEPS`, `workflow-check`.
- `.github/workflows/check.yml` — the `check` job, its checkout with
  `fetch-depth: 0`.
- `scripts/check-tool-pins.sh` — the `tools` table;
  `internal/lintcfg/toolpins_test.go` — `TestPinBotCoversEveryPin`.
- [`refcheck`](https://github.com/dr-dobermann/refcheck) v0.2.0 — the utility
  and its `scripts/refcheck.sh`, run on a copy of this repository.

**Terms.** A *reference* is the identifier of a SAD or an ADR with the places
named after it; this document deals with those in files that are not Markdown. A *place* is a section, or an item
of a numbered list in it. A *document* is a SAD or an ADR in `docs/design`; a
*twin* is its Russian translation in `docs/design/ru`.

---

## §1 Symptoms

### §1.1 A dead reference went unnoticed

`Dispatcher.BindReporter` in `pkg/tasks/localdispatcher/localdispatcher.go`
explains itself by a section that does not exist:

```go
// BindReporter installs the engine's shared Reporter at startup
// (tasks.ReporterBinder, ADR-013 v.2 §3.2), so the dispatcher's JobState facts
// land on the one engine seam (echo + observers).
```

ADR-013 has no section 3.2. No step of the gate reports it.

### §1.2 A changed section does not show the code that relies on it

The tree has 1460 references in 483 files, 1439 of them in Go code. When a
section changes, the author of the change has to find the code that relies on it
by hand.

### §1.3 `refcheck` cannot read the present form

`refcheck` v0.2.0 answers both questions, but on this tree it reports
`no such document` for every reference: the titles are written `# ADR-013 — …`,
and it expects `# ADR-013: …`. On a copy with changed titles the references
themselves fail:

| Finding | Example |
|---|---|
| A version in the reference | `ADR-013 v.2 §3.2` |
| No comma before the place | `ADR-006 §2.1` |
| No such section | `ADR-006 §2.9.3` |
| A slash or a range | `ADR-026 §2.2/§2.4`, `ADR-024 §2.1–§2.3` |
| An ambiguous section | `ADR-013 §2.11` |

## §2 Root Cause Analysis

### §2.1 The form of a reference was never fixed

No rule says how code refers to a document, so versions, slashes and ranges
appeared next to each other. A version in code is wrong by its nature: the code
follows the document as it is now, and the number only says when the comment was
written.

### §2.2 Some points have no heading of their own

- **ADR-005:** the headings of §2.12 and its subsections carry the sign:
  `### §2.12 Event-Based gateway`. A section number is read without it.
- **ADR-006:** §2.9.1 to §2.9.5 are bold paragraphs, not headings.
- **ADR-033:** `§2.1.3` in three places of the code means item 3 of the list in
  §2.1.

### §2.3 ADR-013 has two sections 2.11

*Visibility policy* and, after §2.12, *The token view carries iteration state*,
added in v.3. The code refers only to the first.

### §2.4 One reference runs into a section of BPMN

`broadcastSignal` in `internal/eventproc/eventhub/eventhub.go` says
`(ADR-006 §2.1, §10.5.1)`. The second number is a section of BPMN 2.0
(`docs/bpmn-spec/semantics/event-handling.md`, §1), but it reads as a section of
ADR-006.

### §2.5 Why it was not caught

`link-check` reads links in Markdown. A reference in a comment is not a link, and
nothing else looks at it.

## §3 Solution

### §3.1 Alternatives considered

| Question | Alternative | Decision |
|---|---|---|
| How to check | A checker of our own in this repository | Rejected: `refcheck` exists, is tested and is used by a second project. |
| | **`refcheck`, pinned like the other tools** | Chosen (owner). |
| The form | Teach the utility the present form | Rejected: it holds versions and ranges, which hide what the code relies on. |
| | **Change the references to the form of the utility** | Chosen (owner). |
| Section numbers with a letter, such as `2.13b.1e` | Renumber them | Rejected (owner): accepted documents refer to these numbers. |
| | **Keep them; `refcheck` v0.2.0 reads them** | Chosen (owner). |
| The versions of the documents | Raise the version of every changed document | Rejected: titles and headings change their form, and no contract changes. The renumbered section belongs to ADR-013 v.3, which is a draft: a draft is edited without a new version. |
| | **Keep the versions** | Chosen (owner). |
| The second §2.11 of ADR-013 | Renumber the first | Rejected: the code and SRD-041 refer to it. |
| | **The second becomes §2.13** | Chosen (owner): it already stands after §2.12. |
| `§2.1.3` of ADR-033, item 3 of a list | Make the items of the list headings | Rejected: the list of seven parts of one document would be torn apart, and the notation has a form for an item. |
| | **Refer to the item** | Chosen: the document stays as it is. |
| Where `refcheck.sh` comes from | Run the copy in the Go module cache | Rejected: the lists that a repository adapts stand inside the script, and it would have to be patched on every run. |
| | **A copy in `scripts/`, and a test that its version is the pinned one** | Chosen. The weekly pin bump changes only the `Makefile`; the test makes its PR fail until the script is taken over too, since the two are released together. The local differences (§3.3.3) are put in again then; a test of §4.1 fails without them. |
| The base of the comparison | `master`, the default of the script | Rejected: the checkout of a PR on GitHub has no local `master`, and the script ends with code 2. |
| | **`COVER_BASE` (`origin/master`)** | Chosen: the same base as that of the diff-coverage gate. |
| A changed section that code refers to and that still exists | Fail the gate | Rejected: a program cannot tell whether the code still fits, and the gate would stay red after the check by hand. |
| | **Show it and pass** | Chosen: this is how the script works. The author reads the places named. |

### §3.2 The form of a reference

The rule goes to `CLAUDE.md`, in a section of its own; other places refer to it.

1. A title is `# ADR-NNN: Title` or `# SAD-NNN: Title`, in twins too.
2. A point that code refers to is a heading that starts with its number, without
   `§`, or an item of a numbered list. The list stands directly in the section,
   not inside another list or block; an item inside an item cannot be named.
3. A reference is the identifier, then a comma and the place:
   `ADR-006, §2.9.3`. An item is named after its section, and both are one
   place: `ADR-033, §2.1, item 3`. Without a place the reference names the whole
   document.
4. Several places are separated by a comma or `and`: `ADR-026, §2.2 and §2.4`.
   There is no slash and no range: every place is named.
5. A reference has no version.
6. The places end at the first word that names none. A bare `§` after a
   separator still belongs to the document before it, so a section of another
   source always names its source: `ADR-006, §2.1, BPMN §10.5.1`.

Rules 1 and 2 are about the documents and their twins, rules 3 to 6 about
references in files that are not Markdown; `refcheck` does not read Markdown. There
a SAD, an ADR and a guide name no version either, and put no comma before the
section: `ADR-006 §2.9.3`. An SRD or a FIX names the version
of the SAD or the ADR it was written against, as a part of the record, and has no
version of its own (owner).

**Code refers to the reason, not to the landing** (owner). A comment says why the
code is as it is and refers to the SAD or the ADR that decides it. An SRD or a FIX
tells how one change was made, and the code shows that itself, so new and changed
code does not refer to one. If no SAD or ADR gives the reason, either it is missing
there and is added first, or the reason is local and the comment states it in words.
A test may name the requirement or the defect it proves. The present references to an
SRD or a FIX stay for now and are not checked: 1298 comments in 218 files, without
the tests, name nothing else, and each needs a decision of its own (#409).

References to BPMN, such as `BPMN §10.5.1`, stay in the code and are not checked
either: the step covers the project's own contracts in `docs/design`, and BPMN 2.0
is an external standard whose sections do not change with the project.

A reference whose section is not found is repaired in one of three ways. The
document has the point under that number, but not as a heading: the document gets
the heading. The point is an item of a list: the reference names the item. The
document has no such point: the reference names the one that states what the
comment relies on.

### §3.3 Changes by file

#### §3.3.1 `docs/design/*.md` and `docs/design/ru/*.md` — titles and headings

| Document | Change |
|---|---|
| All 39 documents and 30 twins | The dash after the identifier in the title becomes a colon |
| ADR-005 and its twin | `§` goes from the headings of §2.12 and its subsections |
| ADR-006 | The bold leads of §2.9.1 to §2.9.5 become headings of the fourth level; their text and order stay |
| Twin of ADR-006 | The same for §2.9.1 to §2.9.4; it has no §2.9.5, because it is still at v.5 |
| ADR-013 | The second §2.11 becomes §2.13, and what refers to it follows: the mention in §2.1 and the history row of v.3, which adds that the number was §2.11 at first. The twin is still at v.2 and has no such section |
| ADR-036, a draft at v.2 | Its three references to §2.11 of ADR-013 v.3 (header, §2.4a, history) mean the iteration view; the number becomes §2.13, the version stays |

SRD-090.A refers to the second section as §2.11. It is accepted and is not
edited, so from now on its number names *Visibility policy*; the history row of
ADR-013 leads its reader to §2.13. The titles and headings of the twins change as the table says. What the
twins of ADR-006 and ADR-013 lack, the changes of v.6 and of v.3, is a
translation of its own and not part of this fix.

#### §3.3.2 Files with references — the form

A one-time program, which is not committed, rewrites every tracked file outside
`docs/design` that is not Markdown:

1. it removes a version after the identifier, also after a line break;
2. it puts a comma between the identifier and `§`, also if a line break and a
   comment mark stand between them: the comma ends the first line, and the break
   stays;
3. it replaces a slash between two sections by `and`.

References stand also in string literals: 29 lines of Go code, 9 of them in
tests. The other 20 are texts that a user may see, such as `a nested Transaction
Sub-Process isn't supported (ADR-028 §2.8)`. They and the messages of `depguard`
in `.golangci.yml` change in the same way: only a comma is added or a version
removed. The comments in `adapters/*/migrations/0001_init.sql` change too. That is
safe: the migrations are tracked by their number, not by their content.

By hand:

| Place | Now | Becomes |
|---|---|---|
| `localdispatcher.go`, `BindReporter` | `ADR-013 v.2 §3.2` | `ADR-013, §2.7a`: the section states the invariant that the comment explains, and names the dispatcher |
| `eventhub.go`, `broadcastSignal` | `ADR-006 §2.1, §10.5.1` | `ADR-006, §2.1, BPMN §10.5.1` |
| `checkpoint/codec.go`, `checkpoint/schema4_test.go`, `composite_restore_test.go` | `ADR-033 §2.1.3` | `ADR-033, §2.1, item 3` |
| `pkg/model/events/event.go` | `ADR-011 v.2 §2.2-§2.3` | `ADR-011, §2.2 and §2.3` |
| `pkg/model/events/boundary.go` | `ADR-018 v.1 §2.2-§2.3` | `ADR-018, §2.2 and §2.3` |
| `pkg/convert/doc.go` | `ADR-024 §2.1–§2.3` | `ADR-024, §2.1, §2.2 and §2.3` |
| `internal/instance/mi.go` | `ADR-025 §2.4–§2.9` | `ADR-025, §2.4, §2.5, §2.6, §2.7, §2.8 and §2.9` |
| `pkg/model/events/start.go`, `waiters/timer.go` | a slash after a line break | `and` |
| `pkg/observability/fact.go` | `ADR-010/011` | `ADR-010 and ADR-011` |
| `internal/instance/result_assembly_test.go` | `ADR-025 §2.6 as extended by §2.6.1` | `ADR-025, §2.6 and §2.6.1, which extends it` |
| `checkpoint/document.go`, `Document.Calls` | `ADR-033 v.4 §2.1 item 7` | `ADR-033, §2.1, item 7` |
| `pkg/exec/waitholders.go`, `WaitHolders` | `the ADR §2.4 safety` | `the ADR-007, §2.4 safety` |
| `compensation_ledger.go` | `cite "the ADR-025 §2.10 deferral"`, a quotation that the comma would change | `rest on a deferral in ADR-025, §2.10` |

The last five are not reported by `refcheck`: it reads `ADR-010`, `§2.6` and `§2.1`
and takes the rest for an explanation, an `ADR` without a number is no identifier,
and a changed quotation is a correct reference. The item and the quotation were
found by the review, the other three by a search of our own. It joins the lines of
a comment, reads a reference by rules 3 and 4 of §3.2, and lists it if one of these
follows: a slash
and a digit, or a `§` within the next 22 characters with no semicolon, closing
bracket or capital letter before it. A capital letter begins the name of another
source, such as `BPMN`. It also lists `ADR` or `SAD` without a number before a
`§`.

#### §3.3.3 `scripts/refcheck.sh` — new file

The script of `refcheck` v0.2.0. Its own settings for the documents
(`docs/design` without `docs/design/ru`) and for the identifiers (`SAD` and `ADR`)
fit this repository and stay. Two things differ from the original:

- the header names the version it was taken from:
  `# This is scripts/refcheck.sh of refcheck v0.2.0`;
- `code`, the list of the files that are searched, includes `*_test.go`: the tests
  here refer to real documents. So it covers every file outside `docs/design`
  except Markdown, `.golangci.yml` and the SQL files included.

#### §3.3.4 `Makefile`, `check.yml`, `check-tool-pins.sh` — the gate

- `REFCHECK_VERSION := v0.2.0`; `make tools` installs the utility.
- The target `ref-check` calls `require-go-tool` for `refcheck`, which refuses a
  missing binary and one of another version, and then
  `scripts/refcheck.sh $(COVER_BASE)`.
- `ref-check` joins `CI_CORE_STEPS` after `link-check`, and `check.yml` gets a
  step at the same place. The checkout there already has the whole history.
- `refcheck` joins the `tools` table of `check-tool-pins.sh`.
- The comments of the `Makefile` that count the steps follow: twelve core steps,
  sixteen in `make ci`.

The step reads every file that `code` covers, in the whole working tree, whether it
has changed or not. The base serves only to find the sections that have changed.

| Case | Result |
|---|---|
| Every reference is right | passes |
| A reference is wrong | fails with `path:line: message` |
| A section that code refers to has changed since the base and still exists | shows the old and the new text and the places; passes |
| A section that code refers to has gone | shows the old text and the places; fails, because the references are wrong |
| `refcheck` is missing or has another version | fails and names `make tools` |
| No common ancestor with the base: a shallow clone, or `origin/master` was never fetched | fails with code 2 and names the base |
| Two documents in `docs/design`, twins not counted, have one identifier | fails with code 2 and names both files |

#### §3.3.5 Tests

- `scripts/refcheck_test.go`, new: the script as it is configured here, in
  temporary repositories (§4.1). The rules of the utility and of the script are
  tested in their own repository and are not repeated.
- `internal/lintcfg/toolpins_test.go`: `TestRefcheckScriptMatchesPin` compares the
  version in the header of the script with `REFCHECK_VERSION`.
  `TestRefcheckScriptIsTheRelease` compares the whole script with the one of the
  release in the module cache, where `make tools` puts it: only the header and the
  line `code=` may differ. Without it the tests of the other repository would say
  nothing about this copy. It is skipped if the release is not in the cache, and
  fails if the release is there without the script.

The first is skipped, with a hint to `make tools`, if `refcheck` is not in `PATH`,
as `run_examples_test.go` does without `timeout`. The gate loses nothing by it:
`ref-check` stands before the tests and fails without the utility.

#### §3.3.6 `CLAUDE.md`, `CONTRIBUTING.md`, `CHANGELOG.md`, the READMEs

- `CLAUDE.md`: the rule of §3.2; `ref-check` in the list of the core steps, with a
  paragraph on what to do with a shown section; twelve core steps, and sixteen in
  the example of a run.
- The script needs bash 4.4 and a git with PCRE, and macOS comes with bash 3.2. The
  advice for macOS in `CLAUDE.md`, `README.md` and `README.ru.md` becomes
  `brew install coreutils bash git`.
- `CONTRIBUTING.md`: `make ref-check` in the list of the checks.
- `CONTRIBUTING.md` also names the base and where the rules of a reference stand.
- `scripts/check-tool-pins.sh`: the PR of the bot says that the script has to be
  taken over by hand.
- `CHANGELOG.md`, `[Unreleased]`, *Added*: the step. *Changed*: error texts that
  name an ADR have a comma before the section and no version.

## §4 Verification

### §4.1 Regression tests

`scripts/refcheck_test.go`, each case in a repository of its own:

| Case | Expected |
|---|---|
| References to a section, to a section with a letter and to an item, all right, and one to an SRD that does not exist | code 0 |
| A wrong section in `a.go`, which has not changed since the base | code 1, the file and the line are named |
| A wrong section of the third level, `§2.1b.7`, below one that exists | code 1 |
| A wrong section in `a_test.go` | code 1 |
| A wrong section in a file of another kind, `a.sql` | code 1 |
| A wrong section of a SAD | code 1 |
| A wrong section in a file of `docs/design` that is not Markdown | code 0 |
| A wrong section in a Markdown file | code 0 |
| A twin in `docs/design/ru` with the same identifier | code 0 |
| The base does not exist | code 2 |

`TestRefcheckScriptMatchesPin` fails if the header is missing, names another
version or stands there twice. `TestRefcheckScriptIsTheRelease` fails if any other
line of the script is changed.

`TestPinBotCoversEveryPin` and `make workflow-check` exist already; they fail if
the table or the workflow misses the new tool or step.

### §4.2 The rewrite changes only the form

A program compares every rewritten file with its version on `origin/master`.
Before the comparison it removes from both the versions and commas after the
identifiers of documents, and treats `and` between two sections as a slash. What
differs then must be exactly the places of the table in §3.3.2. A look at the
changed lines alone would not do: it does not show whether the rest of such a line
stayed as it was.

### §4.3 The gate

- `make ref-check` passes on the branch. With `2.13b.1e` renamed in ADR-025 it
  names the 14 references that lose their section.
- The search of §3.3.2 for places that `refcheck` does not read finds nothing.
- `make ci` passes, judged by `.ci/last-run.json`; `make docs-build` passes.

## §5 Prevention

- The step is part of the required gate, so a dead reference or a wrong form
  fails the PR that brings it.
- Known limits, which stay with the reader:
  - a reference to an existing section that says something else;
  - a place that follows other words, and a second number after a slash in an
    identifier: only the first part is read;
  - a document whose title has another form and which no code refers to: it is no
    document for the script. As soon as code refers to it, the step fails.

## §6 Regressions and side effects

### §6.1 What may rely on the old form

- **Links to headings.** No Markdown file links to a heading of a design document,
  so the new headings break no link; `make link-check` and `make docs-build`
  confirm it.
- **Texts of errors.** A host that compares a whole error text sees the change.
  Classes of errors do not change. No test of this repository compares such a
  text with the section in it.
- **Navigation of the site.** It takes the titles from the documents and shows the
  colon.
- **Open branches.** A branch with references in the old form fails `ref-check`
  as soon as it is merged with `master`, and so does its PR, since GitHub checks the
  merged state. The references are corrected on that branch.
- **This PR.** The script finds no old versions of the documents, because their
  titles on `master` have the old form; it checks the references and compares
  nothing. The comparison works from the next PR on.

### §6.2 Rollback

Revert the merge. No data and no API depend on it.

## §7 Related

- FIX-034 — `link-check`, the same check for links in Markdown.
- FIX-042 — the `Makefile` as the only place of a tool pin, and `workflow-check`.
- ADR-013 v.3, ADR-036 v.2 — the documents whose section number or reference
  changes.

## §8 Implementation summary

### §8.1 Stages by commit (branch `fix/design-references`)

| Commit | Scope |
|---|---|
| `3ebc5a34` | this document, before the code |
| `213ac89b` | §3.3.1: titles, headings, the second §2.11 of ADR-013 |
| `b9567af5` | §3.3.2: the form of the references |
| `0828b2a6` | §3.3.3 to §3.3.6: the script, the step of the gate, the tests |
| `75f3d39b` | review pass 1; the rule about the reason and the landing in §3.2 |
| `5adf59da` | review pass 2 |

### §8.2 Empirical findings against the draft

- **The draft had the rule about versions wrong.** It said that a reference in
  Markdown keeps the version of its target. The owner's rule is that only the record
  of an SRD or a FIX does (§3.2).
- **The rule about the reason came during the review.** The owner asked that code
  refer to a SAD or an ADR first. The present references are a work of their own.
- **The rewrite needed a reader.** `refcheck` accepts `ADR-033, §2.1 item 7` and reads
  only the section; a comma put into a quotation makes it a wrong quotation. The
  comparison of §4.2 shows neither.
- **A copy of a tested script is not a tested script.** The draft compared only the
  version in the header, so any other line could change unseen.
  `TestRefcheckScriptIsTheRelease` came from the first review pass.
- **Cases missing from the first tests** were found by breaking the script on purpose
  and by the check of the milestone: a section of the third level, a file that is neither Go nor Markdown, a SAD, and a
  file of `docs/design` that is not Markdown.
- **The independent review took two passes**, by `qwen3.8-max`. Of the 20 notes of the
  first, 13 were agreed, six rejected, and one went to #409. All five notes of the
  second were agreed; none was a defect of the engine or of the step. Their repairs
  were not reviewed again.

### §8.3 Backlog

- #409: the comments that refer only to an SRD or a FIX, and the references to BPMN
  in the code.
- The twins of ADR-006 and ADR-013 are at an older version than the English texts
  (§3.3.1).

## §9 Open questions

None.
