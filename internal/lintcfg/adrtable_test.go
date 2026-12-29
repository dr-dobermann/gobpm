package lintcfg

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

var (
	adrFile = regexp.MustCompile(`^(ADR-\d+)-.*\.md$`)
	adrRow  = regexp.MustCompile(`^\| (ADR-\d+) \|`)

	// adrOtherLine is a line of the table that names no document: the header, the
	// line under it, and a planned ADR.
	adrOtherLine = regexp.MustCompile(`^\|( ID \||[-:| ]+$| — \|)`)
)

// adrTableProblems compares the table of ADRs in a SAD, the one whose first
// column is ID, with the identifiers of the documents. It names each document
// without a row, each row without a document, each repeated row and each line
// that it can't read as a row.
func adrTableProblems(sad string, docs []string) []string {
	var (
		problems []string
		inTable  bool
		tables   int
	)

	rows := map[string]int{}

	for line := range strings.Lines(sad) {
		line = strings.TrimSpace(line)

		// Only an empty line ends a table: Markdown takes a line without the first
		// "|" for a row too.
		switch {
		case strings.HasPrefix(line, "| ID |"):
			inTable = true
			tables++
		case line == "":
			inTable = false
		}

		if !inTable {
			continue
		}

		if m := adrRow.FindStringSubmatch(line); m != nil {
			rows[m[1]]++
		} else if !adrOtherLine.MatchString(line) {
			problems = append(problems, "can't read the row "+line)
		}
	}

	if tables != 1 {
		return []string{fmt.Sprintf("%d tables with the column ID, want one", tables)}
	}

	for _, id := range docs {
		if rows[id] == 0 {
			problems = append(problems, id+" has no row")
		}
	}

	for id, n := range rows {
		if !slices.Contains(docs, id) {
			problems = append(problems, id+" has a row and no document")
		}

		if n > 1 {
			problems = append(problems, fmt.Sprintf("%s has %d rows", id, n))
		}
	}

	slices.Sort(problems)

	return problems
}

// TestADRTableProblems pins the comparison on synthetic tables.
func TestADRTableProblems(t *testing.T) {
	const (
		head = "| ID | Title | Scope |\n|---|---|---|\n"
		one  = "| ADR-001 | One | a |\n"
		two  = "| ADR-002 | Two | b |\n"
		plan = "| — | Planned | c |\n"
	)

	docs := []string{"ADR-001", "ADR-002"}

	for _, tt := range []struct {
		name, sad string
		want      []string
	}{
		{"complete", "text\n\n" + head + one + two + plan + "\ntext\n", nil},
		{"a missing row", head + one + plan, []string{"ADR-002 has no row"}},
		{"a repeated row", head + one + two + one, []string{"ADR-001 has 2 rows"}},
		{"an unknown row", head + one + two + "| ADR-003 | Three | c |\n",
			[]string{"ADR-003 has a row and no document"}},
		{"a row with a link", head + one + two + "| [ADR-003](x.md) | c |\n",
			[]string{"can't read the row | [ADR-003](x.md) | c |"}},
		{"a row in bold", head + one + two + "| **ADR-003** | c |\n",
			[]string{"can't read the row | **ADR-003** | c |"}},
		{"a repeated row without spaces", head + one + two + "|ADR-001| c |\n",
			[]string{"can't read the row |ADR-001| c |"}},
		{"a repeated row with two spaces", head + one + two + "| ADR-001  | c |\n",
			[]string{"can't read the row | ADR-001  | c |"}},
		{"a repeated row with an indent", head + one + two + " " + one,
			[]string{"ADR-001 has 2 rows"}},
		{"a row without the first bar", head + one + two + "ADR-003 | Three | c |\n",
			[]string{"can't read the row ADR-003 | Three | c |"}},
		{"a row of another table", head + one + "\n| Ref |\n|---|\n" + two,
			[]string{"ADR-002 has no row"}},
		{"no table", "text\n",
			[]string{"0 tables with the column ID, want one"}},
		{"two tables", head + one + two + "\n" + head,
			[]string{"2 tables with the column ID, want one"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, adrTableProblems(tt.sad, docs))
		})
	}
}

// TestADRTableIsComplete keeps the table of ADRs in SAD-001 and in its Russian
// translation at the ADRs that exist (FIX-053 §3.3.5). Before it the table ended
// at ADR-022, and nothing said so.
func TestADRTableIsComplete(t *testing.T) {
	design := filepath.Join(repoRoot(t), "docs", "design")

	entries, err := os.ReadDir(design)
	require.NoError(t, err)

	var docs []string

	for _, e := range entries {
		if m := adrFile.FindStringSubmatch(e.Name()); m != nil {
			docs = append(docs, m[1])
		}
	}

	require.NotEmpty(t, docs)

	for _, name := range []string{
		"SAD-001-vision-and-architecture.md",
		"ru/SAD-001-vision-and-architecture.ru.md",
	} {
		t.Run(name, func(t *testing.T) {
			sad, err := os.ReadFile(filepath.Join(design, filepath.FromSlash(name)))
			require.NoError(t, err)

			require.Empty(t, adrTableProblems(string(sad), docs),
				"add the ADR to the table of §16, or take its row out")
		})
	}
}
