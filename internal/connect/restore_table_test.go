package connect

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"familyhub/internal/db/dbtest"
)

// What a restore does with a column is decided, not left to chance: every column
// of the mcp_* tables has a row in docs/recovery.md with a value for
// each kind of restore. scripts/hub.d/carry.sh and data.sh follow that table.
func TestEveryMCPColumnIsClassifiedForRestore(t *testing.T) {
	raw, err := os.ReadFile("../../docs/recovery.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, found := strings.Cut(string(raw), "\n## MCP servers after a restore\n")
	section, _, _ = strings.Cut(section, "\n## ")
	if !found {
		t.Fatal("the section is gone")
	}
	cases := []string{"same installation", "other installation", "unreadable", "after compromise"}
	table, classified := "", map[string]bool{}
	marker, name := regexp.MustCompile(`\*\*(mcp_[a-z_]+)\*\*`), regexp.MustCompile("`([a-z_]+)`")
	header := false
	for line := range strings.Lines(section) {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "|") || strings.HasPrefix(line, "|---") {
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
		}
		if !header {
			header = true
			if !slices.Equal(cells[1:], cases) {
				t.Fatal("cases of the table", cells[1:])
			}
			continue
		}
		if len(cells) != len(cases)+1 || slices.Contains(cells, "") {
			t.Error("a case is not filled in:", line)
			continue
		}
		if m := marker.FindStringSubmatch(cells[0]); m != nil {
			table = m[1]
		}
		for _, m := range name.FindAllStringSubmatch(cells[0], -1) {
			classified[table+"."+m[1]] = true
		}
	}
	rows, err := dbtest.New(t).Query(ctx, `SELECT table_name || '.' || column_name FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name LIKE 'mcp\_%' ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	columns := 0
	for rows.Next() {
		var column string
		if err := rows.Scan(&column); err != nil {
			t.Fatal(err)
		}
		columns++
		if !classified[column] {
			t.Error("not classified:", column)
		}
	}
	if rows.Err() != nil || columns < 60 {
		t.Fatal("columns", columns, rows.Err())
	}
}
