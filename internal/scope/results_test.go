package scope

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dr-dobermann/gobpm/pkg/model/data"
	"github.com/dr-dobermann/gobpm/pkg/model/data/values"
)

func intParam(t *testing.T, name string, val int) data.Data {
	t.Helper()

	p, err := data.ReadyValueParameter(name, values.NewVariable(val))
	require.NoError(t, err)

	return p
}

// valuesIn returns what the scope itself holds.
func valuesIn(t *testing.T, p *Scope, path DataPath) map[string]any {
	t.Helper()

	dd, err := p.OwnData(path)
	require.NoError(t, err)

	vv := map[string]any{}
	for _, d := range dd {
		vv[d.Name()] = d.Value().Get(t.Context())
	}

	return vv
}

// FIX-071 T-7: where the results of a step go.
func TestCommitResults(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	p, err := New("/r", nil)
	require.NoError(t, err)

	const h, in = DataPath("/r/h"), DataPath("/r/h/in")

	require.NoError(t, p.OpenScope(h))
	require.NoError(t, p.OpenScope(in))
	require.NoError(t, p.PassResults(h, "own"))
	require.NoError(t, p.PassResults(in))

	// Commit stores where it is told
	_, err = p.Commit(h, intParam(t, "snap", 1))
	require.NoError(t, err)

	changes, err := p.CommitResults(in,
		intParam(t, "snap", 2), intParam(t, "own", 3), intParam(t, "free", 4))
	require.NoError(t, err)
	require.Len(t, changes, 3)
	require.Equal(t, map[string]any{"snap": 2, "free": 4}, valuesIn(t, p, "/r"))
	require.Equal(t, map[string]any{"snap": 2, "own": 3}, valuesIn(t, p, h))
	require.Empty(t, valuesIn(t, p, in))

	// the copy of the inner scope is its own
	_, err = p.Commit("/r", intParam(t, "snap", 5))
	require.NoError(t, err)
	require.Equal(t, 2, valuesIn(t, p, h)["snap"])

	// the mark ends with the scope
	require.NoError(t, p.CloseScope(in))
	require.NoError(t, p.OpenScope(in))
	_, err = p.CommitResults(in, intParam(t, "free", 6))
	require.NoError(t, err)
	require.Equal(t, map[string]any{"free": 6}, valuesIn(t, p, in))
}

// FIX-071 T-7: wrong parameters store nothing.
func TestCommitResultsRefuses(t *testing.T) {
	require.NoError(t, data.CreateDefaultStates())

	p, err := New("/r", nil)
	require.NoError(t, err)

	for path, want := range map[DataPath]string{
		"/other": "PassResults", "/r": "no scope around", "/r/x": "isn't open",
	} {
		require.ErrorContains(t, p.PassResults(path), want)
	}

	_, err = p.CommitResults("/r/x", intParam(t, "a", 1))
	require.ErrorContains(t, err, "CommitResults")
	_, err = p.CommitResults("/r", intParam(t, "a", 1), nil)
	require.ErrorContains(t, err, "CommitResults")
	require.Empty(t, valuesIn(t, p, "/r"))
}
