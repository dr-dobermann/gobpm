# Documentation rules

These rules hold for this repository. The maintainer also works by general rules, the
skill `/sdd` and the skills it calls, which are not a part of it. Where the two differ,
also in a template of a skill, this file is right.

## 1. The standard

The governing standard is **BPMN 2.0**. Every claim of an ADR or a SAD about it is
checked against its text, never taken from memory, and cited by section: the name of
an element, a cardinality, a semantic, a rule of a life cycle, a term, and also "the
standard is silent on Y". Silence is no mandate.

The sources, to be read and quoted, in this order:

1. `docs/bpmn-spec/`, the extract kept in the repository, with the section numbers
   of the standard (correlation is `§8.4.2`);
2. the text of the standard and the BPMN notebook in NotebookLM, for clauses that
   the extract does not have.

Where the engine departs from the standard on purpose, the document says so as an
**engine choice**, in a subsection "Engine notes", and never as if the standard said
it. The names of the standard are kept.

## 2. Life cycle and versions

| | SAD, ADR | SRD, FIX |
|---|---|---|
| What it is | the current contract | the record of one landing |
| Version | `v.1`, `v.2`, …, with a row in *Document History* that says what changed and why | none |
| Change while `Draft` | edited, without a new version or a new row | edited |
| Change once `Accepted` | a new version, `Draft` again until the change has landed | a new document |
| Edited after its PR is created | yes | never |

- An addition to SRD-XXX is SRD-XXX.YY, where Y is a digit; the older parts with a
  letter, such as SRD-090.D, keep it. An addition to FIX-XXX is a new FIX that refers
  to it.
- A change of a SAD or an ADR updates the living documents (§4) and the code that refer
  to it in the same PR. An SRD or a FIX that has landed stays as it is.
- A correction of a `Draft` gets no version of its own, no v.2.1: it goes into the
  version in work.
- The status changes at the handover of the PR, when the work has landed and the audit
  of the document against the code (`/doc-check`) passes: never in the middle of the
  work, and never to freeze a document that is still edited.
- Older SRDs that carry a version (`SRD-071 v.2.5`) keep it, and a reference to one
  of them names it.

## 3. Form

- The title is the identifier, a colon and the name, in every kind of document and in a
  translation: `# ADR-006: Title`, `# FIX-100: Title`.
- A numbered heading starts with its number, without `§`: `### 2.1 Title`. A section that
  something refers to has such a heading. A section number is used once in a document.
- A section has one numbered list, and the names of the rows of its tables do not
  repeat, if something refers to an item or a row.
- A FIX or an SRD that has landed in another form keeps it.

## 4. References to a SAD or an ADR

`make ref-check` reads the references in the tracked files and in the new ones that
git does not ignore:

- in every text file outside `docs/design` that is not Markdown;
- in the **living** documents: the SAD, the ADRs and their translations,
  `docs/design/index.md`, `docs/design/conformance-status.md`, the guides,
  `docs/index.md`, the READMEs of the repository root, of the examples and under
  `internal`, `SECURITY.md` and `CONTRIBUTING.md`.

An SRD, a FIX, the changelog and other records of their time are not checked, and
neither is a reference to BPMN, an SRD or a FIX. What the check cannot see is listed
in FIX-044 §5 and FIX-053 §5: a place that follows other words, for example.

The form, in code and in documents:

- **The identifier, a comma, the place:** `ADR-006, §2.9.3`.
- **No version**, also in the rows of *Document History*: a reference means the
  current text, and git keeps the old one. A sentence about an earlier text says so in
  words: "as ADR-002 first defined it". A row whose point has moved names its present
  section; if the point is gone, the row keeps the identifier and describes the point
  in words.
- **In a link** the place follows the identifier or the link: `[ADR-006, §2.6](…)` or
  `[ADR-006](…), §2.6`. A link with a title, `[ADR-006 Events](…)`, has no place after
  it, because the check does not read it.
- **An item of a numbered list** is named after its section: `ADR-033, §2.1, item 3`.
  The list stands directly in the section; an item inside an item cannot be named.
- **Several places** are separated by a comma or `and`: `ADR-026, §2.2 and §2.4`. No
  slash and no range. `and` stays English in a translation.
- **A section of another source** names the source, because a bare `§` belongs to the
  document before it: `ADR-006, §2.1, BPMN §10.5.1`.

An SRD and a FIX are records and write their own references with the version they were
written against, without the comma: `ADR-020 v.2 §2.4`. A reference to an SRD or a FIX
has no version, except to an older SRD that carries one (§2).

## 5. References from code

- **Name the reason, not the landing.** A comment says why the code is as it is and
  refers to the SAD or the ADR that decides it, never to an SRD or a FIX: they tell
  how a change was made, and the code shows that itself. If no SAD or ADR gives the
  reason, either it is missing there and is added first, or it is local and the comment
  states it in words. Where the code differs from an ADR, the comment names the issue:
  `(#430)`.
- **BPMN only for its own text.** If the code carries out a rule of the standard about
  which no SAD or ADR decides anything, the comment names the standard:
  `BPMN §10.4.1, Table 10.57`. Where a SAD or an ADR decides, only that is named.
- **The document stands directly before the place**: `BPMN §13.4`, `ADR-023, §2.6`. A
  bare `§13.4` and a bare `Table 10.57` are errors.
- **All of this holds also for every text that the program prints** and for files that
  are not Go: the Makefile, the workflows, the scripts, SQL.
- **Tests are the exception:** a test may name the requirement or the defect it proves,
  `SRD-090.D T-13`.

`TestCodeNamesTheReason` in `internal/lintcfg` checks these forms. It cannot tell
whether the named section gives the reason.

## 6. References to code

A document names the file and the symbol, and may quote the code; it never names a line
or a range of lines: `resolveLanguage` in `pkg/convert/bpmn/language.go`, not
`language.go:59-84`. The next refactoring makes a line number wrong, and it still looks
exact.

Two references are allowed, because their target does not move: a line of
`docs/bpmn-spec/`, whose tables often have no section number, and, in an implementation
summary, a path at a commit, `git show <sha>:path`.

Documents written before this rule keep their line numbers. Correct one only when that
passage is edited for another reason.

## 7. A case that the document leaves open

When a document has two readings or is silent on a case, it is amended and approved
first, and the code follows. A choice that exists only in code is not offered for
approval.

An SRD or a FIX decides only within the implementation: error texts, the order of
checks, the shape of an internal API. Meaning that a user of the library sees, or that
several packages share, belongs to the ADR or the SAD.

## 8. Translations

- English is the base language: a text is written, reviewed and approved in it.
- Of the design documents only a SAD and an ADR have a translation, in
  `docs/design/ru/`, named `….ru.md`. The site puts it into the group "Russian" by
  itself. An SRD and a FIX never have one.
- A translation is complete: nothing is left out or summed up.
- It is made once, when the status of the document becomes `Accepted`, before the PR.
  Until then it stays at its previous version, also when the text of the Draft is
  approved.
- Its links out of the directory need one more `../`.
- No tool compares the two languages: the check of a translation compares the structure
  too, headings, tables, lists, links and code.
