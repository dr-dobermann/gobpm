// Package part is another package whose types the fields of shapes have.
package part

import "context"

// Box is generic and leads to a type of another package.
type Box[T any] struct {
	Items []T `gobpm:"items"`
}

// Bag has a visible field, Sealed has none.
type (
	Bag struct {
		N int `gobpm:"n"`
	}
	Sealed struct{ n int }
	Text   string
)

// Get reads the hidden field.
func (s Sealed) Get(context.Context) int { return s.n }
