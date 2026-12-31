package oauth

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Real paths contain invite and approval tokens; logs may name only the route.
func TestLogsNeverContainRequestPaths(t *testing.T) {
	bad := regexp.MustCompile(`slog\..*(URL\.Path|RequestURI|URL\.String\(\)|RawQuery)`)
	for _, root := range []string{"..", "../../cmd"} {
		err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			raw, err := os.ReadFile(p)
			if m := bad.Find(raw); m != nil {
				t.Errorf("%s: %s", p, m)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
