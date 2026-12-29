package adaptergen

import (
	"fmt"
	"go/ast"
	"go/types"
	"path/filepath"
)

// In this file are the checks that the generated file, which serves every platform, says
// nothing that holds on this one only.

// checkFile refuses a type if one of the package that stands in its name or definition
// depends on the platform.
func (c *collector) checkFile(where string, t types.Type) error {
	var err error

	c.walk(t, func(obj *types.TypeName) {
		if err == nil && obj.Pkg() == c.types {
			err = c.checkType(where, obj, map[types.Object]bool{})
		}
	}, nil)

	return err
}

// checkType checks a type of the package: where it is declared, what its definition takes
// from others, and whether it is a data.Value on this platform only.
func (c *collector) checkType(
	where string, obj *types.TypeName, met map[types.Object]bool,
) error {
	if met[obj] {
		return nil
	}

	met[obj] = true

	if err := c.checkPlace(where, "type", obj); err != nil {
		return err
	}

	if n, ok := obj.Type().(*types.Named); ok {
		for m := range n.Methods() {
			if of, _, _ := types.LookupFieldOrMethod(c.value, false, nil, m.Name()); of == nil {
				continue // it has nothing to do with data.Value
			}

			if err := c.checkPlace(where, "method", m); err != nil {
				return err
			}
		}
	}

	spec, ok := c.specs[obj].(*ast.TypeSpec)
	if !ok {
		return nil // a type parameter
	}

	return c.checkDefinition(where, spec.Type, met)
}

// checkDefinition checks what a definition takes from others: type Order Raw has the
// fields of Raw, and an array has the length that a constant says. Any other type in it
// only needs its name.
func (c *collector) checkDefinition(
	where string, def ast.Expr, met map[types.Object]bool,
) error {
	switch d := ast.Unparen(def).(type) {
	case *ast.IndexExpr:
		return c.checkDefinition(where, d.X, met)

	case *ast.IndexListExpr:
		return c.checkDefinition(where, d.X, met)

	case *ast.Ident:
		if obj, ok := c.info.Uses[d].(*types.TypeName); ok && obj.Pkg() == c.types {
			return c.checkType(where, obj, met)
		}
	}

	var err error

	ast.Inspect(def, func(n ast.Node) bool {
		if a, ok := n.(*ast.ArrayType); ok && a.Len != nil && err == nil {
			err = c.checkConstants(where, a.Len, met)
		}

		return err == nil
	})

	return err
}

// checkConstants checks the constants of the package in an expression, and what they are
// made of.
func (c *collector) checkConstants(
	where string, x ast.Expr, met map[types.Object]bool,
) error {
	var err error

	ast.Inspect(x, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok || err != nil {
			return err == nil
		}

		obj, ok := c.info.Uses[id].(*types.Const)
		if !ok || obj.Pkg() != c.types || met[obj] {
			return true
		}

		met[obj] = true
		err = c.checkPlace(where, "constant", obj)

		if spec, ok := c.specs[obj].(*ast.ValueSpec); ok && err == nil {
			for _, v := range spec.Values {
				if err == nil {
					err = c.checkConstants(where, v, met)
				}
			}
		}

		return err == nil
	})

	return err
}

// checkPlace refuses what is declared in a file with a build constraint. A //line
// directive doesn't change the file.
func (c *collector) checkPlace(where, what string, obj types.Object) error {
	file := c.fset.PositionFor(obj.Pos(), false).Filename
	if !c.constrained[file] {
		return nil
	}

	return fmt.Errorf("%s: the %s %s is declared in %s, which has a build constraint",
		where, what, obj.Name(), filepath.Base(file))
}
