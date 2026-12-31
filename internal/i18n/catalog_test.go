package i18n

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const accents = "ěščřžýáíéúůťďňĚŠČŘŽÝÁÍÉÚŮŤĎŇ"

var (
	action   = regexp.MustCompile(`\{\{[^{}]*\}\}`)
	tag      = regexp.MustCompile(`<[^<>]*>`)
	letters  = regexp.MustCompile(`\pL{2,}`)
	attrText = regexp.MustCompile(`(?:placeholder|title|aria-label|alt|content)="[^"]*\pL{2,}`)
	verbs    = regexp.MustCompile(`%[-+#0-9.\[\]]*[a-zA-Z]|\{\{[^{}]*\}\}`)
)

type text struct{ Part, Where, Czech string }

// texts collects what the interface says: literals of the Go code, texts of
// field descriptions and lines of the page templates and scripts.
func texts(t *testing.T) []text {
	var out []text
	root := "../.."
	add := func(part, where, s string) { out = append(out, text{part, where, s}) }
	walk := func(dir string, visit func(p string)) {
		if err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				visit(p)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	gofile := func(p string) {
		rel, _ := filepath.Rel(root, p)
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") || strings.Contains(p, "/czech/") ||
			strings.Contains(p, "/i18n/") || strings.Contains(p, "/famtest/") || strings.HasSuffix(p, "worker/yamlunits.go") {
			return
		}
		set := token.NewFileSet()
		f, err := parser.ParseFile(set, p, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		part := strings.Split(filepath.ToSlash(rel), "/")[1]
		where := func(n ast.Node) string { return rel + ":" + strconv.Itoa(set.Position(n.Pos()).Line) }
		tags, inT := map[*ast.BasicLit]bool{}, map[*ast.BasicLit]bool{}
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.Field:
				if x.Tag != nil {
					tags[x.Tag] = true
					raw, _ := strconv.Unquote(x.Tag.Value)
					if d := reflect.StructTag(raw).Get("desc"); d != "" {
						add(part, where(x), d)
					}
				}
			case *ast.CaseClause:
				for _, e := range x.List {
					if l, ok := e.(*ast.BasicLit); ok {
						tags[l] = true
					}
				}
			case *ast.CallExpr:
				if s, ok := x.Fun.(*ast.SelectorExpr); ok && len(x.Args) == 1 {
					if l, ok := x.Args[0].(*ast.BasicLit); ok && s.Sel.Name == "T" {
						inT[l] = true
					}
				}
			case *ast.BasicLit:
				if x.Kind != token.STRING || tags[x] {
					return true
				}
				s, _ := strconv.Unquote(x.Value)
				if inT[x] || strings.ContainsAny(s, accents) && !strings.Contains(s, " THEN ") && !strings.Contains(s, "UPDATE ") {
					add(part, where(x), s)
				}
			}
			return true
		})
	}
	walk("internal", gofile)
	walk("cmd/hubd", gofile)
	walk("internal", func(p string) {
		ext := filepath.Ext(p)
		if (ext != ".html" || !strings.Contains(p, "/templates/")) && (ext != ".js" || !strings.Contains(p, "/static/")) {
			return
		}
		rel, _ := filepath.Rel(root, p)
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(raw), "\n") {
			line = strings.TrimSpace(line)
			bare := tag.ReplaceAllString(action.ReplaceAllString(line, ""), "")
			if strings.ContainsAny(line, accents) || ext == ".html" && (letters.MatchString(bare) || attrText.MatchString(line)) {
				add("templates", rel+":"+strconv.Itoa(i+1), line)
			}
		}
	})
	return out
}

// Every text has its English one, with the same placeholders in the same order.
// With I18N_MISSING=DIR the missing ones are written there, a file per part.
func TestEnglishIsComplete(t *testing.T) {
	all, err := read()
	if err != nil {
		t.Fatal(err)
	}
	missing, seen, n := map[string][]text{}, map[string]bool{}, 0
	for _, x := range texts(t) {
		en, ok := all[x.Czech]
		if !ok {
			if !seen[x.Czech] {
				missing[x.Part] = append(missing[x.Part], x)
				n++
			}
			seen[x.Czech] = true
			continue
		}
		// A page may order its parts anew; arguments of a format may not.
		a, b := verbs.FindAllString(x.Czech, -1), verbs.FindAllString(en, -1)
		if x.Part == "templates" {
			slices.Sort(a)
			slices.Sort(b)
		}
		if !slices.Equal(a, b) {
			t.Errorf("%s: placeholders differ: %q, %q", x.Where, x.Czech, en)
		}
	}
	if dir := os.Getenv("I18N_MISSING"); dir != "" {
		for part, rows := range missing {
			raw, _ := json.MarshalIndent(rows, "", " ")
			if err := os.WriteFile(filepath.Join(dir, part+".json"), raw, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if n > 0 {
		t.Errorf("%d texts without English; list them with I18N_MISSING=DIR", n)
	}
}
