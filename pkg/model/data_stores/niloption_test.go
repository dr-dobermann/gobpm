package datastores_test

import (
	"testing"

	datastores "github.com/dr-dobermann/gobpm/pkg/model/data_stores"
	"github.com/stretchr/testify/require"
)

// TestAssociationsRefuseNilOption covers FIX-043 §3.2.12: the association
// methods prepend their own options, so they check the caller's ones first.
func TestAssociationsRefuseNilOption(t *testing.T) {
	var x datastores.DataStoreReference

	require.ErrorContains(t, x.AssociateSource(nil, nil, nil, nil),
		"DataStoreReference.AssociateSource: option #0 is nil")
	require.ErrorContains(t, x.AssociateTarget(nil, nil, nil),
		"DataStoreReference.AssociateTarget: option #0 is nil")
	require.ErrorContains(t, x.AssociateTargetInput(nil, "in", nil, nil),
		"DataStoreReference.AssociateTargetInput: option #0 is nil")
}
