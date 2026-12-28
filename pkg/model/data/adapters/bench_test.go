package adapters_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/adapters"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
)

type benchItem struct {
	SKU   string `gobpm:"sku"`
	Price int    `gobpm:"price"`
}

type benchBuyer struct {
	Name string `gobpm:"name"`
	City string `gobpm:"city"`
}

type benchOrder struct {
	ID    string      `gobpm:"id"`
	Buyer benchBuyer  `gobpm:"buyer"`
	Items []benchItem `gobpm:"items"`
	Total int         `gobpm:"total"`
}

// The same order for a table.
type (
	tableItem  benchItem
	tableBuyer benchBuyer
	tableOrder struct {
		ID    string
		Buyer tableBuyer
		Items []tableItem
		Total int
	}
)

func init() {
	adapters.MustDescribe(
		adapters.Field("sku", func(i *tableItem) *string { return &i.SKU }),
		adapters.Field("price", func(i *tableItem) *int { return &i.Price }))
	adapters.MustDescribe(
		adapters.Field("name", func(b *tableBuyer) *string { return &b.Name }),
		adapters.Field("city", func(b *tableBuyer) *string { return &b.City }))
	adapters.MustDescribe(
		adapters.Field("id", func(o *tableOrder) *string { return &o.ID }),
		adapters.Part("buyer", func(o *tableOrder) *tableBuyer { return &o.Buyer },
			adapters.Of[tableBuyer]()),
		adapters.Part("items", func(o *tableOrder) *[]tableItem { return &o.Items },
			adapters.List[[]tableItem](adapters.Of[tableItem]())),
		adapters.Field("total", func(o *tableOrder) *int { return &o.Total }))
}

// benchData builds an order of n items.
func benchData(n int) *benchOrder {
	o := &benchOrder{ID: "o-1", Total: 1000, Buyer: benchBuyer{"Ann", "Omsk"}}
	for i := range n {
		o.Items = append(o.Items, benchItem{fmt.Sprint("sku-", i), 1000 + i})
	}

	return o
}

// tiers builds the same order in each way a process can hold it.
var tiers = []struct {
	name  string
	build func(n int) data.Value
}{
	{"reflect", func(n int) data.Value { return adapters.MustWrap(benchData(n)) }},
	{"table", func(n int) data.Value {
		src := benchData(n)

		o := &tableOrder{ID: src.ID, Buyer: tableBuyer(src.Buyer), Total: src.Total}
		for _, i := range src.Items {
			o.Items = append(o.Items, tableItem(i))
		}

		return adapters.MustWrap(o)
	}},
	{"dynamic", func(n int) data.Value {
		o := benchData(n)

		var items []data.Value
		for _, i := range o.Items {
			items = append(items, values.MustRecord(
				values.F("sku", values.NewVariable(i.SKU)),
				values.F("price", values.NewVariable(i.Price))))
		}

		return values.MustRecord(
			values.F("id", values.NewVariable(o.ID)),
			values.F("buyer", values.MustRecord(
				values.F("name", values.NewVariable(o.Buyer.Name)),
				values.F("city", values.NewVariable(o.Buyer.City)))),
			values.F("items", values.NewArray(items...)),
			values.F("total", values.NewVariable(o.Total)))
	}},
}

// perTier runs a benchmark over an order of n items held in each way.
func perTier(b *testing.B, n int, run func(b *testing.B, v data.Value)) {
	for _, tr := range tiers {
		b.Run(tr.name, func(b *testing.B) {
			v := tr.build(n)

			b.ReportAllocs()
			run(b, v)
		})
	}
}

// BenchmarkReadField reads a scalar field.
func BenchmarkReadField(b *testing.B) {
	ctx := context.Background()

	perTier(b, 10, func(b *testing.B, v data.Value) {
		rec := v.(data.Record)
		for b.Loop() {
			f, err := rec.Field(ctx, "total")
			if err != nil || f.Get(ctx) != 1000 {
				b.Fatal(err)
			}
		}
	})
}

// BenchmarkReadPath reads a field of an element by its path.
func BenchmarkReadPath(b *testing.B) {
	ctx := context.Background()

	steps, err := data.ParsePath("items[5].price")
	if err != nil {
		b.Fatal(err)
	}

	perTier(b, 10, func(b *testing.B, v data.Value) {
		for b.Loop() {
			f, err := data.WalkSteps(ctx, v, steps)
			if err != nil || f.Get(ctx) != 1005 {
				b.Fatal(err)
			}
		}
	})
}

// BenchmarkSetField writes a scalar field.
func BenchmarkSetField(b *testing.B) {
	ctx := context.Background()
	nv := values.NewVariable(7000)

	perTier(b, 10, func(b *testing.B, v data.Value) {
		rec := v.(data.Record)
		for b.Loop() {
			if err := rec.SetField(ctx, "total", nv); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// BenchmarkClone clones the order, as a process instance does at its start.
func BenchmarkClone(b *testing.B) {
	for _, n := range []int{10, 1000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			perTier(b, n, func(b *testing.B, v data.Value) {
				for b.Loop() {
					_ = v.Clone()
				}
			})
		})
	}
}

// BenchmarkDiffUnchanged compares two equal orders, the usual case of a commit.
func BenchmarkDiffUnchanged(b *testing.B) {
	for _, n := range []int{10, 1000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			perTier(b, n, func(b *testing.B, v data.Value) {
				fresh := v.Clone()

				for b.Loop() {
					cc, err := data.DiffValues("order", v, fresh)
					if err != nil || len(cc) != 0 {
						b.Fatal(err, cc)
					}
				}
			})
		})
	}
}
