// The program gobpm-adapters writes the adapter tables of a package (ADR-011, §2.9.5).
// A directive in the package runs it:
//
//	//go:generate go run github.com/dr-dobermann/gobpm/cmd/gobpm-adapters -type Order,Receipt
//
// The tables of the named struct types, and of those they lead to, stand then in the
// file gobpm_adapters.go of the package.
package main

import (
	"os"

	"github.com/dr-dobermann/gobpm/internal/adaptergen"
)

func main() {
	os.Exit(adaptergen.Main(".", os.Args[1:], os.Stderr))
}
