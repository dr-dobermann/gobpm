package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// The identifiers are put together, so that `make ref-check` does not take the
// references of this test for references to the documents of the repository.
const (
	refADR = "ADR" + "-001"
	refSAD = "SAD" + "-001"
	refSRD = "SRD" + "-999"

	refDocument = "# " + refADR + ": One\n\n## 1. First\n\n1. one\n2. two\n\n" +
		"## 2. Second\n\n### 2.1b. Lettered\n\ntext\n"
	refSource = "package a\n\n// F follows " + refADR + ", §1, item 2 and §2.1b (" +
		refSRD + " §7).\nfunc F() {}\n"
	refWrong = "package a\n\n// G follows " + refADR + ", §3.\n"
)

// refRepo lays down a git repository whose first commit on master holds a
// document, its Russian twin and files, and returns the function that runs
// scripts/refcheck.sh there against a base. Neither git nor the script sees
// the settings of the machine.
func refRepo(
	t *testing.T, files map[string]string,
) func(base string) (string, int) {
	t.Helper()

	if _, err := exec.LookPath("refcheck"); err != nil {
		t.Skip("refcheck is not installed: run `make tools`")
	}

	script, err := filepath.Abs("refcheck.sh")
	require.NoError(t, err)

	root := t.TempDir()
	env := []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(),
		"TMPDIR=" + t.TempDir(),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
	}

	write := func(name, content string) {
		path := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}

	write("docs/design/one.md", refDocument)
	write("docs/design/ru/one.ru.md", refDocument)
	write("right.go", refSource)

	for name, content := range files {
		write(name, content)
	}

	for _, args := range [][]string{
		{"init", "-q", "-b", "master"},
		{"add", "-A"},
		{"commit", "-q", "-m", "first"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = root, env

		out, gitErr := cmd.CombinedOutput()
		require.NoError(t, gitErr, "git %v: %s", args, out)
	}

	return func(base string) (string, int) {
		t.Helper()

		cmd := exec.Command(script, base)
		cmd.Dir, cmd.Env = root, env

		out, runErr := cmd.CombinedOutput()
		if runErr != nil {
			var exitErr *exec.ExitError
			require.ErrorAs(t, runErr, &exitErr)
		}

		return string(out), cmd.ProcessState.ExitCode()
	}
}

// TestRefcheckScript runs scripts/refcheck.sh with the settings of this
// repository (FIX-044 §4.1): which files are searched, and that a Russian twin
// is no second document with the same identifier. The rules of the script and of
// the utility are tested in the refcheck repository.
func TestRefcheckScript(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string
		base  string
		out   string // the whole output if code is below 2, else a part of it
		code  int
	}{
		{name: "right references", base: "master"},
		{
			name: "wrong section in an unchanged file", base: "master",
			files: map[string]string{"a.go": refWrong},
			out:   "a.go:3: " + refADR + ", §3: no such section\n\n", code: 1,
		},
		{
			name: "wrong section of the third level", base: "master",
			files: map[string]string{"a.go": "// " + refADR + ", §2.1b.7\n"},
			out:   "a.go:1: " + refADR + ", §2.1b.7: no such section\n\n", code: 1,
		},
		{
			name: "wrong section in a test", base: "master",
			files: map[string]string{"a_test.go": refWrong},
			out:   "a_test.go:3: " + refADR + ", §3: no such section\n\n", code: 1,
		},
		{
			name: "wrong section in a file of another kind", base: "master",
			files: map[string]string{"a.sql": "-- " + refADR + ", §3\n"},
			out:   "a.sql:1: " + refADR + ", §3: no such section\n\n", code: 1,
		},
		{
			name: "wrong section of a SAD", base: "master",
			files: map[string]string{
				"docs/design/sad.md": "# " + refSAD + ": All\n\n## 1. First\n",
				"a.go":               "// " + refSAD + ", §3\n",
			},
			out: "a.go:1: " + refSAD + ", §3: no such section\n\n", code: 1,
		},
		{
			name: "wrong section beside the documents", base: "master",
			files: map[string]string{"docs/design/nav.yml": "# " + refADR + ", §3\n"},
		},
		{
			name: "wrong section in Markdown", base: "master",
			files: map[string]string{"a.md": refWrong},
		},
		{
			name: "unknown base", base: "no-such-base",
			out: "no common ancestor with no-such-base", code: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, code := refRepo(t, tt.files)(tt.base)

			require.Equal(t, tt.code, code, out)

			if tt.code < 2 {
				require.Equal(t, tt.out, out)
			} else {
				require.Contains(t, out, tt.out)
			}
		})
	}
}
