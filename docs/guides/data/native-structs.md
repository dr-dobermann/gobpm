---
title: Native Go structs
description: Wrap your own Go types as live process data.
---

# Native Go structs

When your host application already owns its domain types — an `Order`, a
`Receipt` — you don't translate them into a parallel process model. `adapters.Wrap`
returns a **live** `data.Value` view over your struct that satisfies `data.Record`:
the engine reads it, writes it, walks it by path, and diffs it — every access
landing on the real Go field, with no copy to keep in sync.

By default the view reaches the fields by **reflection**. It needs no preparation and
costs tens of nanoseconds per access, while a step of a process takes tens of
microseconds. What it can't give is a check by the compiler: for that a type gets a
**table**, which `go generate` writes for you ([below](#let-the-compiler-check-the-fields)).

## Taxonomy

| | |
|---|---|
| BPMN category | data value adapter (ADR-011, §2.9.5) — an engine extension, not a BPMN element |
| Package | `github.com/dr-dobermann/gobpm/pkg/model/data/adapters` |
| Produces | a `data.Value` that also satisfies `data.Record` — a live view over a `*struct` |
| Consumed by | every data seam unchanged: path walks, `values.SetPath`, `DiffValues`, conditions, mappings |
| The work | wrap a host `*struct` so it participates as process data — *wrap, not convert* |

Where it sits: this completes the structural-data quartet — see
[Reading & writing by path](structural.md) for the record/list/map seam it plugs into.

## Construction

These functions wrap an object or register an adapter. `Wrap` is the workhorse:

```go
func Wrap(ptr any) (data.Value, error)
func MustWrap(ptr any) data.Value
func Register[T any](build func(v *T) data.Value) error
func Describe[T any](members ...Member[T]) error
func MustDescribe[T any](members ...Member[T])
```

| Function | Meaning |
|---|---|
| `Wrap(ptr)` | wrap a live `*struct` as a navigable `data.Value` (satisfying `data.Record`). A pointer to a string-keyed map works too. A `data.Value` without an exposed field comes back as it is. Returns a classified error on a nil, a nil pointer, and anything else. |
| `MustWrap(ptr)` | the panic-on-error twin of `Wrap` (the `values.MustRecord` idiom) — for a type you control. |
| `Register[T](build)` | install a custom adapter factory for `T`, which goes before a table and reflection — the `Marshaler`-analog seam for types you can't tag. |
| `Describe[T](members...)` | register the table of the struct type `T`. A wrong table is an error and changes nothing. |
| `MustDescribe[T](members...)` | the panic-on-error twin, for `init` and generated code. |

> `MustWrap` panics on a type it can't adapt (for example a non-struct). Use
> `Wrap` and check the error when the pointer comes from outside your control.

## How a struct maps to process data

The `gobpm:"..."` struct tag reconciles Go naming with process naming, and it is
the whole contract:

| Tag form | Effect |
|---|---|
| `gobpm:"total"` | expose field `Total` under the process path segment `total`. |
| `gobpm:"-"` | hide the field from the process entirely — invisible to conditions, mappings, and the commit-diff. |
| nested struct / `[]T` | surfaces as a live sub-record / list — `order.items.0.price` resolves into the slice element. |

Tag your host types so the engine knows the process-facing names:

```go
type Order struct {
    ID     string `gobpm:"id"`
    Total  int    `gobpm:"total"`
    Items  []Item `gobpm:"items"`
    Secret string `gobpm:"-"` // never visible to the process
}

type Item struct {
    SKU   string `gobpm:"sku"`
    Price int    `gobpm:"price"`
}
```

## Let the compiler check the fields

With reflection a renamed field shows only when a running process looks for it. Name the
types in a directive, once per package:

```go
//go:generate go run github.com/dr-dobermann/gobpm/cmd/gobpm-adapters -type Order
```

`go generate` writes `gobpm_adapters.go` beside your code: a table for `Order` and for
every struct type of the package that its exposed fields lead to, here `Item`. The names
come from the tags. Commit the file. Nothing else changes: `Wrap` finds the table, and a
process sees the same paths, values, errors and changes as before.

```go
adapters.MustDescribe(
    adapters.Field("id", func(v *Order) *string { return &v.ID }),
    adapters.Part("items", func(v *Order) *[]Item { return &v.Items },
        adapters.List[[]Item](adapters.Of[Item]())),
    adapters.Field("total", func(v *Order) *int { return &v.Total }),
)
```

If a field is added, removed, renamed or moved, or gets another type or tag, the build
fails until the generator has run again.

What to know:

- **One directive names all types** of the package: `-type Order,Receipt`. A second run
  would replace the file.
- **A generic type** gets a table for every set of arguments it is reached with. Name a
  type that uses it.
- **Types with a build constraint** are refused, since the file serves every platform.
- **A struct of another package** is read by reflection, unless that package has tables of
  its own.
- **Not found** are types in `_test.go` files and in files that import `C`. A constant or a
  type of another package that differs between platforms, such as `strconv.IntSize` in the
  length of an array, isn't noticed: the build fails on the other platform.
- **You can write a table by hand.** It reads no tags; it lists what the process may see.
  `Field` describes a scalar. `Part` takes a shape: `List`, `Map` and `Pointer` with the
  shape of what they hold, `Of` for a type with an adapter of its own, such as a struct or
  a `data.Value`, and `Scalar` inside the others. Register it before the first use, in an
  `init`. A function that leads elsewhere than to a field of the struct itself is refused.

Which adapter answers for a type, the first that exists: a factory (`Register`), the
value itself if it is a `data.Value`, a table, reflection.

## The Record contract

The value `Wrap` returns satisfies `data.Record` — the optional structural
capability of a `data.Value`. That's what makes it navigable by `.field` path steps:

```go
type Record interface {
    Value

    // Keys lists the field names, for a struct in the order of its fields.
    Keys() []string

    // Field returns the named field's value, or a classified
    // errs.ObjectNotFound error when the field is absent.
    Field(ctx context.Context, name string) (Value, error)

    // SetField sets (adds or replaces) the named field.
    SetField(ctx context.Context, name string, v Value) error
}
```

You never implement `Record` yourself for a native struct — the adapter does it.
A typed adapter rejects unknown field names on `SetField` (its shape is fixed by
the Go type), unlike the permissive dynamic `values.Record`.

## Build it

Wrap a live instance and hand it to the process as a property. The wrapped value
goes wherever a `data.Value` is expected:

```go
order := &Order{ID: "A-1", Total: 90,
    Items:  []Item{{SKU: "widget", Price: 50}},
    Secret: "host-only"}

wrapped := adapters.MustWrap(order)

proc, err := process.New("native-structs",
    data.WithProperties(
        data.MustProperty("order",
            data.MustItemDefinition(wrapped, foundation.WithID("order")),
            data.ReadyDataState)))
```

Because the view is live, a host-side structural write lands on the real struct:

```go
values.SetPath(context.Background(), wrapped,
    "total", values.NewVariable(150))
// order.Total is now 150 — the write went through the view.
```

A gateway condition reaches into the same struct by path — no engine change,
just the ordinary `data.Source` seam:

```go
d, err := ds.Find(ctx, "order.total")
if err != nil {
    return nil, err
}
total, _ := d.Value().Get(ctx).(int)
return values.NewVariable(total > 100), nil
```

A task commits a wrapped host type as its output, and the commit-diff treats it
as an ordinary record:

```go
return data.MustItemDefinition(
    adapters.MustWrap(&Receipt{Sum: sum}),
    foundation.WithID("receipt")), nil
```

## Run it

```bash
cd examples/native-structs && go run .
```

The host write lands on the live struct, the tasks commit wrapped receipts, and
the commit-diff reports a `DataChange` fact per changed path:

```
  SetPath(order.total=150) → the LIVE struct: o.Total == 150
  quote → commit wrapped Receipt{Sum:5}
  reprice → commit wrapped Receipt{Sum:6}
  ▶ Value_Added receipt @quote
  ▶ Value_Updated receipt.sum @reprice
  ▶ order.total > 100 → premium lane
  ✓ completed (Completed)
```

## Behavior worth knowing

| Aspect | What happens |
|---|---|
| Wrap, not convert | `Wrap(&order)` returns a `Record` view backed by the pointer; reads/writes by path go through it into the real fields — no copy to reconcile. |
| What reflection costs | the first use of a type finds its fields and keeps their names and positions; every later access reaches the field through `reflect` by its position. That is tens of nanoseconds. A table is a little faster; choose it for the check by the compiler. |
| Committing wrapped outputs | returning a wrapped struct from a task is how its per-path changes reach the commit-diff and surface as `DataChange` facts (the `receipt` lines above). |
| The process works on a copy | each instance gets a clone of the value, with everything its pointers, slices and maps lead to. Writes of an instance don't show in the struct you passed in, and an object that two fields share stays shared in the clone. A pointer into another field's struct or list, and two slices that overlap, are no such object: in the clone they are apart. A pointer to a struct without exposed fields, such as `*sync.Mutex` or `*sql.DB`, is a handle: the clones share its target, so `Update` of its view is refused, while the field with the pointer can be set. A checkpoint can't store one: hide the field with `gobpm:"-"` if the instance is persisted. `*time.Time` is data and is copied. |
| A nil pointer in a slice | a `[]*Item` may hold nil. `GetAt` reports it with an error of class `errs.EmptyNotAllowed`; the commit-diff treats the element as absent. |
| Concurrency | after `Wrap`, access the value through the adapter (guarded by the root mutex). A host that mutates the struct directly, concurrently with process evaluation, owns that synchronization itself. |

## Variations

- **A type you can't tag.** For a third-party type you can't add `gobpm` tags to
  — or `time.Time`, a map type — register an adapter with `adapters.Register[T]`,
  the `Marshaler`-analog seam. Register at the start of the program: a view that is
  already built keeps its adapter, while a new one, also of a part of an object that is
  wrapped already, uses the factory. Of two factories the last one answers. A factory that returns nil
  makes the value unreadable, which is an error. A pointer to such a type is cloned
  through the view; if the `Clone` of the view doesn't give the Go type back, the clones
  share the target. The factory and that `Clone` run under the lock of the wrapped
  struct, so they must not read the struct through its own view.
- **A type that is already a value.** A type that implements `data.Value` itself
  participates as-is — the passthrough kind, no wrapping needed. Its `Clone` runs under
  the lock of the struct that holds it, so it must not read that struct through a view,
  also not through one that it holds. If you wrap it all the
  same, its exposed fields are shown.

## See also

- Example: [`native-structs`](../../../examples/native-structs/)
- Related guides: [Reading & writing by path](structural.md) · [Data overview](index.md) · [Expressions](expressions.md)
- Design: [ADR-011 — process data flow](../../design/ADR-011-process-data-flow.md)
- Full API: `go doc github.com/dr-dobermann/gobpm/pkg/model/data/adapters`
