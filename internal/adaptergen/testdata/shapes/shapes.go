// Package shapes has a field of every shape that a table knows. The tests of the
// generator compare its table with a fresh one, and those of the adapters compare the
// table with reflection.
package shapes

import (
	"sync"
	"time"

	"github.com/dr-dobermann/gobpm/internal/adaptergen/testdata/shapes/part"
	"github.com/dr-dobermann/gobpm/pkg/model/data"
)

//go:generate go run github.com/dr-dobermann/gobpm/cmd/gobpm-adapters -type Root

// Line and Plain are the same. Root leads to Goods[Line] only, so that Goods[Plain] and
// Plain have no table.
type (
	Line struct {
		SKU   string `gobpm:"sku"`
		Price int    `gobpm:"price"`
	}
	Plain struct {
		SKU   string `gobpm:"sku"`
		Price int    `gobpm:"price"`
	}
)

// Types with a name of their own.
type (
	Code  string
	Names []string
	Rates map[string]int
)

// Goods has a field of every shape.
type Goods[L any] struct {
	ID     string                `gobpm:"id"`
	Total  int                   `gobpm:"total"`
	Named  Names                 `gobpm:"named"`
	Lines  []L                   `gobpm:"lines"`
	Ptrs   []*L                  `gobpm:"ptrs"`
	Nest   [][]int               `gobpm:"nest"`
	Rates  map[string]float64    `gobpm:"rates"`
	Book   map[Code]L            `gobpm:"book"`
	PBook  map[string]*L         `gobpm:"pbook"`
	Deep   map[string][]L        `gobpm:"deep"`
	Maps   map[string]Rates      `gobpm:"maps"`
	Extra  data.Value            `gobpm:"extra"`
	None   data.Value            `gobpm:"none"`
	Vals   []data.Value          `gobpm:"vals"`
	VMap   map[string]data.Value `gobpm:"vmap"`
	Any    any                   `gobpm:"any"`
	Anys   []any                 `gobpm:"anys"`
	AnyMap map[string]any        `gobpm:"anymap"`
	Sub    L                     `gobpm:"sub"`
	Ship   *L                    `gobpm:"ship"`
	NoShip *L                    `gobpm:"noship"`
	At     time.Time             `gobpm:"at"`
	AtP    *time.Time            `gobpm:"atp"`
	Mu     *sync.Mutex           `gobpm:"mu"`
	Num    *int                  `gobpm:"num"`
	Self   *Goods[L]             `gobpm:"self"`
	NoList []int                 `gobpm:"nolist"`
	NoMap  map[string]int        `gobpm:"nomap"`
	Secret string                `gobpm:"-"`
	hidden int
}

// Hide sets the hidden field, Hidden reads it.
func (g *Goods[L]) Hide(n int) { g.hidden = n }

// Hidden reads the hidden field.
func (g *Goods[L]) Hidden() int { return g.hidden }

// Other cases of the generator.
type (
	ItemPtr  *Item
	ItemList []Item
	ItemMap  map[Code]Item

	// Tree and Dict contain themselves.
	Tree []Tree
	Dict map[string][]Dict

	// Node leads to itself through a list and a map, which aren't inside themselves.
	Node struct {
		Children []*Node
		ByName   map[string]*Node
	}

	// Item is reached through named types only.
	Item struct{ N int }

	// Box is generic: every set of arguments has its own table.
	Box[T any] struct {
		V T `json:"v" gobpm:"v,later"`
	}

	// Alias is another name of Item.
	Alias = Item

	// Base is embedded.
	Base struct{ B int }

	// Far is reached only through structs without a table.
	Far  struct{ F int }
	Near struct{ N int }

	// Held is a data.Value: its fields don't matter.
	Held struct {
		data.Value
		Unreached
	}

	// Unreached gets no table.
	Unreached struct{ U int }

	// Empty has no visible field.
	Empty struct{ n int }

	// Holder is an interface that includes data.Value.
	Holder interface {
		data.Value
		More()
	}
)

// Root leads to the other types.
type Root struct {
	Base
	*Near
	part.Sealed

	Goods   Goods[Line]
	Ptr     ItemPtr
	List    ItemList
	Map     ItemMap
	Tree    Tree
	Dict    Dict
	Nodes   []*Node
	Bytes   Box[byte]
	Uints   *Box[uint8]
	Strings []Box[string]
	Alias   Alias
	Aliases []Alias
	Held    Held
	HeldPtr *Held
	Holder  Holder
	Empty   Empty
	Bag     part.Bag
	Far     part.Box[Far]
	Inline  struct {
		Near Near `gobpm:"near"`
		x    int
	}
	NoWay  struct{ x int }
	Text   part.Text
	Array  [2]Unreached
	Chan   chan Unreached
	Func   func(Unreached) (Unreached, error)
	ByInt  map[int]Unreached
	Quoted int "gobpm:\"quo`ted\""
	hidden Unreached
	_      int
}

// adapters takes the name of the package that the table needs.
func adapters() {}

var _ = adapters
