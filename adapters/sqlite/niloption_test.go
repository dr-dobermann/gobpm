package sqlite_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/adapters/sqlite"
)

// TestNilOptionNeverPanics is the adapter's case of FIX-043 T-16: every
// constructor refuses a nil option.
func TestNilOptionNeverPanics(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)

	t.Cleanup(func() { require.NoError(t, db.Close()) })

	constructors := map[string]func() error{
		"New": func() error {
			_, err := sqlite.New(db, nil)

			return err
		},
		"Open": func() error {
			_, err := sqlite.Open(filepath.Join(t.TempDir(), "db"), nil)

			return err
		},
		"OpenMemory": func() error {
			_, err := sqlite.OpenMemory(nil)

			return err
		},
	}

	for name, construct := range constructors {
		t.Run(name, func(t *testing.T) {
			var err error

			require.NotPanics(t, func() { err = construct() })
			require.ErrorContains(t, err, "option #0 is nil")
		})
	}
}
