package main

// The next line writes gobpm_adapters.go: the tables of Order and of Item, which it
// leads to. Rename a field and forget to run it, and the build fails.
//
//go:generate go run github.com/dr-dobermann/gobpm/cmd/gobpm-adapters -type Order

// Order is the HOST's own type — the engine navigates it live, through the
// gobpm tags (ADR-011, §2.9.5): no conversion, no parallel model.
type Order struct {
	ID     string `gobpm:"id"`
	Secret string `gobpm:"-"`
	Items  []Item `gobpm:"items"`
	Total  int    `gobpm:"total"`
}

// Item is a nested host type — slice elements surface as live sub-records.
type Item struct {
	SKU   string `gobpm:"sku"`
	Price int    `gobpm:"price"`
}

// Receipt is the host type the tasks commit — the commit-diff runs over the
// wrapped instances and reports per-path DataChange facts. It has no table: Wrap reads it
// by reflection, and a process sees no difference.
type Receipt struct {
	Sum int `gobpm:"sum"`
}
