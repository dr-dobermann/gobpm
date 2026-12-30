package scope

// group holds the data of one kind in a frame and remembers the order in which they were
// declared. Two of them may have one item definition, and then the first one answers a
// lookup by its id (ADR-010, §2.1).
type group[T any] struct {
	items map[string]T
	names []string
}

func newGroup[T any]() *group[T] {
	return &group[T]{items: map[string]T{}}
}

// set stores v. A repeated name overwrites the value and keeps its place.
func (g *group[T]) set(name string, v T) {
	if !g.has(name) {
		g.names = append(g.names, name)
	}

	g.items[name] = v
}

func (g *group[T]) has(name string) bool {
	_, ok := g.items[name]

	return ok
}

// list gives the members in the order of their declaration.
func (g *group[T]) list() []T {
	all := make([]T, 0, len(g.names))

	for _, n := range g.names {
		all = append(all, g.items[n])
	}

	return all
}

// find gives the first member in the order of the declaration that ok accepts.
func (g *group[T]) find(ok func(T) bool) (T, bool) {
	for _, n := range g.names {
		if v := g.items[n]; ok(v) {
			return v, true
		}
	}

	var none T

	return none, false
}
