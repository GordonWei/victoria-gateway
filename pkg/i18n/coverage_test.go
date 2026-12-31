package i18n

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// extraKeys are looked up through a named constant rather than a
// literal, so the call-site scan below can't see them.
var extraKeys = []string{
	"\n…（訊息過長，已截斷；完整內容見 log／issue）", // pkg/notify truncationMarker
}

// repoKeys reads every non-test Go file in the repo and returns the zh-TW
// keys it looks up: the literal second argument of each i18n.T/Tf call,
// and the Snippets of every literal in a newPageTemplates source.
func repoKeys(t *testing.T) []string {
	t.Helper()
	root := filepath.Join("..", "..")
	set := map[string]bool{}
	for _, k := range extraKeys {
		set[k] = true
	}
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); path != root && (strings.HasPrefix(name, ".") || name == "vendor" || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			// Page fragments shared between templates are consts named
			// *Section, concatenated into a newPageTemplates source.
			if spec, ok := n.(*ast.ValueSpec); ok && len(spec.Names) == 1 && strings.HasSuffix(spec.Names[0].Name, "Section") && len(spec.Values) == 1 {
				if lit, ok := spec.Values[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
					src, err := strconv.Unquote(lit.Value)
					if err != nil {
						t.Fatalf("%s: %v", fset.Position(lit.Pos()), err)
					}
					for _, k := range Snippets(src) {
						set[k] = true
					}
				}
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch fn := call.Fun.(type) {
			case *ast.SelectorExpr:
				if id, ok := fn.X.(*ast.Ident); ok && id.Name == "i18n" && (fn.Sel.Name == "T" || fn.Sel.Name == "Tf") && len(call.Args) >= 2 {
					if lit, ok := call.Args[1].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						s, err := strconv.Unquote(lit.Value)
						if err != nil {
							t.Fatalf("%s: %v", fset.Position(lit.Pos()), err)
						}
						set[s] = true
					}
				}
			case *ast.Ident:
				if fn.Name == "newPageTemplates" && len(call.Args) == 2 {
					ast.Inspect(call.Args[1], func(n ast.Node) bool {
						if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
							s, err := strconv.Unquote(lit.Value)
							if err != nil {
								t.Fatalf("%s: %v", fset.Position(lit.Pos()), err)
							}
							for _, k := range Snippets(s) {
								set[k] = true
							}
						}
						return true
					})
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// TestTablesCoverEveryCall is what stops a new zh-TW string from quietly
// showing up untranslated in zh-CN or en: every key the code looks up must
// be in both tables, and every table entry must still be looked up.
func TestTablesCoverEveryCall(t *testing.T) {
	keys := repoKeys(t)
	if len(keys) < 50 {
		t.Fatalf("found only %d keys; the call-site scan is probably broken", len(keys))
	}
	used := map[string]bool{}
	for _, k := range keys {
		used[k] = true
	}
	for _, lang := range []string{ZhCN, EN} {
		for _, k := range Missing(lang, keys...) {
			t.Errorf("%s table has no entry for %q", lang, k)
		}
		for k := range table(lang) {
			if !used[k] {
				t.Errorf("%s table entry %q is not used anywhere", lang, k)
			}
		}
	}
}
