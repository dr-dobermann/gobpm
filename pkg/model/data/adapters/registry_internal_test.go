package adapters

import (
	"reflect"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
)

type registrySubject struct{ X int }

// TestInfoOfIsOnePerType (SRD-098 T-4): goroutines that meet a type at once get one
// typeInfo, or a factory would be stored in one that nobody else asks.
func TestInfoOfIsOnePerType(t *testing.T) {
	const goroutines = 8

	for n := range 300 {
		subject := reflect.ArrayOf(n, reflect.TypeFor[registrySubject]())
		start := make(chan struct{})
		got := make([]*typeInfo, goroutines)

		var wg sync.WaitGroup
		for i := range got {
			wg.Go(func() {
				<-start
				got[i] = infoOf(subject)
			})
		}

		close(start)
		wg.Wait()

		for _, ti := range got {
			require.Same(t, got[0], ti)
		}
	}
}

// TestFactoryRejectsAForeignPointer: the factory of a type is kept in its typeInfo, so
// only a pointer to a value of the type ever reaches it. Another one means a broken
// registry, which fails fast.
func TestFactoryRejectsAForeignPointer(t *testing.T) {
	type other struct{ Y string }

	require.NoError(t, Register(func(v *registrySubject) data.Value {
		if v == nil {
			return values.NewVariable("a nil reached the factory")
		}

		return values.NewVariable(v.X)
	}))

	ti := infoOf(reflect.TypeFor[registrySubject]())

	require.Panics(t, func() { _, _ = ti.customView(reflect.ValueOf(&other{})) })
	require.NotPanics(t, func() {
		_, _ = ti.customView(reflect.ValueOf(&registrySubject{X: 1}))
	})
}

// TestGivenPanics: a value of another type than its place is a defect of the package.
func TestGivenPanics(t *testing.T) {
	require.Equal(t, 1, given[int](1))
	require.Panics(t, func() { given[int]("x") })
}
