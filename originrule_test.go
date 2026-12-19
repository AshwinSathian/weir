package weir

import (
	"go/ast"
	"go/build"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"strings"
	"testing"
)

// P3, CLAUDE.md rule 2: the origin is reached from exactly one place.
// (*Engine).fetch uses safeFetch, safeFetch holds the only Origin.Fetch
// selection and (OriginFunc).Fetch the only call of an OriginFunc value.
//
// The check runs on type information, not names, so aliases do not hide a
// use: a method value in a package-level var, a type assertion to
// OriginFunc called as a function, safeFetch assigned to a variable and any
// other interface whose Fetch has Origin's signature all count. Only this
// package is checked: internal packages cannot import it, so they can reach
// an Origin only through a value this package hands them, and handing one
// over is itself a use counted here.
func TestOriginReachedOnlyThroughFetch(t *testing.T) {
	fset := token.NewFileSet()
	files := parseRootFiles(t, fset)
	info := &types.Info{
		Uses:       map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
		Types:      map[ast.Expr]types.TypeAndValue{},
	}
	// The source importer reads build.Default. Type-checking needs no cgo,
	// and with it on, net fails to import where no C compiler targets
	// GOARCH (the 386 job in CI).
	cgo := build.Default.CgoEnabled
	build.Default.CgoEnabled = false
	defer func() { build.Default.CgoEnabled = cgo }()
	conf := types.Config{Importer: importer.ForCompiler(fset, "source", nil)}
	pkg, err := conf.Check("github.com/AshwinSathian/weir", fset, files, info)
	if err != nil {
		t.Fatalf("type-check: %v", err)
	}
	origin := pkg.Scope().Lookup("Origin").Type().Underlying().(*types.Interface)
	fetchSig := origin.Method(0).Type().(*types.Signature)
	originFunc := pkg.Scope().Lookup("OriginFunc").Type()
	safeFetch := pkg.Scope().Lookup("safeFetch")

	var fetches, calls, safes int
	for _, f := range files {
		where := enclosingFuncs(f)
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.SelectorExpr:
				// Calls, method values and method expressions alike.
				sel := info.Selections[x]
				if sel == nil || x.Sel.Name != "Fetch" {
					break
				}
				if sig, ok := sel.Obj().Type().(*types.Signature); ok && sameParams(sig, fetchSig) {
					fetches++
					if w := where(x.Pos()); w != "safeFetch" {
						t.Errorf("%s: Fetch selected in %s, want only safeFetch", fset.Position(x.Pos()), w)
					}
				}
			case *ast.CallExpr:
				// A method call is judged by the Fetch case above.
				if se, ok := x.Fun.(*ast.SelectorExpr); ok && info.Selections[se] != nil && info.Selections[se].Kind() == types.MethodVal {
					break
				}
				tv := info.Types[x.Fun]
				if tv.IsType() || tv.Type == nil || !types.Identical(tv.Type.Underlying(), originFunc.Underlying()) {
					break
				}
				calls++
				if w := where(x.Pos()); w != "(OriginFunc).Fetch" {
					t.Errorf("%s: OriginFunc-shaped value called in %s, want only (OriginFunc).Fetch", fset.Position(x.Pos()), w)
				}
			case *ast.Ident:
				if info.Uses[x] != safeFetch {
					break
				}
				safes++
				if w := where(x.Pos()); w != "(*Engine).fetch" {
					t.Errorf("%s: safeFetch used in %s, want only (*Engine).fetch", fset.Position(x.Pos()), w)
				}
			}
			return true
		})
	}
	if fetches != 1 || calls != 1 || safes != 1 {
		t.Errorf("Fetch selections = %d, OriginFunc calls = %d, safeFetch uses = %d; want 1, 1, 1", fetches, calls, safes)
	}
}

func parseRootFiles(t *testing.T, fset *token.FileSet) []*ast.File {
	t.Helper()
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var files []*ast.File
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	return files
}

// enclosingFuncs maps a position to the name of the top-level function
// holding it: "fetch" with an *Engine receiver reads "(*Engine).fetch", and
// a package-level declaration reads "package level".
func enclosingFuncs(f *ast.File) func(token.Pos) string {
	return func(p token.Pos) string {
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || p < fd.Pos() || p >= fd.End() {
				continue
			}
			if fd.Recv == nil || len(fd.Recv.List) == 0 {
				return fd.Name.Name
			}
			return "(" + types.ExprString(fd.Recv.List[0].Type) + ")." + fd.Name.Name
		}
		return "package level"
	}
}

// sameParams compares signatures without their receivers.
func sameParams(a, b *types.Signature) bool {
	return types.Identical(
		types.NewSignatureType(nil, nil, nil, a.Params(), a.Results(), a.Variadic()),
		types.NewSignatureType(nil, nil, nil, b.Params(), b.Results(), b.Variadic()))
}
