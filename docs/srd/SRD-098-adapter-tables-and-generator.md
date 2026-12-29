# SRD-098 — Adapter tables, their generator, and a faster commit

| Field | Value |
|---|---|
| Status | Accepted |
| Date | 2026-12-28 |
| Owner | Ruslan Gabitov |
| Implements | [ADR-011 v.12](../design/ADR-011-process-data-flow.md) §2.9.5 (which adapter answers, tables, the generator), §2.9.1 (the clone), §2.9.4 (the diff) |
| Upstream | [ADR-003 v.2](../design/ADR-003-module-layout.md) (the core module takes no third-party dependency) |
| Related | [SRD-045](SRD-045-structural-data-native-adapters.md) (the adapters by reflection) |
| Closes | [#407](https://github.com/dr-dobermann/gobpm/issues/407) |

## §1 Background

The package `pkg/model/data/adapters` makes a host's struct a process value.
`buildAdapter` in `builder.go` walks the type once, but every access that follows
(`structRecord.Field`, `fieldLeaf.Get`, `sliceCollection.elemView`, `cloneNative`)
works on a `reflect.Value`. A renamed field therefore shows only when a process reads
the old name.

**Measured on master 5e20d76f** (i9-12950HX, 4 CPUs, the least of 6 runs that took
turns with the changed code). The object is an order with a list of items of two
fields each. "Table" is a prototype of what FR-3 describes.

| Operation | `reflect` | Table |
|---|---|---|
| read a field | 56 ns | 42 ns |
| read `items[5].price` | 258 ns | 150 ns |
| write a field | 52 ns | 32 ns |
| clone, 1000 items | 79 µs | 2.2 µs |
| diff of equal values, 1000 items | 759 µs, 20 426 allocations | 652 µs, 20 426 allocations |

An instance of five tasks that each commit such an object of 1000 items takes 3.6 ms,
and two thirds of its processor time go to `data.DiffValues`. Two causes don't come from
`reflect` itself:

- `differ.keyed` and `differ.collections` in `pkg/model/data/diff.go` build the path of
  every part, and an unchanged part never uses it;
- `cloner.detach` in `clone.go` classifies the type of every element of a list, though
  all of them have one type.

A trial of both repairs without any table gave: clone 2.6 µs, diff 627 µs with 14 517
allocations, instance 2.9 ms.

**A hole found on the way:** `adapters.Wrap` of a `*values.Record` returns a record
without fields, and no error: the walk by reflection sees only unexported fields.

## §2 Requirements

- **FR-1 The diff builds a path only for a change or an error.** The changes, their
  order and the texts of the errors stay as they are.
- **FR-2 A clone decides once per list and map whether it has anything to detach.**
  An element is plain if its type isn't an interface and it holds no pointer to a
  struct, slice, map or `data.Value` that a path can reach, and no type with a factory.
  A plain element is copied together with its list or map. What a clone shares and
  what not stays as it is.
- **FR-3 A host describes a struct type by a table** (§3.1). The checks of §3.2 refuse
  a wrong one, and nothing is registered then.
- **FR-4 The adapter of a type is chosen as ADR-011 §2.9.5 says**, at every place where
  the type appears. `Wrap` of a non-nil `data.Value` whose type has no visible field
  and no factory returns that value.
- **FR-5 A described type answers as the same type by reflection does**, if its table
  names the same fields in the same way: the same values, the same class of every error,
  the same clone, the same changes in the same order.
- **FR-6 The program `gobpm-adapters` writes the tables of a package** (§3.4).
- **FR-7 The generated file doesn't compile when a struct differs from the one it was
  written for** in a name, type, tag or place of any field.
- **FR-8 The documents say what the code does:** the guides `native-structs.md`,
  `value-model.md` and `value-type.md` and the comment of the package. The example
  `examples/native-structs` uses a generated table for one type and `Wrap` alone for
  another.

Non-functional:

- **NFR-1** The diff of two equal lists of 1000 two-field items makes at most 15 000
  allocations with the adapter by reflection. A test asserts it.
- **NFR-2** On one machine, in runs that take turns: a clone of 1000 items by
  reflection takes at most a tenth of the time on master; with a table each operation of
  §1 is at least as fast as by reflection. The figures go into §10; no test asserts a
  time.
- **NFR-3** The core module gets no new dependency.
- **NFR-4** Every changed function is covered by at least 80 %, the changed lines by 95 %.

## §3 Design

### §3.1 The table in `pkg/model/data/adapters`

```go
// Describe registers the table of the struct type T.
func Describe[T any](members ...Member[T]) error
func MustDescribe[T any](members ...Member[T]) // panics; for init and generated code

type Member[T any] struct{ /* unexported */ } // one field of T
type Shape[V any] interface{ /* unexported methods */ } // what a value of type V is

func Field[T, V any](name string, at func(*T) *V) Member[T]                // a scalar
func Part[T, V any](name string, at func(*T) *V, shape Shape[V]) Member[T] // the rest

func Scalar[V any]() Shape[V]
func Of[V any]() Shape[V] // the adapter that V has of its own
func Pointer[P ~*V, V any](to Shape[V]) Shape[P]
func List[S ~[]E, E any](of Shape[E]) Shape[S]
func Map[M ~map[K]V, K ~string, V any](of Shape[V]) Shape[M]
```

`Field(n, at)` is `Part(n, at, Scalar[V]())`. A full table:

```go
adapters.MustDescribe(
    adapters.Field("sku", func(v *Item) *string { return &v.SKU }),
    adapters.Field("price", func(v *Item) *int { return &v.Price }))

adapters.MustDescribe(
    adapters.Field("id", func(v *Order) *string { return &v.ID }),
    adapters.Part("items", func(v *Order) *[]Item { return &v.Items },
        adapters.List[[]Item](adapters.Of[Item]())),
    adapters.Part("parent", func(v *Order) **Order { return &v.Parent },
        adapters.Pointer[*Order](adapters.Of[Order]())))
```

`Of[V]` looks its adapter up at every access and not when the table is made. So a type
can contain itself, and the order of registration doesn't matter.

### §3.2 What `Describe` refuses

`Describe` calls every `at` at most once with a zero `T` and catches a panic of it; it
stops at the first mistake.

| Input | Class of the error |
|---|---|
| `T` isn't a struct | `TypeCastingError` |
| an empty name | `EmptyNotAllowed` |
| a name that `data.CheckName` refuses | `InvalidParameter` |
| a name used twice | `DuplicateObject` |
| `at` or the shape is nil, or a `Member` that no constructor made | `EmptyNotAllowed` |
| `at` returns nil or panics, or no field of `T` itself has the returned address and the type `V`: a field behind a pointer, a field of a nested struct, an element of an array | `InvalidParameter` |
| a second member for one field | `DuplicateObject` |
| `Scalar[V]` where `V` is a slice, a string-keyed map, a struct with a visible field, a pointer to a struct, or a `data.Value` | `InvalidParameter` |
| `Pointer`, `List` or `Map` whose own type is a `data.Value`: only `Of` keeps it as it is | `InvalidParameter` |
| `Pointer[P]` where `P` doesn't point to a struct | `InvalidParameter` |
| a second table for `T` | `DuplicateObject` |

A shape is checked at every depth, so `List[[]Item](Scalar[Item]())` is refused too.
The error names `Describe`, the type and the field. A refusal changes nothing in the
registry. A table without members is allowed: the type is a scalar then, like
`time.Time`.

The members are kept in the order of the fields they lead to. Fields without a size may
share an address and a type; members for them take these fields in the order of the
arguments (ADR-011 §2.9.5). For such a field a wrong `at` can stay unnoticed: a field
without a size inside another one may have the same address and type.

If `at` returns nil later, in spite of its duty, a read and a write are an error of
class `EmptyNotAllowed`, and a clone leaves the field as Go copied it.

### §3.3 One set of views, two ways to the data

The rules of the views (locks, bounds of an index, refusals, frozen entries of a map)
exist once. `structRecord`, `fieldLeaf`, `sliceCollection` and `mapValue` keep them and
reach the Go value through an unexported interface with two implementations: one over
`reflect.Value`, one generic over a pointer of the real type.

- The adapter cache holds for a type its factory, its table or its walk by reflection.
  A factory doesn't erase a table, nor the reverse; the lookup follows ADR-011 §2.9.5.
  Every shape asks for a factory first, `Scalar`, `List` and `Map` too, because a
  factory may exist for a type that isn't a struct.
- A view inside a described struct gets the lock of the root, as today.
- A write has two steps, as today. Before the lock, `coerce` makes the Go value to
  store: a `data.Value` that fits as it is, is cloned (`detachedValue`), since it may be
  a view into the same struct; any other `data.Value` is asked for its `Get`. Under the
  lock, that value is written into the field. If `coerce` refuses, nothing is written.
  A table changes only one thing in the first step: if the types are the same, a type
  assertion finds it out instead of `reflect`.
- One clone has one `cloner`, whichever adapters it passes. Its memory is keyed as
  today, by type, address and length. So a ring that leads through a described and an
  undescribed struct stays a ring.

### §3.4 The generator

`cmd/gobpm-adapters` holds the entry, `internal/adaptergen` the work.

```go
//go:generate go run github.com/dr-dobermann/gobpm/cmd/gobpm-adapters -type Order,Receipt
```

It reads the package of the current directory with `go/parser` and `go/types`. The
types of the imported packages come from their export data: `go list -export -deps`
names the files, and `go/importer` reads them. So the `go` command resolves the
packages as in a build, with `replace` and `go.work`. Tried with both, on packages that
import `net/http`: under 0.1 s when the dependencies are built already. The result is
`gobpm_adapters.go` in the same directory.

**Which types get a table:** the types of `-type`, and every struct type declared in
the same package that is reached from them through visible fields, also through
pointers, lists and maps. A type that is a `data.Value` is not followed. A generic
struct gets a table for every set of type arguments it is reached with, such as
`Box[int]` and `Box[string]`. Two spellings of one type, such as `Box[byte]` and
`Box[uint8]`, give one table: types are compared by `types.Identical`.

**What a field becomes**, the first row that fits:

| Type of the field | Shape |
|---|---|
| implements `data.Value`, or an interface that includes it | `Of` |
| a struct type that gets a table | `Of` |
| any other struct without a visible field, such as `time.Time` | `Scalar` |
| any other struct | `Of` |
| a list or a map inside its own definition, such as the element of `type Tree []Tree` | `Of` |
| a pointer to a struct | `Pointer` of the row for the struct |
| a slice | `List` of the row for its element |
| a map with a key of a string type | `Map` of the row for its value |
| anything else | `Scalar` |

Visible fields and their names are those of `FieldName` in `builder.go`, which becomes
exported for the generator: exported, not `gobpm:"-"`, named by the tag or by Go. An embedded struct is one field with the name
of its type.

**The file** has the header `// Code generated by gobpm-adapters; DO NOT EDIT.`, one
`init` that calls `MustDescribe` for every type, and one declaration per type that
serves FR-7:

```go
var _ struct {
    ID     string `gobpm:"id"`
    Items  []Item `gobpm:"items"`
    Parent *Order
    secret string
} = Order{}
```

Go assigns a struct to an unnamed struct type only if names, types, tags and order of
all fields are the same.

`Pointer`, `List` and `Map` get the type of the field as it is declared, a named one
too, such as `type ItemPtr *Item`. The types are written in the order in which they are
reached: the names of `-type` sorted, each followed by what its fields lead to in the
order of the struct. A type is spelled as in the source where it was met first, and an
alias keeps its name (`go/types` keeps it), since its target may differ on another
platform. So two runs give the same bytes. An import gets another name if its own is
taken in the package.

**What stops the run**, with exit code 1, a message on stderr and the old file
untouched:

- `-type` is absent or empty, or names a type that isn't in the package, isn't a
  defined struct type, has type parameters or is a `data.Value`;
- a type of the package that would get a table, or that stands anywhere in the type of
  a visible field, is declared in a file with a build constraint, by a `//go:build` line
  or by its name (`order_linux.go`). It may be another type or absent elsewhere, and the
  generated file serves every platform. The same holds for what the definition of such a
  type takes from others: `Raw` in `type Order Raw`, a constant in the length of an array,
  a method of `data.Value`. A hidden field only needs the name of its type, which exists
  wherever the struct compiles;
- a name of a field that §3.2 would refuse;
- a type of a visible or hidden field that can't be resolved, also because a dependency
  doesn't build;
- a file that wouldn't compile, such as that for `type Order other.Raw` where `Raw` has a
  hidden field: only its own package can name it. The generator checks the file together
  with the package before it is written;
- a generic struct that is reached with more than 100 sets of type arguments, or more than
  100 lists and maps in each other: a type that leads to itself with ever longer
  arguments would never end;
- a `gobpm_adapters.go` without the header or that is a link, since it isn't the
  generator's.

The old generated file isn't read as a part of the package: after a renamed field it
doesn't compile, and the run has to repair exactly that. The new file is written
beside it and then renamed.

**Known limits.** One directive per package names all types, since a second run
replaces the file. Types in `_test.go` files, types and methods in files excluded for the current
platform and in files that import `C` aren't found. A type or a constant of another
package that differs between platforms isn't noticed: the build fails there. A struct of another package is read by
reflection unless that package has a table of its own.

## §4 Alternatives

| Alternative | Decision |
|---|---|
| Only FR-1 and FR-2 | Rejected by the owner: no check by the compiler |
| Tables without a generator | Rejected by the owner: a large struct is dull to describe |
| One function per kind of field (`List(name, at)` …) | Rejected: a list of pointers or a map of lists would need a function of its own; shapes combine |
| `Field` finds the shape from `V` | Rejected: a forgotten list would silently be read by reflection |
| `golang.org/x/tools/go/packages` for the generator | Rejected: a third-party dependency in the core module; `go list` and `go/importer` do the work |
| Imported packages read from their sources (`importer.ForCompiler` with `"source"`) | Rejected: the same result on the same packages in 0.9 to 5 s instead of under 0.1 s |
| The generator reads only the syntax | Rejected: it can't tell a named string from a struct of another package |
| The host calls a generated function instead of `init` | Rejected: a forgotten call would silently leave reflection in place |
| Two separate sets of views | Rejected: the same refusals written twice would drift apart |

## §5 Compatibility

The API only grows. The rules of ADR-011 §2.9.1 and §2.9.5 change these results, all
without a table:

- `Wrap` of a `data.Value` without visible fields returns the value (FR-4);
- `Wrap` of a pointer to a string-keyed map whose type has a factory gives the view of
  the factory; today the factory is ignored;
- a factory registered after the first `Wrap` of a struct also serves the fields of
  that struct type; today a field that was classified as a scalar, a list or a map stays
  so;
- the clone of a wrapped `data.Value` with a visible field is made by its fields; today
  its own `Clone` is called, which may be built on that very view;
- a `data.Value` that several parts of one object hold is cloned once; today each part
  gets a clone of its own;
- an object that two types lead to, such as `*T` and `type P *T`, is cloned once;
- a `data.Value` behind a pointer of a named type is given as it is, not by its fields;
- a field or an entry that holds a nil pointer of a type that is a `data.Value` is
  absent; today the nil pointer is returned, and its first call may panic;
- a value whose factory returns nil makes a diff fail; today the diff takes it for an
  absent part and reports an added or a removed one;
- a map that contains itself is refused by `Update` of a wrapped struct below
  `data.MaxDepth`; today a ring of structs makes the merge endless.

Two uses that block today end: the clone of an object that holds a view of itself, stored
by an `Update` with a whole struct, and `Get` of a list or a map that holds one. In the
clone such a view shows the clone. Two objects that hold views of each other still can't
be cloned: that needs an order in which the locks of several objects are taken.

## §6 Tests

| Id | Proves | Cases |
|---|---|---|
| T-1 | FR-1 | the existing tests of `DiffValues`; the paths of a change and of an error at depth 1 and 3, in a record, a list and a map; two changes under one parent |
| T-2 | FR-2 | the existing clone tests; lists and maps whose element is plain, holds a pointer, a slice, a map, a `data.Value`, an `any`, a type with a factory, and holds one of these a level deeper |
| T-3 | FR-3 | every row of §3.2, also inside a list, a map and a pointer; after a refused first table the type is read by reflection, after a refused second one by the first; an empty table; members in the reverse order |
| T-4 | FR-4 | every pair of factory, table and reflection, in both orders, as root, field, element and entry; factories of `*T` and `T` together; two factories; a factory registered after `Wrap`: a view already held keeps its adapter, its clone keeps it too, and a new view of the same part gets the factory; a factory of a type that is a scalar, a list or a map, in a table, in a struct without one, and as a wrapped map; `Wrap` of a `data.Value` with and without visible fields, and of one that wraps itself in its own methods |
| T-5 | FR-5 | one suite run over a type and its described twin, comparing every method of every view, usual and refused calls; the diff; a write through a view after `Wrap`; a view into the struct stored in a `data.Value` field of the same struct, which must neither block nor follow its source; two changed fields of a table in the reverse order |
| T-6 | FR-5 | a clone of a ring and of a shared object through described and undescribed structs in both directions; a handle; `*time.Time` |
| T-7 | FR-5 | under the race detector: readers and writers of one wrapped described struct |
| T-8 | FR-6 | every row of the table of §3.4 against an expected file; reached types, two variants of one generic struct and two spellings of one variant among them; a named pointer, list and map; a hidden field of a type from a file with a build constraint, and of an alias, whose file is type-checked again with another target of the alias; a run in a module of its own with a sibling package and a `replace`; a taken import name; two runs give the same bytes; the expected file compiles and passes the suite of T-5 |
| T-9 | FR-6 | every reason to stop, the build constraint for a struct, for the type of a field and for an element of a list: code, message, the old file unchanged; an old file that doesn't compile is replaced |
| T-10 | FR-7 | the expected file is refused by the type checker after a field is added, removed, renamed, moved, given another type, given another tag, for a visible and a hidden field |
| T-11 | FR-8 | the example runs; its generated file equals a fresh run of the generator |
| T-12 | NFR-1 | `testing.AllocsPerRun` |

The benchmarks of §1 become permanent: in `pkg/model/data/adapters`, and that of an
instance in `pkg/thresher`.

## §7 Milestones

| # | Content | Requirements |
|---|---|---|
| M0 | the Russian twins of ADR-011 and ADR-034, before the code that refers to them | FR-8 |
| M1 | the diff, the clone, the benchmarks | FR-1, FR-2, NFR-1 |
| M2 | the views over the unexported interface; `Wrap` of a `data.Value`; the reference to ADR-011 §2.9.5 in `ApplyOutputMapping`, which means dynamic values and not adapters | §3.3, part of FR-4 |
| M3 | tables | FR-3, FR-4, FR-5 |
| M4 | the generator | FR-6, FR-7 |
| M5 | guides, example, changelog | FR-8 |

## §8 Open questions

None.

## §9 Definition of Done

- Every requirement of §2 has the tests of §6, and they pass.
- `make ci` is green by `.ci/last-run.json`; the figures of NFR-2 stand in §10.
- ADR-011 v.12 and ADR-034 v.3 are accepted, and their twins say the same.

## §10 Implementation summary

### §10.1 Commits

| M | Commit | Landed |
|---|---|---|
| — | `548144f3` | ADR-011 v.12, ADR-034 v.3, this document |
| M0 | `b8b138fa` | the Russian twins |
| M1 | `77fd6010` | the diff and the clone, the benchmarks; T-1, T-2, T-12 |
| M2 | `8c5e213e` | the views over places, the choice of the adapter at every use; T-4 |
| M3 | `2af44ad0` | the tables; T-3, T-5, T-6, T-7 |
| M4 | `9812ad79` | the generator and the example; T-8 to T-11 |
| M5 | `7f4296af` | the guides, the READMEs, the changelog |
| M6 | `5a039221` | the findings of the first external review; SAD-001 no longer promises one reflection per type |
| M7 | `ef67ab76` | the findings of the second one |

### §10.2 The figures of NFR-2

i9-12950HX, 4 CPUs, the least of 5 to 6 runs in turns with master 5e20d76f.

| Operation | master | `reflect` | table |
|---|---|---|---|
| read a field | 60 ns | 54 ns | 49 ns |
| read `items[5].price` | 282 ns | 200 ns | 199 ns |
| write a field | 56 ns | 51 ns | 47 ns |
| clone, 10 items | 1262 ns | 496 ns | 497 ns |
| clone, 1000 items | 85.5 µs | 2.7 µs | 2.7 µs |
| diff of equal values, 10 items | 10.0 µs | 7.9 µs | 7.9 µs |
| diff of equal values, 1000 items | 832 µs | 646 µs | 610 µs |

The diff of 1000 items makes 14 515 allocations instead of 20 426. An instance of five
tasks that each commit 1000 items takes 3.6 to 4.0 ms instead of 4.2 to 4.9. With 10
items it takes 2 to 4 % more, which is about the spread of the runs.

The prototype of §1 promised more for a table (42, 150 and 32 ns). In use a table is a
little faster than reflection or as fast; what it is for is the check of the fields by
the compiler.

### §10.3 Where the landing differs from the draft

- The repairs of the clone that §5 lists were found while the two ways were compared.
- The check that library code calls no `Must` function skips `testdata`.
