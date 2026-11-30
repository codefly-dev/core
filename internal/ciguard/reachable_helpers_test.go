package ciguard

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Reachability starts at test entry points and init, and follows resolved Go
// objects through declarations. Dead cycles do not create roots; a local or
// field with the same spelling is not a use of a package helper. Methods of a
// reached type are conservatively reached too, for interface dispatch.
func TestEveryHelperInThisPackageIsReachable(t *testing.T) {
	sources, err := filepath.Glob(filepath.Join(repoRoot(t), "internal/ciguard/*.go"))
	require.NoError(t, err)
	fset := token.NewFileSet()
	var files []*ast.File
	for _, source := range sources {
		file, err := parser.ParseFile(fset, source, nil, parser.SkipObjectResolution)
		require.NoError(t, err)
		files = append(files, file)
	}
	unreached := unreachableDeclarations(t, fset, files)
	require.Empty(t, unreached, "unreachable ciguard declarations: %s; make them load-bearing or remove them and their promises", strings.Join(unreached, ", "))
}

// opaqueImporter answers every import with an empty package. Reachability is
// about this package's own objects, which go/types resolves without knowing
// what an imported name is: it still checks the arguments and function
// literals handed to a call it cannot type. Compiling export data for every
// import took ten seconds and proved nothing more.
type opaqueImporter struct{}

func (opaqueImporter) Import(path string) (*types.Package, error) {
	return types.NewPackage(path, filepath.Base(path)), nil
}

// unreachableDeclarations names the package-level functions and values no
// test entry point reaches. The errors go/types reports are the imported names
// opaqueImporter cannot resolve, and are expected: the package itself
// compiles, or this test would not be running.
func unreachableDeclarations(t *testing.T, fset *token.FileSet, files []*ast.File) []string {
	t.Helper()
	info := &types.Info{Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}}
	conf := types.Config{Importer: opaqueImporter{}, Error: func(error) {}}
	pkg, _ := conf.Check("ciguard", fset, files, info)
	require.NotNil(t, pkg)
	nodes := map[types.Object]ast.Node{}
	report := map[types.Object]bool{}
	roots := map[types.Object]bool{}
	methods := map[types.Object][]types.Object{}
	for _, file := range files {
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				obj := info.Defs[d.Name]
				nodes[obj] = d
				if d.Recv == nil {
					if isTestEntryPoint(d.Name.Name) || d.Name.Name == "init" {
						roots[obj] = true
					} else {
						report[obj] = true
					}
				} else {
					recv := obj.Type().(*types.Signature).Recv().Type()
					if pointer, ok := recv.(*types.Pointer); ok {
						recv = pointer.Elem()
					}
					if named, ok := recv.(*types.Named); ok {
						methods[named.Obj()] = append(methods[named.Obj()], obj)
					}
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch value := spec.(type) {
					case *ast.ValueSpec:
						for _, name := range value.Names {
							if name.Name != "_" {
								obj := info.Defs[name]
								nodes[obj] = value
								report[obj] = true
							}
						}
					case *ast.TypeSpec:
						nodes[info.Defs[value.Name]] = value
					}
				}
			}
		}
	}
	edges := map[types.Object][]types.Object{}
	for obj, node := range nodes {
		ast.Inspect(node, func(n ast.Node) bool {
			if ident, ok := n.(*ast.Ident); ok {
				if used := info.Uses[ident]; used != nil && used.Pkg() == pkg {
					edges[obj] = append(edges[obj], used)
				}
			}
			return true
		})
		edges[obj] = append(edges[obj], methods[obj]...)
	}
	var visit func(types.Object)
	seen := map[types.Object]bool{}
	visit = func(obj types.Object) {
		if seen[obj] {
			return
		}
		seen[obj] = true
		for _, dep := range edges[obj] {
			visit(dep)
		}
	}
	for root := range roots {
		visit(root)
	}
	var dead []string
	for obj := range report {
		if !seen[obj] {
			dead = append(dead, obj.Name())
		}
	}
	sort.Strings(dead)
	return dead
}

func isTestEntryPoint(name string) bool {
	for _, prefix := range []string{"Test", "Benchmark", "Fuzz", "Example"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func TestReachabilityDoesNotCountDeadCyclesOrShadowedNames(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "probe.go", `package probe
func deadA(){deadB()}
func deadB(){deadA(); deadLeaf()}
func deadLeaf(){}
func shadowed(){}
func fieldOnly(){}
var deadValue = deadA
var liveValue = live
func live(){}
func TestRoot(){shadowed:=1;_ = shadowed; s:=struct{fieldOnly int}{fieldOnly:2};_ = s.fieldOnly;liveValue()}
`, parser.SkipObjectResolution)
	require.NoError(t, err)
	require.Equal(t, []string{"deadA", "deadB", "deadLeaf", "deadValue", "fieldOnly", "shadowed"}, unreachableDeclarations(t, fset, []*ast.File{file}))
}
