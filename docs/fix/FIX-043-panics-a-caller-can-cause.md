# FIX-043 «Data or a nil from the caller stops the host application or is lost»

**Type:** FIX (one-shot bug-fix; not rewritten after landing).
**Status:** Accepted.
**Date:** 2026-12-26.
**Author:** Ruslan Gabitov.
**Branch:** `fix/caller-panics`.
**Paired doc:** supersedes FIX-028 (Accepted) §3 for `diffCollections`, and the
shallow clone of SRD-045 (Accepted) §4.4.
**Upstream:** ADR-011 v.11 §2.9.1, §2.9.4, §2.9.8 (a value does not contain itself,
a clone shares nothing, a diff can fail, a list is whole); ADR-034 v.2 §2.2 (the
typed twins of a list); ADR-002 v.3 §4.4 (a nil option); ADR-010 v.2 §2.2 (every
plane operation is atomic). The first three are raised to these versions here.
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

Every symptom below was reproduced by a throwaway test on this branch. Nothing
on the execution path of an instance recovers a panic (`recover()` exists only
in `pkg/thresher/producer.go`, `pkg/thresher/observer.go` and
`pkg/auth/authtest/conformance.go`), so each panic ends the whole host process,
with every other instance in it.

### §1.1 An empty list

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

### §1.7 A copied list loses its elements

`Update(ctx, x.Get(ctx))`, the way the engine copies data in eleven places, copies
`[1 2 3]` into `[0]` as `[1]`, without an error. A message payload and the result of
an iteration are taken with the same `Get` and lose the rest of a list too.

### §1.8 A clone shares data with its original

A value is cloned, the clone is changed, and the original is read:

| Changed in the clone | Original |
|---|---|
| a record held by a `values.Array` or a `values.Map` | **changed** |
| a wrapped struct: `Cust *Customer`, `Items []*Item`, `M map[string]string` | **changed**, and `DiffValues` reports no change |
| a wrapped struct: a nested struct, `Tags []string` | unchanged |

ADR-006 v.6 §2.7 re-evaluates a Conditional event by the changes that the diff
reports, so an unreported change is a missed event.

A `time.Time` in a wrapped struct has a neighbouring defect. It looked like a record
without fields, so `DiffValues` never reported its change, and a checkpoint stored an
empty record in its place: the time was gone after a restore, without an error.

### §1.9 A value that contains itself

| Value | Outcome |
|---|---|
| a wrapped `node` with `n.Next = n`, in `DiffValues`, in `data.Walk` or in `encodeValue` of the checkpoint codec | `fatal error: out of memory`, which no `recover` catches |
| `r.SetField(ctx, "self", r)` on a `values.Record`, then `r.Clone()` | the write is accepted, the clone waits for its own lock for ever |

### §1.10 A composite value of an iteration

The result of an iteration is stored as what `Get` returns. For a record or a map
that is a `map[string]any`, which `encodeAny` of the checkpoint codec refuses, so an
instance that waits in the middle of a Multi-Instance cannot be stored.
`bindIteration` puts an element of the input list into a `Variable[any]`, so an
element that is a record stops being navigable: `item.price` cannot enter it.

### §1.11 A completed human task is lost, and the process never ends

A parallel Multi-Instance over a User Task, three tasks, all three completed by
hand; every `Complete` returns no error. In about one run of five the instance stays
dehydrated for good. `TestHumanFanOutIsThreeAddressableTasks` failed 2 times out of
12 on the untouched `master`, which is how the defect was found. The log of a failing
run shows `InstanceState Dehydrated` right after the tasks are announced again, with
two completions already accepted.

### §1.12 A restored composite activity runs its body again, or never leaves memory

Two tests failed now and then on the untouched `master`, each because of a defect of
the engine:

- `TestForeignBindingSurvivesRestore`, in 1 to 2 % of the runs: a Transaction restored
  at a wait is cancelled, and then its body starts from the beginning and ends in an
  incident, "container scope … isn't open".
- `TestAReleasedHostEndsDehydratedNotFailed`, in about 7 % of the runs under load: an
  instance whose Sub-Process waits for a person is never released from memory.

### §1.13 A restored instance stops the host, or runs interrupted work again

`TestRestartRecoveryBoundaryDeadline` failed in 1 of 72 runs on the untouched
`master`. Under load on this branch the same test ended the test binary once with a
nil pointer dereference in `loopState.stopAll`. The log shows an instance restored
with two tracks: a User Task that its boundary timer had already interrupted, and
the flow that had replaced it.

## §2 Root Cause Analysis

### §2.1 A list answers for one element

`data.Value` documents `Get` as the value, and for a collection as the element at a
cursor; "if collection is empty then panic will be fired". A list is the only kind
whose `Get` returns a part. That one sentence causes §1.1 (no part to return),
§1.2 (a stale position) and §1.7 (the rest is lost). The engine calls `Get` without
asking whether the value is a list in about fifty places, and never moves a cursor.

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

### §2.5 A clone copies one level

`Array.Clone` and `Map.Clone` copy the elements as Go assigns them, so a `Value`
inside is shared. `structRecord.Clone`, `sliceCollection.Clone` and `mapValue.Clone`
follow SRD-045 §4.4, which left "pointer/map/opaque internals" shared because the
unexported ones cannot be copied. It drew the line at pointers, although a path
goes through them. Only `Record.Clone` clones what it holds.

### §2.6 No walk has a bound

`diffInto`, `walkChildren` and `encodeValue` assume a tree. Nothing keeps a value out
of itself, and a host may link its structs in a ring.

### §2.7 Two windows in which a busy activity looks idle

A completion that arrives before the decorator runs is held in
`track.pendingCompletions`. `runParallel` parks all iterations first and drains it
afterwards. `track.iterationsBusy`, which the loop asks before it releases the
instance, looks only at the queue of the decorator, so between the two steps the
activity looks idle; it is released, and the held completions go with the track. The
same is true between two completions of one batch: `takeDeliveries` empties the queue
at once, and only the one being applied counts as in flight.

Two more windows lie between a composite host and the loop. A restored host asks the
loop for its scope while the restored body already runs. If the body cancels the
Transaction first, `finalizeTransaction` closes the scope and cancels the host, but
the host's request is already on its way, and `handleScopeOpen` opens a new scope for
it. For a normal end of the body such a guard exists (`awaitAttach`); for a cancel
there was none. And a host says that it waits only after the loop has answered it: if
the body parks before that, the loop finds the host at work, keeps the instance in
memory, and no later event makes it look again.

### §2.8 A track is known before it is started and after it is interrupted

`Restore` puts all tracks into the registry, and the loop then starts them one by one.
`track.cancel` is set when a track starts. If an earlier track stops the instance or
interrupts a scope, `stopAll`, `cancelScope` and `interruptScopeSiblings` call the
`cancel` of tracks that have none yet, and the loop goes on to start them.

At the other end, the loop interrupts a track by its context, and the state of the
track changes only when its goroutine notices. `captureDocument` asks the state, so a
checkpoint written in between carries the interrupted track, without the boundary that
was already withdrawn. After a crash at that moment the task is back beside the flow
that replaced it.

What the track waits for is withdrawn even later, when its end is reported. In between
a message or a completed task is spent on a dead activity, and events the track has
sent before are applied: a fork starts a track in a closed scope, a failure opens an
incident, the end of a compensation handler starts the next one. A track that never
starts reports no end, so what it was restored with is never withdrawn. An error,
an escalation or a cancel caught on a fanned-out host closed one iteration and left the
others without a host.

### §2.9 Tests held the defects in place

`TestBaseNodeGenericPanics`, `TestBaseElementETypePanics`, `clone_test.go`,
`TestDiffCollectionsFailFastOnBrokenGetAt` and a case in
`slicecollection_test.go` assert these panics, and `TestClone` in `clone_test.go` of
the adapters asserts the shared pointer. `TestArmBoundaryRegisterFailureFaults`
emptied the registry first, because `stopAll` would have panicked on it. `TestNoMustCallsInLibrary` looks only for
calls of `Must…`; nothing looks for `errs.Panic` itself.

## §3 Solution

### §3.1 Alternatives considered

| Question | Alternative | Decision and reason |
|---|---|---|
| `Get` of a list | A. The whole list; the cursor is removed | ✅ chosen by the owner. It answers for an empty list and repairs the copies of §1.7 at once |
| | B. Keep the cursor; `nil` for an empty list | ❌ removes the panic and leaves every copy wrong; `nil` could not be told from a missing value |
| | C. `Get(ctx) (any, error)` | ❌ breaks every implementation of `Value` and about 500 call sites, and still returns one element |
| | D. Keep the panic, guard each engine caller | ❌ leaves the public API of #400 as it is; the next caller is unguarded |
| A list of another element type | A. Refused with an error | ✅ chosen by the owner: a conversion needs `reflect` and hides a modelling mistake |
| | B. Converted element by element | ❌ see A |
| A shared pointer in a clone | A. Copy all that a path can reach | ✅ chosen by the owner: otherwise Conditional events are missed without a word |
| | B. Document it as a limit | ❌ cheaper, but the failure stays silent |
| A ring | A. Dynamic values refuse the write; walks over host objects stop at a nesting depth of 1000 | ✅ a view of a host object is created anew on every read, so it has no identity to compare, and a host may implement `Record` itself. A depth covers all of them. Price: a chain of more than 1000 links is refused too |
| | B. Remember the visited objects | ❌ exact for the adapters, blind for a `Record` that a host implements |
| Result of an iteration | A. Its clone, as a `Value` | ✅ chosen by the owner: navigable, and the checkpoint can store it |
| | B. Teach the codec plain Go maps and slices | ❌ needs `reflect`, and a path still cannot enter the result |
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

- `Value.Get` and `Value.Update` speak of the whole value for every kind, as
  ADR-011 v.11 §2.9.8 says. The sentences on the current element and on the panic go.
- `Collection` loses `Rewind`, `GoTo`, `Next` and `Index`; the type `StepDirection`
  and its constants go. `Count`, `GetAll`, `GetKeys`, `Clear`, `Add`, `GetAt`,
  `SetAt`, `Insert` and `Delete` stay.
- `Value.Clone`: the clone shares nothing that a path can reach. The one exception,
  a registered type whose view does not give the Go type back, is in §3.2.5.
- `Collection.GetAt`: an `errs.EmptyNotAllowed` error means "the index is valid
  and the element is nil"; an `OutOfRangeError` or an `EmptyCollectionError` means that
  there is no such element; any other error means that the read failed (§3.2.6).
  An implementation that returns `EmptyNotAllowed` for another reason has that
  element read as absent. The comment and the guide on custom values say so.
- New `CopyValue(ctx, dst, src Value) error`, the one way to copy data: it updates
  `dst` with the `Get` of a clone of `src`. The clone is needed because `Get` of a
  wrapped struct returns the struct with its pointers. A nil `dst` or `src` is an
  error.
- New `MaxDepth = 1000`: a value nested deeper is refused by every walk, because it
  cannot be told from one that contains itself. `CheckDepth(path, depth)` is the
  check, for walks in other packages.
- New predicates, so that every walk decides alike: `IsNil`, with the interface
  `Nillable` that the types of `values` implement, says whether a `Value` is a nil
  pointer, and looks by reflection only at a host type that is not `Nillable`;
  `IsAbsent` says whether an error of `GetAt`, `Field` or `Entry` means "no such
  part"; `IsComposite` tells a record, a list and a map from a scalar. A record
  without a field whose `Get` is not a `map[string]any` is a scalar
  (ADR-011 v.11 §2.9.1): it is a host struct such as `time.Time`.

#### §3.2.2 `pkg/model/data/values` — the list and the map

- `Array[T].Get` returns a new `[]T`, `Update` accepts a `[]T` or a `[]any` whose
  elements all are `T`. The dynamic type must be exactly one of the two: a value of a
  named slice type is refused, and the host converts it. Every element is checked
  before the first is stored.
- An element that is a `Value` is cloned in `Get`, `Update` and `Clone` of `Array`,
  and in the same three methods of `Map`. `GetAt`, `GetAll` and `Entry` return the
  held value itself, because the engine writes through it (`SetPath`).
- `GetT` returns `[]T`, `UpdateT` takes `[]T`. `GetP`, `GoToT`, `IndexT` and
  `GetAllT` go; `GetT` replaces the last. `InsertT` accepts what `Insert` accepts,
  the end position and an empty array included; both use one core.
- An index outside an empty array is an `EmptyCollectionError`, as today.
- `checkValue` refuses `nil` first and names the wanted type by
  `reflect.TypeFor[T]()`; both errors are `TypeCastingError`. `Add`, `SetAt`,
  `Insert`, `Map.SetEntry` and `Update(nil)` refuse `nil` for every `T`. Only a nil
  element of a `[]any` given to a list of an interface type is stored: it is a gap,
  such as the slot of a cancelled iteration. It counts in `Count`, and `GetAt`
  returns it as nil without an error.
- `Type` uses `reflect.TypeFor[T]().Name()`. For an unnamed `T`, `any` included,
  that is the empty string, as today.

#### §3.2.3 A dynamic value refuses to contain itself

`Record.SetField`, `Record.Update`, and every method of `Array` and
`Map` that stores a value, their typed twins included, refuse a value that is the
receiver or holds it at any depth, with an `InvalidParameter` error. The check walks
the stored value only if it is composite, before the receiver is locked, and stops
at `MaxDepth`. A constructor needs no check: nothing holds the new value yet.
`Record.Update` writes its fields without holding its own lock: a list that receives
the record inside a raw slice reads the record for its own check. All names are checked
first; a concurrent `Get` may see a part of the fields new.

**Known limits.** Two concurrent writes that put `a` into `b` and `b` into `a` can
both pass. One lock for all values would close this, but unrelated instances would
wait for each other, and a host that holds the `Lock` of a value could block them. A
raw Go map that contains itself is one scalar in a `Variable`, and Go's own `fmt`
does not end on it; Lua refuses it by its depth (§3.2.8), the error texts of the data
layer name types and not values, and it is no correlation key, but
`ItemDefinition.String` prints it. A host that assigns a dynamic record to a field of its own struct, which
that record holds, closes a ring past the check; `Clone` of it then does not return.
A wrapped struct that points back to itself, such as a child with a pointer to its
parent, can't be checked to its end and is refused.

#### §3.2.4 `pkg/model/data/values/variable.go`

`Type` returns `"nil"`, the word `scalarLeaf.Type` uses, when the stored value
converted to `any` equals `nil`. Only an interface `T` can produce that: a nil
`*item` has a type, stored directly or inside an `any`. Otherwise it returns the
dynamic type name, as today, which is empty for an unnamed type such as `*item`.
`Update` shares `checkValue` with `Array`, so it refuses an untyped `nil`, and it
loses its comment about a panic.

`Type` read the value without the lock that `Get` and `Update` take, a data race
with a concurrent `Update`. It now takes the lock.

The typed methods do not change and do not check: `NewVariable[any](nil)`,
`UpdateT(nil)` and a write through the pointer of `GetP` store a nil, as `AddT`
and `SetAtT` do in an `Array[any]`, because there nil is a legal `T`. `GetP`
itself always returns a non-nil pointer.

**Known limit.** A `Value` stored inside a `Variable[any]` is copied as Go assigns
it, so the clone of the variable holds the same one. No path enters a `Variable`, so
this keeps the promise of §3.2.1, but a host that takes the inner value out with
`Get` shares it. A clone here would need the check of §3.2.3 for a `Variable` too.

#### §3.2.5 `pkg/model/data/adapters`

- `sliceCollection` loses the cursor. `Get` returns a new slice of the element type,
  empty for a nil slice, and unnamed even if the field has a named slice type, so
  that `Array[T].Update` accepts it. `Update` writes the host's field under the rule
  of `Array.Update`.
- `Clone` of `structRecord`, `sliceCollection` and `mapValue` uses one function that
  copies by the kinds of `classifyType`: a struct by value and then its navigable
  fields, a non-nil pointer to a new object, a slice and a string-keyed map to new
  ones, a held `Value` by its `Clone`. It remembers the pointers, slices and maps it
  has copied, so a ring stays a ring and a shared object stays shared in the clone.
  An element of `[]any` or `map[string]any` that is a `Value` is cloned, because a
  path enters it. An opaque leaf is copied as Go assigns it, an unexported field with its struct.
  A pointer to a struct without navigable fields, such as `*sync.Mutex` or
  `*sql.DB`, is a handle: no path enters it, and the clone keeps the pointer. Since the
  clones share its target, `Update` of its view is refused; the field with the pointer
  can be set. `*time.Time` is data and is copied.
- A `Value` that is written into a wrapped struct is cloned first, before the lock of
  the struct is taken: it may be a view into this struct, with the same lock.
  `values.SetPath` therefore reads a parent it has created back from its container.
- A type with a `Register`ed factory is viewed by it behind a pointer too, where the
  view was an empty record. It is cloned by the `Clone` of its view, if that
  clone, or else its `Get`, is assignable to the Go type; otherwise as Go assigns it. **Known limit:**
  such a type then shares its pointers. The guide on custom values asks for a `Get`
  that returns the Go value.
  Behind a pointer such a value isn't copied at all: the clone keeps the pointer.
  A factory that returns nil is an `EmptyNotAllowed` error wherever its value is read.
- `frozenCollection` loses the four delegating methods.

**What a host notices:** the objects behind the pointers of a committed struct are
no longer the ones the host passed in.

#### §3.2.6 `pkg/model/data/diff.go`

```go
func DiffValues(root string, oldV, newV Value) ([]Change, error)
```

`diffCollections` calls `GetAt(i)` on a side only while `i` is below the `Count()`
of that side; past it the side has no element, as today. For the calls it makes:

- `GetAt` succeeds: as today.
- `GetAt` fails with `EmptyNotAllowed`: the element is absent. A nil that becomes
  an item is `Value_Added`, an item that becomes nil is `Value_Deleted`, nil against
  nil is no change. **Known limit:** appending a nil element changes the length and
  yields no `Change`, as a field that stays nil does.
- `GetAt` fails with `OutOfRangeError` or `EmptyCollectionError`: the element is
  absent. A wrapped slice is live, and the host may shorten it, under the `Lock` of
  the value, between `Count` and `GetAt`.
- `GetAt` fails otherwise: the walk stops and returns no changes and an
  `OperationFailed` error that wraps the cause and names the full path of the
  element from `root` (`order.items[2]`).

`fieldOrNil` and `entryOrNil` read every error as "absent" today. They follow the
same rule: `EmptyNotAllowed` and `ObjectNotFound` mean absent, any other error stops
the walk. A path deeper than `MaxDepth` stops it too; that error quotes the first
200 characters of the path. `data.Walk` and `encodeValue` get the same bound.

#### §3.2.7 `internal/scope/scope.go` — `Commit`

`Commit` computes the diff of the whole batch before it stores anything. On an
error it returns no changes and leaves the scope as it was.

`batchNames` allows a name to occur twice in one batch. The prior value of the
second occurrence is then the first occurrence, not the stored datum, so the
reported changes stay the same as today.

#### §3.2.8 Engine callers of `Get`

Each caller was read for what it does with a whole list and with an empty one:

| Caller | Now, for a list | Change |
|---|---|---|
| eleven copies: `event.go`, `task.updateOutputs`, `goexpr`, `service/operation.go` (2), `gooper`, `dataflow.go` (2), `expressions.go` (2), `io_contract.go` | the whole list; another element type is an error and faults the instance | `data.CopyValue` |
| `msgflow.Send`, `SendResolved` | the payload is a `[]T` | the `Get` of a clone, so that the message shares nothing with the instance |
| `track.iterationKey` | a printed list would be a key, and `nil` gives `"<nil>"`: iterations without a key would correlate with each other | **refused** for a value that `msgflow.KeyPart` refuses, naming the node |
| `msgflow.DeriveKey` | the same for a composite value; nil is "no key" already | **no key** for a value that `KeyPart` refuses: nil, a composite value, a payload that is a pointer or a raw Go map or slice. A pointer prints as its address, and a nil one as `"<nil>"` |
| `lite` `readRef` | the classified error "navigate into it or use len()", as for a record | none |
| `hinteraction.Identifiers` | all names of the list, where it took one | none |
| boolean, integer, string and time results | the type assertion fails and the caller's own error follows | none |
| `ItemDefinition.String` | prints the list | none |
| `adapters/lua` | `toLua` knows only `[]any` and `map[string]any` | maps a `Value` by its capabilities, without `reflect`; a leaf it does not know stays a loud error. Both directions stop at `MaxDepth`: a raw map or a Lua table that contains itself ended the process |
| the ad-hoc expression router, `dtable` rows | a plain Go list | none |
| `expressiontest` conformance | `!=` panics for two slices | compares with `reflect.DeepEqual` |

**Results of iterations.** One helper takes a result: the `Get` of a scalar, the
clone of a composite value. The five places that call `Get` today use it:
`captureSequentialOutput`, `iterationOutputs.take`, `iterDecorator.captureOutput`,
`resultAssembly.take`, and the composite capture in `scope_exec.go`. `seedStaging`
unwraps only scalars. `bindIteration` binds a composite element as itself, cloned,
and not inside a `Variable`.

**Known limit.** A plain Go slice or map inside a `Variable`, such as a list copied
into a `Variable[any]`, is still refused by the checkpoint with an error.

#### §3.2.9 `adapters/dtable/condition.go`

`compare` names both operand types through a helper that answers `"nil"` for
nil, so an ordering condition over a nil value is the existing "operands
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
  nil in either form, naming `fn` and the position, with an error of the package's
  own class; it refuses an empty `fn` too. It tests `o == nil` before it
  calls `o.IsNil()`, because a method call on a nil interface panics.
- Every option type of `pkg/model` implements `IsNil` as `return o == nil`; one whose
  values cannot be nil answers `false`.
- Every constructor and method that applies `...options.Option` calls `CheckNil`
  first, `lite.Cond` and the methods that build associations included. One that
  only passes its options on leaves the check to the function it calls, whose name
  the error then has. The `default` branches keep `reflect.TypeOf`, whose argument is then never nil.
- Constructors with their own option type and an error result check `o == nil` in
  the loop: `thresher.New`, `RegisterProcess`, `gofunc.New`, `NewTriple`,
  `NewStandardLoop`, `NewMultiInstance`, `NewParameter`, `gooper.New`, and in the
  adapters `sqlite.New`, `postgres.New`. Types that refused a nil option before
  keep their message. The options of `RegisterProcess` are applied in
  `pkg/thresher/register_options.go`.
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

#### §3.2.14 `internal/instance` — completions of a fan-out and composite hosts

`iterationsBusy` answers yes while the track holds a completion. `drainCompletions`
replaces `takePendingCompletions` and queues a completion before it forgets it, so at
every moment one of the two knows it. `takeDeliveries` counts the whole batch as in
flight, and `applyDelivery` reports each one when it is done with it.

`scopeExchange` puts the `Done` of the requester's context into the request, and
`handleScopeOpen` refuses a request whose sender is cancelled; the sender ends as
cancelled anyway. `scopeExec.run` emits `evWaitArmed` once it waits, the event that a
parked track already uses to make the loop look again.

The loop interrupts a track only through the new `loopState.interrupt`, which marks it
and calls its `cancel` if it has one; `stopAll` checks for a missing `cancel` too.
`spawn` doesn't start a track of a stopping instance or one that is marked. The capture
leaves out a marked track, its boundaries and its call, and a sweep doesn't name it.
If the second boundary of an activity can't be armed, the first is withdrawn when the
track ends; it used to stay registered. The refused one gives up its hold in the engine.

`interrupt` also withdraws at once the wait, the task, the job, the call and the
boundaries of the track. `settled` looks at every event before `apply`: from an
interrupted track, events that would continue its work (`continuations`) are dropped,
and its failure counts as its end. A canceled scope drops its sweep and takes no late
ledger entry, and a restored sweep of such a scope isn't resumed. `exitThrough` is the
one way in which a host ends because of its scope: all its iterations end with it.

`Instance.OpenIncidents` counts the published list of incidents. It had a counter of its
own, which was raised before the list was published, so a host could read one open
incident and an empty list. Every change of an incident is published before its fact is
reported.

#### §3.2.15 Documents

- ADR-002 v.3, ADR-011 v.11, ADR-034 v.2 and their Russian twins are already in
  this branch.
- `docs/guides/data/value-model.md`, `structural.md`, `native-structs.md` and
  `docs/guides/extending/value-type.md` follow §3.2.1 to §3.2.6,
  and `docs/guides/iteration/multi-instance.md` follows §3.2.8.
- `CHANGELOG.md`: *Changed* and *Removed* name every item of §6.1; *Fixed* names
  the symptoms of §1.
- `CLAUDE.md`, *Panics*: names the test of §5.

## §4 Verification

### §4.1 Regression tests

Each test fails on the code before the change, except T-9, which pins what
§3.2.7 must not alter.

| # | Test | Asserts | For |
|---|---|---|---|
| T-1 | `TestListIsWhole` | for `Array` and a wrapped slice: `Get` of an empty, a cleared, a nil and a filled list; the result is detached; `Update` with `[]T`, `[]any`, an empty slice; refused and unchanged for a wrong last element, `[]string` into `any`, a scalar, nil | §3.2.2, §3.2.5 |
| T-2 | `TestArrayInsertTMatchesInsert` | the same outcome for index −1, 0, middle, `len`, `len+1`, on an empty and a filled array | §3.2.2 |
| T-3 | `TestCheckValueRefusals` | nil as the whole argument and a wrong type, for `T` = `int`, `any`, `fmt.Stringer`, through `Add`, `SetAt`, `Insert`, `Update` and `Map.SetEntry`; the message names `T` | §3.2.2 |
| T-4 | `TestTypeOfInterfaceValues` | `Array[any].Type` is `""`; `Variable[any].Type` holding nil is `"nil"`, holding 5 is `"int"`, holding a nil `*item` is `""` | §3.2.2, §3.2.4 |
| T-21 | `TestVariableTypeIsLocked` | `Type` beside a concurrent `Update` is clean under `-race` | §3.2.4 |
| T-5 | `TestSliceShortenedByHost` | `Get`, `GetAt` and `Update` after the host shortened and refilled the slice; replaces the panic assertion in `slicecollection_test.go` | §3.2.5 |
| T-6 | `TestDiffNilElement` | nil→item, item→nil, nil→nil, an appended nil, an element past the end of a shortened list; nil→item for a field and a map entry | §3.2.6 |
| T-7 | `TestDiffCollectionsReturnsBrokenGetAt` | replaces the FIX-028 test: old side, new side, a nested list, a failing field and a failing entry; the error names the path, no changes are returned | §3.2.6 |
| T-8 | `TestCommitDiffFailureAppliesNothing` | the second of three data fails; none is stored and the prior values stay | §3.2.7 |
| T-9 | `TestCommitRepeatedName` | a name twice in a batch gives the changes it gives today | §3.2.7 |
| T-10 | `TestIterationKeyRefuses` | nil, an empty list, a list, a record: an error that names the node, no key is registered; `DeriveKey` gives no key for a composite value; `TestKeyPart` walks the payloads | §3.2.8 |
| T-11 | `TestCloneSharesNothing` | every row of §1.8, a map of structs, a named slice type, a ring and a shared pointer, a registered type whose view gives the Go type; each is changed in the original, the clone stays and the diff reports the path. A registered type whose view does not is cloned without an error. `TestCloneSharesNothingInRing`, `TestCloneOfRegisteredType`, `TestCloneOfClosedParts`, `TestValuesHeldAsAny`, `TestSliceOfValuesIsDetached` and, in `values`, `TestNestedValuesAreCloned` cover the parts. Replaces the shared-pointer case of `TestClone` | §3.2.2, §3.2.5 |
| T-22 | `TestRefusesToContainItself` | every storing method and twin: directly, two levels down, through a wrapped struct; the same value twice side by side is accepted | §3.2.3 |
| T-31 | `TestStructWithoutFieldsIsScalar`, `TestTimeFieldIsStored` | a changed `time.Time` field is one `Change`; its kind is scalar; it survives a checkpoint; an empty dynamic record stays a record | §3.2.1 |
| T-32 | `TestNilHostValue`, `TestNilPointerValues`, `TestPartPredicates` | a nil pointer held as a `Value` is copied and no method is called on it | §3.2.1, §3.2.2 |
| T-34 | `TestViewStoredInItsStruct`, `TestSetPathCreatesInStruct`, `TestPointerToOpaqueStruct`, `TestPointerToRegisteredType` | a view stored in the struct it looks into blocks no write and no clone; a path that creates its parents writes into the struct; a clone has its own `*time.Time`; a write through a `*sync.Mutex` is refused; a pointer to a registered type is read by its factory and cloned | §3.2.5 |
| T-23 | `TestWalksStopAtDepth`, `TestEncodeStopsAtDepth`, `TestStoreChecksParts` | a ring in the diff, in `Walk`, in the codec and in the check of §3.2.3; exactly `MaxDepth` passes, one more is refused | §3.2.6 |
| T-24 | `TestCopyValue` | every kind; a wrapped struct with a pointer is detached; nil arguments | §3.2.1 |
| T-25 | `TestSendDetachesPayload` | a list arrives whole; a later change of the datum does not show in the message | §3.2.8 |
| T-26 | `TestLuaReadsLists` | `[]string`, a list of records, a map, an unknown leaf | §3.2.8 |
| T-12 | `TestCompareNilOperands` | nil left, right and both; `IfPresent` keeps the error | §3.2.9 |
| T-13 | `TestBaseTypesReportInvalid` | replaces the two tests that assert panics, and the case in `clone_test.go` | §3.2.10 |
| T-14 | `TestAddRefusesBaseTypes` | `Process.Add` and `SubProcess.Add` refuse both base types, and a node bound elsewhere, and keep nothing | §3.2.10 |
| T-15 | `TestUserTaskZeroOutputs` | `nil` | §3.2.11 |
| T-16 | `TestNilOptionNeverPanics` | an entry for every function and method that §5 collects, with an untyped (where the type allows it) and a typed nil: refused, or ignored by `membroker.New`, `memrepo.New`, `memmetrics.New` and `memstore.New` | §3.2.12 |
| T-20 | `TestMustPropertyAppliesOptions` | the id given by `foundation.WithID` is the id of the property | §3.2.12 |

### §4.2 End to end, through `pkg/thresher`

| # | Test | Asserts |
|---|---|---|
| T-17 | `TestEmptyListInCondition` | the process of §1.1 ends with an error that names `orders`, and a second instance of another process, started afterwards, completes |
| T-18 | `TestRecommitNilElement` | the struct of §1.3 is committed twice and the instance completes |
| T-19 | `TestListThroughAssociation` | `[]`, `[1]` and `[1 2 3]` travel whole from a Service Task into a Data Object; a list of another element type faults the instance and not the program |
| T-27 | `TestIterationResultsKeepKind` | scalar, record, list and map results, sequential and parallel, leaf and Sub-Process: `results[0].price` is readable, and `item.price` inside the iteration |
| T-28 | `TestIterationDataSurvivesRestore` | the same for an instance that is stored in the middle and restored |
| T-29 | `TestConditionalSeesPointerChange` | a change through a pointer of a wrapped struct wakes a Conditional event |
| T-30 | `TestHumanFanOutIsThreeAddressableTasks` | exists; passes 60 times in a row. `TestACompletionForAFanOutThatIsNotRunningIsHeld` and `TestATakenBatchKeepsTheActivityBusy` in `internal/instance` pin the two windows of §2.7 |
| T-33 | `TestForeignBindingSurvivesRestore`, `TestAReleasedHostEndsDehydratedNotFailed` | exist; each passes 3000 times in a row. `TestCanceledHostOpensNoScope` in `internal/instance` pins the first window |
| T-35 | `TestInterruptedTrackIsNotCaptured`, `TestScopeCanceledBeforeItsTracksStart`, `TestPartlyArmedBoundariesAreWithdrawn`, `TestArmBoundaryRegisterFailureFaults` | in `internal/instance`: the cases of §2.8. `TestRestartRecoveryBoundaryDeadline` cuts the crashed engine off from the store |
| T-36 | `TestInterruptedTrackGoesNowhere`, `TestHostExitEndsAllIterations`, `TestCanceledScopeStopsItsCompensation`, `TestLateMoveLeavesNoLedger`, `TestFailedArmKeepsNoHold`, `TestIncidentIsPublishedBeforeItsFact` | in `internal/instance`: the second half of §2.8 and the order of §3.2.14 |
| T-37 | `TestFactoryWithoutView`, `TestPointerToTypeThatCannotBeCloned`, `TestMapEntryBehindPointer` | in the adapters: a factory that returns nil is an error in all positions; a pointer whose target its factory can't clone stays shared; the view of a map entry behind a pointer is read-only and live |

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
  `Must…` twins and `errs.New`. An option type is
  recognized by its name: `Option`, or a name that ends in it. Each must have an entry in the table of T-16,
  which is in the same package and calls the constructors.

In both, an entry that no longer matches anything fails too. `adapters/*` are
separate modules, so `sqlite` and `postgres` carry their own case of T-16;
`dtable` already refuses a nil option.

**What they do not see:** a panic of the Go runtime, such as a nil dereference
or an index out of range. This document closes the ones of §1 and does not claim
that there are no others.

## §6 Regressions and side effects

### §6.1 What may rely on the old behaviour

- **Hosts that use the cursor** (`Rewind`, `GoTo`, `Next`, `Index`, `GoToT`,
  `IndexT`, `StepDirection`), `Array.GetP`, `Array.GetAllT` or `DiffValues` no longer
  compile. The changelog names the replacement: `GetAt`, `SetAt`, `range` over `GetT`.
- **Hosts that call `Get` or `Update` on a list** compile and get the whole list. This
  is the change that the compiler does not show; the changelog names it first.
- **Hosts that read a composite result of an iteration** get a `Value` where they got
  a `map[string]any`.
- **Hosts that keep a pointer into a struct they gave to a process** no longer see
  what the process writes through it (§3.2.5).
- **Data Associations between lists of different element types, and from a list into a
  scalar,** fault, where one element was copied without a word.
- **Hosts that rely on `Array.InsertT` refusing** the end position or an empty
  array now get the value inserted.
- **Hosts that implement `options.Option`** need `IsNil`. Every constructor
  refuses an option type it does not know, so such a type had no use.
- **Hosts that implement `data.Collection`** still compile with a cursor, and must
  return the whole list from `Get`; the guide on custom values states the contract.
- **Hosts that call `Variable.Type` while they hold the variable's `Lock`** now
  block, as they already do with `Get`. No caller in the repository does so.
- **A struct without a readable field** is a scalar for `SchemaAt` and `Walk`, where
  it was a record. A checkpoint of one that is not a `time.Time`, such as an exposed
  `*sync.Mutex`, is an error, where it lost the value without a word; the tag
  `gobpm:"-"` hides such a field.
- **A wrapped struct that points back to itself** can no longer be stored into a
  dynamic list, record or map (§3.2.3).
- **A condition that compares a list with a scalar** is an error of the condition,
  where it compared the first element or stopped the program.
- **Cost:** a clone of a large struct copies all that its pointers lead to, and every
  composite value is walked when it is stored into a record, a list or a map
  (§3.2.3).

### §6.2 Rollback

Reverting the commits is enough. The checkpoint format does not change: a record, a
list and a map already have their kinds in it.

## §7 Related

- SRD-045: its §4.4 left pointers shared; §3.2.5 replaces that rule.
- FIX-028: its panic in `diffCollections` becomes an error. Its other half,
  `task.getParams`, stays.
- FIX-026: no `Must…` calls in library code; the test of §5 completes that ban.
- FIX-010: a nil result of a `goexpr` function is an error; the same reasoning.

## §8 Implementation summary

### §8.1 Stages by commit (branch `fix/caller-panics`)

| Commit | Scope |
|---|---|
| `8bed8bd3` | the document and the ADRs, before the code |
| `fb36711d` | the document and the ADRs, before the code |
| `5bbde879` | the document and the ADRs, before the code |
| `f2f5b71f` | §3.2.2, §3.2.4: a nil value stored into a list, a map or a variable |
| `28c4f441` | the document and the ADRs, before the code |
| `6f4fc1a4` | the document and the ADRs, before the code |
| `3d4bf89e` | this document after the last document review; ADR-011 v.11 §2.9.1 |
| `4bf4e430` | §3.2.14, the two windows of §2.7 |
| `2d2e906d` | §3.2.1–§3.2.9: whole lists, deep clones, the diff, results of iterations |
| `94f03ebd` | §3.2.10–§3.2.13, §5: nil options, base types, the two tests of `internal/lintcfg` |
| `970efdd1` | §3.2.14, composite hosts: `TestCanceledHostOpensNoScope` |
| `3a92b577` | guides, `CHANGELOG.md`, `CLAUDE.md` |
| `3f1e6b2b` | tests for touched functions below 80 % |
| `2ecd9c84` | §3.2.3, §3.2.5, §3.2.8: review pass 1, the data layer: `TestViewStoredInItsStruct`, `TestPointerToOpaqueStruct` |
| `94417533` | §3.2.8: review pass 1, `msgflow.KeyPart`, `TestKeyPart` |
| `2de73c7d` | §3.2.5: review pass 2, `values.SetPath`, `TestSetPathCreatesInStruct` |
| `45cc7154` | §3.2.5: review pass 3, `recordView`, `TestPointerToRegisteredType` |
| `f1a6f99d` | this section; the document and the ADRs accepted |
| `75084d3a` | a test helper that missed an incident raised before it subscribed |
| `e7e45fd7` | §3.2.14, tracks not started or interrupted (T-35); `OpenIncidents` |
| `0da2c291` | §3.2.5, §3.2.14: review pass 4 (T-36, T-37) |

### §8.2 Empirical findings against the draft

- **The cursor was the cause, not the empty list.** The issue names a panic of `Get`.
  The same method made an association copy one element of a list, so the contract
  changed (ADR-011 v.11 §2.9.8) and not only the empty case.
- **Defects of the engine came from tests that failed now and then** (§1.11 to
  §1.13), on `master` too. In one case the test was at fault as well: its "crashed"
  engine kept running and competed for the instance (§1.13).
- **The panic of §1.13 came up after the document was accepted**, in a series of runs
  under load; a single green `make ci` had not shown it. The fourth review pass read this
  repair and found it incomplete (T-36).
- **A repair brought in a new defect.** A wrapped struct began to keep a clone of what
  it is given, and `SetPath` went on writing into the original. The second review pass
  found it; no test of the first draft would have.
- **The independent review took three passes**, the usual limit, **and a fourth**: the first by `codex` (the
  data layer) and `qwen3.8-max` (the engine, the interface and the tests, after the
  quota of `codex` was exhausted), the others by `qwen3.8-max`. Of 17 notes 16 were agreed
  and one rejected: a raw Go map in a `Variable` is one scalar, so ADR-011 v.11 §2.9.1
  does not ask for its copy. Of the agreed ones, two concurrent writes that build a ring,
  and a `Get` beside a `Record.Update`, are documented and not changed (§3.2.3). The
  owner allowed a fourth pass over the later repairs, in six small parts. Of its 19
  notes 17 were agreed and two rejected: a stopping instance is stored as terminated, so
  its tracks need no mark; a join that waits for a track which never starts is canceled
  with the same scope. The fixes of the fourth pass were not reviewed again.

### §8.3 Backlog

Nothing of this fix. An observation beside it: an instance whose parallel Multi-Instance
Sub-Process holds human tasks is not released from memory, on `master` as well. No
data is lost.

A second one needs a decision of its own. `claimForWake` takes over an instance without
looking whether the lease of another engine is still valid, so two engines on one store
may both run it at a shared deadline. ADR-033 §2.8 says that the first claim wins.
Refusing a valid lease alone isn't enough: a released instance keeps its lease until it
expires, although the ADR says that the release gives it up.

## §9 Open questions

None.
