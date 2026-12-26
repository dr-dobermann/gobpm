package dataobjects_test

import (
	"testing"

	dataobjects "github.com/dr-dobermann/gobpm/pkg/model/data_objects"
	"github.com/stretchr/testify/require"
)

// TestAssociationsRefuseNilOption covers FIX-043 §3.2.12: the association
// methods prepend their own options, so they check the caller's ones first.
func TestAssociationsRefuseNilOption(t *testing.T) {
	var x dataobjects.DataObject

	require.ErrorContains(t, x.AssociateSource(nil, nil, nil, nil),
		"DataObject.AssociateSource: option #0 is nil")
	require.ErrorContains(t, x.AssociateTarget(nil, nil, nil),
		"DataObject.AssociateTarget: option #0 is nil")
	require.ErrorContains(t, x.AssociateTargetInput(nil, "in", nil, nil),
		"DataObject.AssociateTargetInput: option #0 is nil")
}
