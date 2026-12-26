package gooper_test

import (
	"context"
	"testing"

	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/service"
	"github.com/dr-dobermann/gobpm/pkg/model/service/gooper"
	"github.com/stretchr/testify/require"
)

// TestNewRefusesNilOption covers FIX-043 §3.2.12.
func TestNewRefusesNilOption(t *testing.T) {
	_, err := gooper.New("op",
		func(context.Context, service.DataReader, *data.ItemDefinition,
		) (*data.ItemDefinition, error) {
			return nil, nil
		}, nil)
	require.ErrorContains(t, err, "gooper.New: option #0 is nil")
}
