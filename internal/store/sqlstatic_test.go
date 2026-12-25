package store

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// TestNoInterpolatedSQL reads the source of every non-test package and fails if
// SQL text passed to pgx is built from anything but string constants and
// placeholder numbers. The fuzz targets show today's queries are safe; this
// stops a new one from being assembled out of a value.
func TestNoInterpolatedSQL(t *testing.T) {
	fset := token.NewFileSet()
	packages := map[string][]*ast.File{}
	for _, root := range []string{"../../internal", "../../cmd"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			file, err := parser.ParseFile(fset, path, nil, 0)
			packages[filepath.Dir(path)] = append(packages[filepath.Dir(path)], file)
			return err
		})
		if err != nil {
			t.Fatalf("parse %s: %v", root, err)
		}
	}
	calls := 0
	for _, files := range packages {
		n, problems := checkSQL(fset, files)
		calls += n
		for _, p := range problems {
			t.Error(p)
		}
	}
	// Guards against the check silently matching nothing after a refactor.
	if calls < 20 {
		t.Errorf("found only %d SQL calls; has the store stopped using Exec/Query/QueryRow?", calls)
	}
}

// TestCheckSQLFlagsInterpolation keeps the checker itself honest.
func TestCheckSQLFlagsInterpolation(t *testing.T) {
	const src = `package p
const table = "SELECT 1"
var mutable = "SELECT 1"
func f(v string) {
	args := []any{}
	q := "SELECT 1"
	%s
	pool.Query(ctx, %s, args...)
}`
	for _, c := range []struct {
		stmt, arg string
		safe      bool
	}{
		{"", "`SELECT 1`", true},
		{"", "table", true},
		{"", "table + ` LIMIT 1`", true},
		{"q += ` LIMIT $` + strconv.Itoa(len(args)+1)", "q", true},
		{"", "v", false},
		{"", "mutable", false},
		{"", "`SELECT ` + v", false},
		{"", "fmt.Sprintf(`SELECT %s`, v)", false},
		{"", "strconv.Itoa(n)", false},
		{"q += v", "q", false},
		{"q = strings.Join(vs, v)", "q", false},
		{"q, err := build(v)", "q", false},
		{"table := v", "table", false},
		{"var w = v", "w", false},
		{"p := &q", "q", false},
		{"for _, q = range vs {}", "q", false},
	} {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "src.go", strings.Replace(strings.Replace(src, "%s", c.stmt, 1), "ctx, %s", "ctx, "+c.arg, 1), 0)
		if err != nil {
			t.Fatalf("%+v: %v", c, err)
		}
		calls, problems := checkSQL(fset, []*ast.File{file})
		if calls != 1 || (len(problems) == 0) != c.safe {
			t.Errorf("%+v: %d calls, problems %v", c, calls, problems)
		}
	}
}

// checkSQL finds the pgx query calls in one package and describes each whose SQL
// is not provably constant. It is conservative: SQL reaching a call in a shape
// it does not recognize, a function parameter included, is a problem.
func checkSQL(fset *token.FileSet, files []*ast.File) (calls int, problems []string) {
	consts := map[string]bool{}
	for _, file := range files {
		for _, decl := range file.Decls {
			if gen, ok := decl.(*ast.GenDecl); ok && gen.Tok == token.CONST {
				for _, spec := range gen.Specs {
					for _, name := range spec.(*ast.ValueSpec).Names {
						consts[name.Name] = true
					}
				}
			}
		}
	}
	for _, file := range files {
		for _, decl := range file.Decls {
			assigned, tainted := localValues(decl)
			ast.Inspect(decl, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				// pgx takes the SQL second, after the context, in all of these.
				// url.URL.Query takes no arguments and so does not match.
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || len(call.Args) < 2 {
					return true
				}
				sql := call.Args[1]
				switch sel.Sel.Name {
				case "Exec", "Query", "QueryRow":
				case "Prepare": // (ctx, name, sql)
					sql = call.Args[len(call.Args)-1]
				default:
					return true
				}
				calls++
				if !constantSQL(sql, consts, assigned, tainted, map[string]bool{}) {
					problems = append(problems, fmt.Sprintf("%s: SQL passed to %s is not built only from constants", fset.Position(call.Pos()), sel.Sel.Name))
				}
				return true
			})
		}
	}
	return calls, problems
}

// localValues collects every expression assigned to each identifier inside decl.
// An identifier set in a way that cannot be traced is reported as tainted.
func localValues(decl ast.Decl) (assigned map[string][]ast.Expr, tainted map[string]bool) {
	assigned, tainted = map[string][]ast.Expr{}, map[string]bool{}
	taint := func(e ast.Expr) {
		if id, ok := e.(*ast.Ident); ok {
			tainted[id.Name] = true
		}
	}
	fn, ok := decl.(*ast.FuncDecl)
	if !ok {
		return assigned, tainted
	}
	ast.Inspect(fn, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.Field: // parameters, results and the receiver
			for _, name := range n.Names {
				taint(name)
			}
		case *ast.AssignStmt:
			for i, lhs := range n.Lhs {
				id, ok := lhs.(*ast.Ident)
				if !ok {
					continue
				}
				if len(n.Lhs) != len(n.Rhs) {
					taint(id)
					continue
				}
				assigned[id.Name] = append(assigned[id.Name], n.Rhs[i])
			}
		case *ast.ValueSpec:
			for i, name := range n.Names {
				if i < len(n.Values) {
					assigned[name.Name] = append(assigned[name.Name], n.Values[i])
				}
			}
		case *ast.RangeStmt:
			taint(n.Key)
			taint(n.Value)
		case *ast.UnaryExpr:
			if n.Op == token.AND {
				taint(n.X)
			}
		}
		return true
	})
	return assigned, tainted
}

func constantSQL(e ast.Expr, consts map[string]bool, assigned map[string][]ast.Expr, tainted, visiting map[string]bool) bool {
	switch e := e.(type) {
	case *ast.BasicLit:
		return e.Kind == token.STRING
	case *ast.ParenExpr:
		return constantSQL(e.X, consts, assigned, tainted, visiting)
	case *ast.BinaryExpr:
		return e.Op == token.ADD &&
			constantSQL(e.X, consts, assigned, tainted, visiting) &&
			constantSQL(e.Y, consts, assigned, tainted, visiting)
	case *ast.Ident:
		if tainted[e.Name] {
			return false
		}
		values, local := assigned[e.Name]
		if !local {
			return consts[e.Name]
		}
		if visiting[e.Name] {
			return true // q = q + ...: the other operands decide
		}
		visiting[e.Name] = true
		defer delete(visiting, e.Name)
		for _, v := range values {
			if !constantSQL(v, consts, assigned, tainted, visiting) {
				return false
			}
		}
		return true
	case *ast.CallExpr:
		return isPlaceholderNumber(e)
	}
	return false
}

// isPlaceholderNumber matches strconv.Itoa(len(args)+1), the one computed
// fragment the paginated queries use, to number their next $n placeholder.
func isPlaceholderNumber(call *ast.CallExpr) bool {
	fn, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || fn.Sel.Name != "Itoa" || len(call.Args) != 1 {
		return false
	}
	if pkg, ok := fn.X.(*ast.Ident); !ok || pkg.Name != "strconv" {
		return false
	}
	sum, ok := call.Args[0].(*ast.BinaryExpr)
	if !ok || sum.Op != token.ADD {
		return false
	}
	length, ok := sum.X.(*ast.CallExpr)
	if !ok {
		return false
	}
	name, ok := length.Fun.(*ast.Ident)
	one, isLit := sum.Y.(*ast.BasicLit)
	return ok && name.Name == "len" && isLit && one.Value == "1"
}
