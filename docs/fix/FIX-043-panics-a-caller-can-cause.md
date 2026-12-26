# FIX-043 «An empty list, a nil element or a nil option stops the host application»

**Type:** FIX (one-shot bug-fix; not rewritten after landing).
**Status:** Draft.
**Date:** 2026-12-26.
**Author:** Ruslan Gabitov.
**Branch:** `fix/caller-panics`.
**Paired doc:** supersedes FIX-028 (Accepted) §3 for `diffCollections` only.
**Upstream:** ADR-034 v.1 §2.2 (the typed twins), raised to v.2 here; ADR-011
v.10 §2.9.4 and §5 (commit-diff; "surface data-flow failures as incidents, not
panics"), raised to v.11 here; ADR-002 v.2 §4.4 (functional options), raised to
v.3 here; ADR-010 v.2 §2.2 (every plane operation is atomic).
**Issue:** #400.

**Grounded in (internal artifacts):**
- `CLAUDE.md`, section *Panics*: library code panics only in a `Must…`
  constructor or in a guard for a state that only a defect of the engine can
  produce; "whatever a caller can cause is returned as an error".
- `pkg/model/data/values/array.go`, `array_t.go`, `variable.go`;
  `pkg/model/data/adapters/slicecollection.go`; `pkg/model/data/diff.go`.
- `internal/scope/scope.go` — `Scope.Commit`, `batchNames`.
- `pkg/model/flow/node.go`, `element.go`, `container.go`;
  `pkg/model/process/process.go`; `pkg/model/activities/user_task.go`.
- `pkg/model/options/option.go` and every constructor that applies options.

---

## §1 Symptoms

Every symptom below was reproduced by a throwaway test on `15e0edc4`. Nothing
on the execution path of an instance recovers a panic (`recover()` exists only
in `pkg/thresher/producer.go`, `pkg/thresher/observer.go` and
`pkg/auth/authtest/conformance.go`), so each panic ends the whole host process,
with every other instance in it.

### §1.1 An empty list in a condition

A process holds the property `orders`, an empty `values.NewArray[string]()`, and
an exclusive gateway with the `gobpm:lite` condition `orders == "x"`. Running it
stops the program:

```
panic: collection is empty
```

The stack is `Array.Get` ← `lite.(*evaluator).readRef` ← … ←
`gateways.(*Gateway).checkCondition` ← `ExclusiveGateway.Exec` ←
`track.executeNodeCore`. The same panic follows from calling `Get`, `GetT` or
`GetP` on an empty `values.Array` directly, which is the case #400 reports, and
from `Get` on an empty slice of a wrapped native struct.

An empty list is not fatal on every path: a process whose Service Task returns
one completes, because that output reaches the scope without a `Get`.

### §1.2 A slice the host has shortened

`adapters.Wrap` gives a live view, so the host may shorten the slice while the
view's cursor stands past the new end. The next `Get` stops the program:

```
panic: reflect: slice index out of range
```

### §1.3 A nil element of a committed struct

A struct with a field `[]*item{nil}` is committed twice. The first commit
succeeds. The second panics in `diffCollections`, inside `Scope.Commit`, with
"element 0 is a nil *item".

### §1.4 A nil value refused by a panic

`Array[any].SetAt`, `Array[any].Add` and `Variable[any].Update` given `nil`,
`Array[fmt.Stringer].Add(5)`, and `Type()` of an `Array[any]` or of a
`Variable[any]` holding `nil` all dereference a nil `reflect.Type`. The engine
itself collects Multi-Instance results in a `values.NewArray[any]`.

### §1.5 A nil option

A nil option panics in both of its forms:

- **an untyped nil**, `NewStartEvent("s", nil)`: a nil `reflect.Type` is
  dereferenced. Reproduced in `NewBaseElement`, `NewBaseNode`, `NewStartEvent`,
  `NewEndEvent`, `NewExclusiveGateway`, `process.New`, `NewItemDefinition`,
  `NewUserTask`;
- **a typed nil**, `var o data.PropertyOption; process.New("p", o)`: a nil
  function is called. An option variable that is set only under a condition
  produces it. Reproduced in `NewBaseElement` and `process.New`.

Constructors with their own option type have only the second form: reproduced in
`thresher.New`, `membroker.New`, `memrepo.New`, `memmetrics.New`,
`memstore.New`, `gofunc.New`, `gateways.NewTriple`.

### §1.6 A base type used as an element

`flow.BaseNode` and `flow.BaseElement` are exported and have public
constructors. `BaseNode.Node`, `BaseNode.NodeType`, `BaseNode.Clone` and
`BaseElement.EType` panic. `Process.Add` panics on a `*flow.BaseElement` and
**accepts** a `*flow.BaseNode`, whose panic then waits for the first caller that
asks for its type. `Process.addNode` also stores a node before it binds it, so a
node that belongs to another container is refused and yet stays in the process.
`UserTask{}.Outputs()` panics too.

## §2 Root Cause Analysis

### §2.1 The contract itself prescribes the panic

`data.Value` documents `Get`: "if collection is empty then panic will be fired".
`Array.Get`, `GetT`, `GetP` and `sliceCollection.Get` implement that sentence. It
predates the *Panics* rule and contradicts it: whether a list is empty is decided
by the data of a process.

The engine relies on `Get` without asking whether the value is a list, in about
fifty places. Guarding each of them would leave the next one unguarded.

`sliceCollection.Get` and `Update` compare the cursor only with `-1`, never with
the live length, although `checkIndex` in the same file does so for `GetAt`.

### §2.2 `diffCollections` calls an ordinary element impossible

FIX-028 made the walk panic on a `GetAt` error, on the ground that `i` is within
`[0, Count())`, so only a violated contract can fail. That held for `Array`.
`sliceCollection.elemView` returns an `EmptyNotAllowed` error for a nil pointer
element at a valid index, and `data.Collection` is an interface that a host
implements.

### §2.3 The type name is asked of the value instead of the type

`checkValue` builds its message with `reflect.TypeOf(v).String()`, where `v` is
the zero `T` after a failed assertion. For an interface `T` that zero is nil, and
so is `TypeOf`. `value == nil` alone would not be enough: `Array[fmt.Stringer]`
refuses the non-nil `5` with the same nil `v`. The option switches do the same
with the option they refuse.

### §2.4 Nothing defines what a nil option means

`options.Option` is a marker interface and each constructor writes its own loop.
Five loops check for nil (`start_options.go`, `result_strategy.go`,
`WithTransaction`, `NewIAE`, `dtable.New`); `NewIAE` catches only the untyped
form. The others do not check.

### §2.5 Tests held the panics in place

`TestBaseNodeGenericPanics`, `TestBaseElementETypePanics`, `clone_test.go`,
`TestDiffCollectionsFailFastOnBrokenGetAt` and a case in
`slicecollection_test.go` assert these panics. `TestNoMustCallsInLibrary` looks
only for calls of `Must…`; nothing looks for `errs.Panic` itself.

## §3 Solution

### §3.1 Alternatives considered

| Question | Alternative | Decision and reason |
|---|---|---|
| `Get` of an empty list | A. `Get` returns `nil`; the typed twins `GetT` and `GetP` return an error | ✅ chosen by the owner. `Value` keeps its signature, and a typed zero could not be told from a stored zero |
| | B. `Get(ctx) (any, error)` | ❌ breaks every implementation of `Value`, and about 130 library and 380 test call sites, for a case that `nil` expresses |
| | C. `nil` or a zero value everywhere, `GetT` included | ❌ `GetT` of an empty `Array[int]` would return 0, a silent wrong value |
| | D. Keep the panic, guard each engine caller | ❌ leaves the public API of #400 as it is; see also §2.1 |
| Text of a type name | A. An explicit nil check, then `reflect.TypeFor[T]()` or `TypeOf` | ✅ chosen by the owner: the check is visible to the reader |
| | B. The `%T` verb | ❌ the same reflection, with the nil check hidden inside `fmt` |
| Diff failure | A. `DiffValues` returns an error and `Commit` applies nothing | ✅ keeps FIX-028's aim, that a failure is never read as an absent element, and ADR-010's atomic commit |
| | B. Read the failed element as absent | ❌ the silent misreading that FIX-028 removed |
| Nil option | A. Refuse it with an error | ✅ a forgotten option must not vanish; five loops already do so |
| | B. Ignore it | ❌ silent, except where the constructor has no error to return (§3.2.12) |
| How to see a typed nil | A. `IsNil() bool` joins the `options.Option` interface | ✅ the compiler asks it of every type that satisfies `options.Option`, those added later included; no reflection. That a constructor calls the check at all is what T-16 watches |
| | B. One helper with `reflect.Value.IsNil` | ❌ shorter, but the owner wants no reflection where the compiler can do the work, and a kind of option it does not foresee is noticed only when it panics |
| | C. `o == nil` in every `case` | ❌ for `options.Option`: a check in every branch of every switch. ✅ for a constructor with its own option type, which has one loop and one type |

### §3.2 Changes by file

"Refused" below always means a returned error of the package's class.

#### §3.2.1 `pkg/model/data/value.go` — the contract

- `Value.Get`: "for a collection, the element at the cursor; `nil` when the
  cursor addresses no element, as in an empty collection". It never panics.
- `Value.Update`: on a collection whose cursor addresses no element it returns
  an error, which every implementation already does for an empty one.
- `Collection.GetAt`: an `errs.EmptyNotAllowed` error means "the index is valid
  and the element is nil"; any other error means that the read failed (§3.2.6).
  `EmptyCollectionError` is a class of its own, not a kind of `EmptyNotAllowed`.
  An implementation that returns `EmptyNotAllowed` for another reason has that
  element read as absent. This limit is stated in the comment and in the guide on
  custom values.

#### §3.2.2 `pkg/model/data/values/array.go`

- `Get` returns `nil` when the array is empty.
- `checkValue` refuses `nil` first ("a nil value isn't allowed"), and names the
  wanted type by `reflect.TypeFor[T]()`. Both errors are `TypeCastingError`.
  `nil` stays refused for every `T`, an interface included. For an interface `T`
  this differs from the typed twins (§3.2.4) on purpose: an untyped nil does not
  show that the caller meant a value, and a caller who does mean nil has the twin.
- `Map.Update` and `Map.SetEntry` share `checkValue` and are repaired with it.
  `Map.Type` already uses `TypeFor`, and `Record` refuses a nil field itself.
- `Type` uses `reflect.TypeFor[T]().Name()`. For a non-interface `T` the result
  does not change; for `any` it is the empty name of an unnamed type, as it
  already is for `[]int`.

#### §3.2.3 `pkg/model/data/values/array_t.go`

```go
func (a *Array[T]) GetT() (T, error)
func (a *Array[T]) GetP() (*T, error)
```

Both return an `EmptyCollectionError` when the array is empty, as `GetAtT` does;
`GetP` then returns a nil pointer. **This breaks source compatibility.** No
library code and no example calls either; only `values_test.go` does.

`InsertT` accepts what `Insert` accepts, the end position and an empty array
included, and seats the cursor of an array that was empty. Both use one shared
core, as `SetAt` and `SetAtT` do.

#### §3.2.4 `pkg/model/data/values/variable.go`

`Type` returns `"nil"`, the word `scalarLeaf.Type` uses, when the stored value
converted to `any` equals `nil`. Only an interface `T` can produce that: a nil
`*item` has a type, stored directly or inside an `any`. Otherwise it returns the
dynamic type name, as today, which is empty for an unnamed type such as `*item`. `Update` shares
`checkValue` with `Array`, so it refuses an untyped `nil`, and it loses its
comment about a panic.

`Type` read the value without the lock that `Get` and `Update` take, a data race
with a concurrent `Update`. It now takes the lock.

The typed methods do not change and do not check: `NewVariable[any](nil)`,
`UpdateT(nil)` and a write through the pointer of `GetP` store a nil, as `AddT`
and `SetAtT` do in an `Array[any]`, because there nil is a legal `T`. `GetP`
itself always returns a non-nil pointer.

#### §3.2.5 `pkg/model/data/adapters/slicecollection.go`

The cursor is checked against the live length with `checkIndex`:

| State | `Get` | `Update` |
|---|---|---|
| cursor on an element | the element | replaces it |
| empty slice, whatever the cursor | `nil` | `EmptyCollectionError` |
| the host shortened the slice below the cursor | `nil` | `OutOfRangeError` |
| the host filled a slice that was empty (cursor −1) | `nil` | `OutOfRangeError` |

`Rewind` looks at the live length too, so it seats the cursor in the last two
rows; `GoTo` and `Next` already do. `frozenCollection` delegates and needs no
change of its own.

#### §3.2.6 `pkg/model/data/diff.go`

```go
func DiffValues(root string, oldV, newV Value) ([]Change, error)
```

`diffCollections` calls `GetAt(i)` on a side only while `i` is below the `Count()`
of that side; past it the side has no element, as today. For the calls it makes:

- `GetAt` succeeds: as today.
- `GetAt` fails with `EmptyNotAllowed`: the element is absent, as `fieldOrNil`
  and `entryOrNil` already treat a nil field or entry. A nil that becomes an item
  is `Value_Added`, an item that becomes nil is `Value_Deleted`, nil against nil
  is no change. **Known limit:** appending a nil element changes the length and
  yields no `Change`, as a field that stays nil does.
- `GetAt` fails otherwise: the walk stops and returns no changes and an
  `OperationFailed` error that wraps the cause and names the full path of the
  element from `root` (`order.items[2]`).

#### §3.2.7 `internal/scope/scope.go` — `Commit`

`Commit` computes the diff of the whole batch before it stores anything. On an
error it returns no changes and leaves the scope as it was.

`batchNames` allows a name to occur twice in one batch. The prior value of the
second occurrence is then the first occurrence, not the stored datum, so the
reported changes stay the same as today.

#### §3.2.8 Engine callers of `Get`

Each caller was read for the outcome of `nil`. A caller is changed where it would
turn `nil` into something that looks like a real value. It stays where `nil`
leads to its own error, or to the answer it already gives when there is no value:

| Caller | Outcome of `nil` | Change |
|---|---|---|
| `track.iterationKey` | `fmt.Sprint` yields the key `"<nil>"`, so iterations with no key would correlate with each other | **refused**, naming the node |
| `ItemDefinition.String` | prints `<nil>` | none |
| `msgflow.DeriveKey` | "no key", already handled | none |
| `lite` `readRef` | a nil operand: `==` is false, an ordering is a classified error | none |
| boolean, integer and string results (`gateways`, `std_loop.go`, `mi.go`, `activation.go`, `conditional.go`, timers) | the type assertion fails and the caller's own error follows | none |
| `data.As`, `coerce` | a type error | none |
| copies written as `Update(ctx, x.Get(ctx))` (`dataflow`, `task.updateOutputs`, `bindDeclared`, `service.BindInput`, `messageOperation.produceOutput`, `gooper`, the catch event) | `Update(nil)` is a type error; the instance faults instead of the program | none here, see *Not covered* |
| Multi-Instance results (`mi.go`, `activity_exec.go`, `result_assembly.go`) | `SetAt(nil)` is a type error; the instance faults instead of the program | none here, see *Not covered* |
| `msgflow.Send`, `msgflow.SendResolved` | the message is published with a nil payload, the form they already use for a message without data | none here, see *Not covered* |
| `hinteraction.Identifiers` | no identifiers, the answer for an empty string too; the role authorizes nobody | none |
| the ad-hoc expression router, `lua` | a classified error; `LNil` | none |
| `checkpoint` codec | lists are encoded by `GetAll`; a nil scalar has its own kind | none |

**Not covered.** The three rows that refer here take a whole datum with `Get`,
which for a list is only the element at the cursor. `Update(ctx, x.Get(ctx))`
copies `[1 2 3]` into `[0]` as `[1]`, without an error; a message and a
Multi-Instance result lose the rest of a list in the same way. An empty list must
travel empty, and after this document it is an error or a nil payload. That is a
different cause, a wrong copy. FIX-044 repairs it in this branch, and the branch
is not merged without it. Tests of this document assert only that the program
survives.

#### §3.2.9 `adapters/dtable/condition.go`

`compare` names both operand types through a helper that answers `"nil"` for
nil, so an ordering condition over an empty list is the existing "operands
aren't comparable" error. `Eq` and `In` compare with `reflect.DeepEqual`, which
accepts nil: they match only a condition that asks for nil. `IfPresent` does not
turn the error into a no-match: the datum exists.

#### §3.2.10 `pkg/model/flow` and its containers

| Method | Returns |
|---|---|
| `BaseNode.Node` | `nil` |
| `BaseNode.NodeType` | `InvalidNodeType` |
| `BaseNode.Clone` | `nil` and an `InvalidObject` error |
| `BaseElement.EType` | `InvalidElement` |

`Process.Add` and `ElementsContainer.AddElement` (which `SubProcess.Add` uses)
refuse a node whose `NodeType().Validate()` fails, before anything is stored or
bound. `Process.addNode` binds first and stores afterwards, as
`ElementsContainer.addNode` does, so a refused node leaves nothing behind. A bare
`BaseElement` meets their existing "invalid flow element type" error. No signature
changes. So the nil `Node()` never reaches the engine from a container.

#### §3.2.11 `pkg/model/activities/user_task.go`

`Outputs` returns `nil` when the task has no output resource, that is, for a
`UserTask{}` built without the constructor. The engine calls it only in
`UserTask.ValidateOutputs`, which ranges over the result; a renderer of the host
that reads it through `interactor.HumanTask` gets an empty list.

#### §3.2.12 Options

- `pkg/model/options/option.go`: `Option` gains `IsNil() bool`, and
  `CheckNil(fn string, opts ...Option) error` refuses the first option that is
  nil in either form, naming `fn` and the position. It tests `o == nil` before it
  calls `o.IsNil()`, because a method call on a nil interface panics.
- Every option type of `pkg/model` implements `IsNil` as `return o == nil`.
- Every constructor that applies `...options.Option` calls `CheckNil` first. The
  `default` branches keep `reflect.TypeOf`, whose argument is then never nil.
- Constructors with their own option type and an error result check `o == nil` in
  the loop: `thresher.New`, `RegisterProcess`, `gofunc.New`, `NewTriple`,
  `NewStandardLoop`, `NewMultiInstance`, `NewParameter`, `gooper.New`, and in the
  adapters `sqlite.New`, `postgres.New`.
- `membroker.New`, `memrepo.New`, `memmetrics.New` and `memstore.New` have no
  error to return, so they skip a nil option and their comments say so. `errs.New`
  already behaves so. The unexported options of `internal/instance` come only
  from the engine and stay.
- `data.MustProperty` accepts options and drops them without a word. It now
  forwards them to `NewProperty`, which applies them.

#### §3.2.13 Guards that stay

`task.getParams`, `scope.New`, `defaultExprRegistry` and `emptyScriptRegistry`
in `internal/enginert`, the factory in `adapters.Register`, and
`EventWaiterState.String` guard states that only an engine defect can produce.
Their code does not change; `EventWaiterState.String` gains the comment that says
why its state is unreachable, the others have theirs.

#### §3.2.14 Documents

- ADR-002 v.3 §4.4: a nil option is an error in every constructor that takes
  options; one without an error result skips it.
- ADR-034 v.2 §2.2: a typed twin reports an absent value as an error where the
  untyped method returns `nil`.
- ADR-011 v.11 §2.9.4: a diff may fail, and the commit then applies nothing; a
  nil element counts as absent.
- `docs/guides/data/value-model.md`, `structural.md`, `native-structs.md` and
  `docs/guides/extending/value-type.md` follow §3.2.1, §3.2.3 and §3.2.6.
- `CHANGELOG.md`: *Changed* names the incompatible `Array.GetT`, `Array.GetP`,
  `DiffValues` and `options.Option`, and the wider `Array.InsertT`; *Fixed* names
  the panics.
- `CLAUDE.md`, *Panics*: names the test of §5.

## §4 Verification

### §4.1 Regression tests

Each test fails on the code before the change, except T-9, which pins what
§3.2.7 must not alter.

| # | Test | Asserts | For |
|---|---|---|---|
| T-1 | `TestArrayEmptyReads` | `Get` is `nil`; `GetT`, `GetP`, `Update`, `UpdateT` give `EmptyCollectionError`; also after `Clear` and after the last `Delete` | §3.2.2, §3.2.3 |
| T-2 | `TestArrayInsertTMatchesInsert` | the same outcome for index −1, 0, middle, `len`, `len+1`, on an empty and a filled array, cursor included | §3.2.3 |
| T-3 | `TestCheckValueRefusals` | nil and a wrong type, for `T` = `int`, `any`, `fmt.Stringer`, through `Add`, `SetAt`, `Insert`, `Update` and `Map.SetEntry`; the message names `T` | §3.2.2 |
| T-4 | `TestTypeOfInterfaceValues` | `Array[any].Type`, `Variable[any]` holding nil, 5 and a nil pointer | §3.2.2, §3.2.4 |
| T-21 | `TestVariableTypeIsLocked` | `Type` beside a concurrent `Update` is clean under `-race` | §3.2.4 |
| T-5 | `TestSliceCollectionStaleCursor` | every row of the table of §3.2.5, `Rewind` after it, and the frozen view; replaces the panic assertion in `slicecollection_test.go` | §3.2.5 |
| T-6 | `TestDiffNilElement` | nil→item, item→nil, nil→nil, an appended nil | §3.2.6 |
| T-7 | `TestDiffCollectionsReturnsBrokenGetAt` | replaces the FIX-028 test: old side, new side and a nested list; the error names the path, no changes are returned | §3.2.6 |
| T-8 | `TestCommitDiffFailureAppliesNothing` | the second of three data fails; none is stored and the prior values stay | §3.2.7 |
| T-9 | `TestCommitRepeatedName` | a name twice in a batch gives the changes it gives today | §3.2.7 |
| T-10 | `TestIterationKeyRefusesNil` | an error that names the node; no key is registered | §3.2.8 |
| T-11 | `TestItemDefinitionStringEmptyList` | prints `<nil>` | §3.2.8 |
| T-12 | `TestCompareNilOperands` | nil left, right and both; `IfPresent` keeps the error | §3.2.9 |
| T-13 | `TestBaseTypesReportInvalid` | replaces the two tests that assert panics, and the case in `clone_test.go` | §3.2.10 |
| T-14 | `TestAddRefusesBaseTypes` | `Process.Add` and `SubProcess.Add` refuse both base types, and a node bound elsewhere, and keep nothing | §3.2.10 |
| T-15 | `TestUserTaskZeroOutputs` | `nil` | §3.2.11 |
| T-16 | `TestNilOptionNeverPanics` | an entry for every function and method that §5 collects, with an untyped (where the type allows it) and a typed nil: refused, or ignored by `membroker.New`, `memrepo.New`, `memmetrics.New` and `memstore.New` | §3.2.12 |
| T-20 | `TestMustPropertyAppliesOptions` | the id given by `foundation.WithID` is the id of the property | §3.2.12 |

### §4.2 End to end, through `pkg/thresher`

| # | Test | Asserts |
|---|---|---|
| T-17 | `TestEmptyListInCondition` | the process of §1.1 takes its default flow and completes |
| T-18 | `TestRecommitNilElement` | the struct of §1.3 is committed twice and the instance completes |
| T-19 | `TestEmptyListThroughAssociation` | a Service Task's output association copies an empty `values.NewArray[string]()` into a Data Object. Whatever the first instance ends with, the program survives, and a second instance of another process, started afterwards, completes |

### §4.3 Gate

`go test -race` for the touched packages, then the full `make ci`, judged by
`.ci/last-run.json`. Every touched function is covered by at least 80 %, the
changed lines by at least 95 %.

## §5 Prevention

Two tests in `internal/lintcfg` read the source by `go/ast`, without the test
files and the generated mocks:

- `TestPanicsAreSanctioned` walks `pkg`, `internal`, `adapters` and `runtime` and
  finds every call of `errs.Panic` and of the built-in `panic` outside a function
  named `Must…`. Each must be in a list of exceptions that names the function and
  the reason: the six guards of §3.2.13, and `errs.Panic` itself.
- `TestOptionConstructorsAreListed` walks `pkg` and collects every exported
  function and method with a variadic parameter of an option type, except the
  `Must…` twins and `errs.New`. Each must have an entry in the table of T-16,
  which is in the same package and calls the constructors.

In both, an entry that no longer matches anything fails too. `adapters/*` are
separate modules, so `sqlite` and `postgres` carry their own case of T-16;
`dtable` already refuses a nil option.

**What they do not see:** a panic of the Go runtime, such as a nil dereference
or an index out of range. This document closes the ones of §1 and does not claim
that there are no others.

## §6 Regressions and side effects

### §6.1 What may rely on the old behaviour

- **Hosts that call `Array.GetT`, `Array.GetP` or `DiffValues`** no longer
  compile; the changelog names the replacement.
- **Hosts that rely on `Array.InsertT` refusing** the end position or an empty
  array now get the value inserted; the changelog names it.
- **Hosts that implement `options.Option`** need `IsNil`. Every constructor
  refuses an option type it does not know, so such a type had no use.
- **Hosts that implement `data.Collection`** and panic in `Get` compile and still
  panic; the guide on custom values states the new contract.
- **Hosts that call `Variable.Type` while they hold the variable's `Lock`** now
  block, as they already do with `Get`. No caller in the repository does so.
- **A condition over an empty list** now evaluates. `orders == "x"` is false and
  the gateway goes on, where the program used to stop.

### §6.2 Rollback

Reverting the commits is enough. No stored format changes.

## §7 Related

- FIX-044, in this branch: copying a whole list (§3.2.8, *Not covered*).
- FIX-028: its panic in `diffCollections` becomes an error. Its other half,
  `task.getParams`, stays.
- FIX-026: no `Must…` calls in library code; the test of §5 completes that ban.
- FIX-010: a nil result of a `goexpr` function is an error; the same reasoning.

## §8 Implementation summary

> ⚠️ TODO: filled after landing.

## §9 Open questions

None.
