package lintcfg

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

var (
	// commentMark is what a comment line begins with in the files of the
	// repository: Go, shell, make, YAML, SQL, XML and the middle of a block.
	commentMark = regexp.MustCompile(`^\s*(?://|#|--|\*|<!--)`)

	// landingName is the record of one change, or a requirement of one.
	landingName = regexp.MustCompile(`\b(?:(?:SRD|FIX)-\d+(?:\.[A-Z]\b)?|N?FR-\d+)`)

	// placeName is a section or a table. The sign alone is found too: it stands
	// only before a number.
	placeName = regexp.MustCompile(`§(?:\d[\w.]*\w|\d)?|\bTables? \d+\.\d+`)

	// placeBefore is what may stand directly before a place: its document, and
	// other places of it.
	placeBefore = regexp.MustCompile(`(?:BPMN |\b(?:SAD|ADR)-\d+, )` +
		`(?:(?:§\d[\w.]*|Table \d+\.\d+)(?:, (?:item|row|page) [^,§]+?)?` +
		`(?:, and |, | and ))*$`)

	// placeRange is what makes a range or a chain of a place.
	placeRange = regexp.MustCompile(`^ ?[-–—…/] ?§?\d`)
)

// textBlock is a run of comment lines, joined by spaces, or one other line.
type textBlock struct {
	text   string
	starts []int // where each line begins in text
	line   int   // the number of the first line
}

// textBlocks cuts a file into blocks. A reference may go over the end of a line
// inside a block and nowhere else.
func textBlocks(src string) []textBlock {
	var (
		out  []textBlock
		open bool // the last block is a comment that the next line may continue
	)

	for i, line := range strings.Split(src, "\n") {
		mark := commentMark.FindString(line)
		text := strings.TrimSpace(line[len(mark):])
		comment := mark != "" && text != ""

		if comment && open {
			last := &out[len(out)-1]
			last.starts = append(last.starts, len(last.text)+1)
			last.text += " " + text

			continue
		}

		open = comment

		if text != "" {
			out = append(out, textBlock{text: text, starts: []int{0}, line: i + 1})
		}
	}

	return out
}

// lineAt returns the number of the line that holds the offset of the text.
func (b textBlock) lineAt(offset int) int {
	return b.line + sort.SearchInts(b.starts, offset+1) - 1
}

// landingRefs reports, as "line: text: what is wrong", each name of an SRD, a FIX
// or a requirement, and each section or table that does not directly follow its
// document. A quoted text that is nothing but a place is a value.
func landingRefs(src string) []string {
	var out []string

	for _, b := range textBlocks(src) {
		at := map[int]string{}

		for _, m := range landingName.FindAllStringIndex(b.text, -1) {
			at[m[0]] = b.text[m[0]:m[1]] + ": the record of a change, name the reason"
		}

		for _, m := range placeName.FindAllStringIndex(b.text, -1) {
			place, before, after := b.text[m[0]:m[1]], b.text[:m[0]], b.text[m[1]:]

			switch {
			case place == "§":
				at[m[0]] = place + ": no number, write the word"
			case strings.HasSuffix(before, `"`) && strings.HasPrefix(after, `"`):
			case !placeBefore.MatchString(before):
				at[m[0]] = place + ": no document directly before it"
			case placeRange.MatchString(after):
				at[m[0]] = place + ": a range or a chain, name every place"
			}
		}

		offsets := make([]int, 0, len(at))
		for o := range at {
			offsets = append(offsets, o)
		}

		slices.Sort(offsets)

		for _, o := range offsets {
			out = append(out, fmt.Sprintf("%d: %s", b.lineAt(o), at[o]))
		}
	}

	return out
}

// codeFiles lists the files whose references are checked: those that git tracks,
// and the new ones that it does not ignore, relative to the root. Documents have
// rules of their own, tests may name what they prove, and docs/bpmn-spec is the
// extract of the standard.
func codeFiles(t *testing.T, root string) []string {
	t.Helper()

	cmd := exec.Command("git", "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	cmd.Dir = root

	// a hook of git sets GIT_DIR and the like, which would lead to another place.
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "GIT_") {
			cmd.Env = append(cmd.Env, v)
		}
	}

	list, err := cmd.Output()
	require.NoError(t, err)

	var out []string

	for name := range strings.SplitSeq(strings.TrimSuffix(string(list), "\x00"), "\x00") {
		if path.Ext(name) == ".md" || strings.HasSuffix(name, "_test.go") ||
			slices.Contains(strings.Split(name, "/"), "testdata") ||
			strings.HasPrefix(name, "docs/bpmn-spec/") {
			continue
		}

		out = append(out, name)
	}

	return out
}

// codeRefs runs landingRefs over the files of codeFiles.
func codeRefs(t *testing.T, root string) []string {
	t.Helper()

	var out []string

	for _, name := range codeFiles(t, root) {
		file := filepath.Join(root, filepath.FromSlash(name))

		// a file that is removed and not yet committed is still listed.
		info, err := os.Lstat(file)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}

		require.NoError(t, err)

		if !info.Mode().IsRegular() {
			continue
		}

		src, err := os.ReadFile(file)
		require.NoError(t, err)

		if bytes.IndexByte(src, 0) >= 0 {
			continue // no text
		}

		for _, ref := range landingRefs(string(src)) {
			out = append(out, name+":"+ref)
		}
	}

	return out
}

// TestCodeNamesTheReason fails on a reference to the record of a change, and on a
// place without its document. A comment says why the code is as it is, and only a
// SAD, an ADR or the standard gives such a reason.
func TestCodeNamesTheReason(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)

	refs := codeRefs(t, root)
	require.Empty(t, refs, "a comment refers to a SAD, an ADR or BPMN:\n%s",
		strings.Join(refs, "\n"))
}

// TestLandingReferences pins the search on texts of its own.
func TestLandingReferences(t *testing.T) {
	const (
		record = ": the record of a change, name the reason"
		alone  = ": no document directly before it"
		chain  = ": a range or a chain, name every place"
	)

	for _, tt := range []struct {
		name, src string
		want      []string
	}{
		{"an SRD with a requirement", "// x (SRD-049 FR-9).",
			[]string{"1: SRD-049" + record, "1: FR-9" + record}},
		{"an SRD with a letter", "# SRD-090.A.", []string{"1: SRD-090.A" + record}},
		{"a FIX with a section", "-- FIX-013 §1.4",
			[]string{"1: FIX-013" + record, "1: §1.4" + alone}},
		{"requirements", "// FR-3\n\n// NFR-2",
			[]string{"1: FR-3" + record, "3: NFR-2" + record}},
		{"another word", "// XFR-3, PREFIX-7, SRD, FIX", nil},

		{"a section", "// x (ADR-023, §2.6).", nil},
		{"two sections", "// ADR-036, §2.1 and §2.4", nil},
		{"three sections", "// SAD-001, §10.1, §11, and §16", nil},
		{"an item", "// ADR-033, §2.1, item 3 and §2.2", nil},
		// in two parts: make ref-check looks for a row of this name.
		{"a row", "// ADR" + "-033, §2.1, row Big one, §2.2", nil},
		{"a page", "// BPMN §10.4.2, page 217, §10.4.3", nil},
		{"two documents", "// ADR-036, §2.1, BPMN §13.5", nil},
		{"BPMN", "// BPMN §10.4.1's rule", nil},
		{"BPMN and a table", "// BPMN §10.4.1, Table 10.57", nil},
		{"a table", "// BPMN Table 10.14", nil},

		{"over a line in Go", "\t// ADR-023,\n\t// §2.6", nil},
		{"over a line in shell", "# ADR-023,\n# §2.6", nil},
		{"over a line in SQL", "-- ADR-023,\n-- §2.6", nil},
		{"over a line in a block", "/*\n * ADR-023,\n * §2.6\n */", nil},
		{"over a line in XML", "<!-- ADR-023,\n<!-- §2.6 -->", nil},
		{"after an empty line", "// ADR-023,\n\n// §2.6", []string{"3: §2.6" + alone}},
		{"after an empty comment", "// ADR-023,\n//\n// §2.6", []string{"3: §2.6" + alone}},
		{"after code", "// ADR-023,\nx()\n// §2.6", []string{"3: §2.6" + alone}},
		{"a comment after code", "x() // ADR-023,\n// §2.6", []string{"2: §2.6" + alone}},
		{"code after a comment", "// ADR-023,\nx(§2.6)", []string{"2: §2.6" + alone}},

		{"no document", "// x (§10.4.1)", []string{"1: §10.4.1" + alone}},
		{"a table without a document", "// Table 10.14", []string{"1: Table 10.14" + alone}},
		{"tables without a document", "// BPMN's own (Tables 10.27 and 10.30)",
			[]string{"1: Tables 10.27" + alone}},
		{"the sign alone", "// the § of an element", []string{"1: §: no number, write the word"}},
		{"the version of BPMN", "// BPMN 2.0 §13.5", []string{"1: §13.5" + alone}},
		{"another word before", "// the spec §13.4", []string{"1: §13.4" + alone}},
		{"words between", "// ADR-036 decides it, see §2.1", []string{"1: §2.1" + alone}},
		{"no space", "// BPMN§13.4", []string{"1: §13.4" + alone}},
		// in two parts, because make ref-check reports this form too.
		{"no comma", "// ADR" + "-036 §2.1", []string{"1: §2.1" + alone}},
		{"a chain", "// BPMN §13.4/§13.5",
			[]string{"1: §13.4" + chain, "1: §13.5" + alone}},
		{"a range", "// BPMN §13.4-13.5", []string{"1: §13.4" + chain}},
		{"a range with a long dash", "// BPMN §13.4 – §13.5",
			[]string{"1: §13.4" + chain, "1: §13.5" + alone}},
		{"a range with a dash", "// BPMN §13.4—13.5", []string{"1: §13.4" + chain}},
		{"a range with dots", "// BPMN §13.4…13.5", []string{"1: §13.4" + chain}},
		{"a dash and a number after a word", "// BPMN §13.4 - see 5", nil},

		{"a value", `x = "§13.5"` + "\n" + `// Section is "§13.5"`, nil},
		{"a string that begins with a place", `x = "§13.5 says"`,
			[]string{"1: §13.5" + alone}},
		{"a string that ends with a place", `x = "see §13.5"`,
			[]string{"1: §13.5" + alone}},
		{"a string", `x = "at most one (§10.4.1)"`, []string{"1: §10.4.1" + alone}},
		{"a string in two parts", "x = \"BPMN \" +\n\t\"§10.4.1\"", nil},
		{"two on a line", "// §1 or §2", []string{"1: §1" + alone, "1: §2" + alone}},
		{"the line inside a block", "// a\n// b §1\n// c FR-2",
			[]string{"2: §1" + alone, "3: FR-2" + record}},
		{"Windows line ends", "// ADR-023,\r\n// §2.6\r\n", nil},
		{"no reference", "package x\n", nil},
		{"an empty file", "", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, landingRefs(tt.src))
		})
	}
}

// TestCodeFiles pins which files are read, in a repository of its own.
func TestCodeFiles(t *testing.T) {
	root := t.TempDir()

	// the settings of the machine may ignore other files.
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", root)
	// a hook of git sets this one; it must not lead the search elsewhere.
	t.Setenv("GIT_DIR", filepath.Join(root, "nowhere"))

	const bad = "# FR-1\n"

	for name, text := range map[string]string{
		".github/workflows/a.yml": bad,
		"Makefile":                bad,
		"a/a.go":                  bad,
		"a/odd name §.sql":        bad,
		"a/empty.go":              "",
		"a/binary":                bad + "\x00",
		"a/removed.go":            bad,
		"a/a_test.go":             bad,
		"a/testdata/b/a.go":       bad,
		"a/ignored.go":            bad,
		"docs/a.md":               bad,
		"docs/.nav.yml":           bad,
		"docs/bpmn-spec/gen.py":   bad,
		".gitignore":              "ignored.go\n",
	} {
		file := filepath.Join(root, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o750))
		require.NoError(t, os.WriteFile(file, []byte(text), 0o600))
	}

	for _, args := range [][]string{{"init", "-q"}, {"add", "Makefile", "a/a.go", "a/removed.go"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + root}

		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}

	require.NoError(t, os.Remove(filepath.Join(root, "a", "removed.go")))
	require.NoError(t, os.Symlink("a.go", filepath.Join(root, "a", "link.go")))

	const ref = ":1: FR-1: the record of a change, name the reason"

	require.ElementsMatch(t, []string{
		".github/workflows/a.yml" + ref,
		"Makefile" + ref,
		"a/a.go" + ref,
		"a/odd name §.sql" + ref,
		"docs/.nav.yml" + ref,
	}, codeRefs(t, root))
}
