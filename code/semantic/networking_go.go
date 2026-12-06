package semantic

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"go/version"
	"path"
	"strconv"
	"strings"
)

// Inspect Go declarations without executing module selection, build scripts,
// or downloads for the repository under inspection. The type checker's scope
// links identify local declarations even when external symbols are unresolved.
type networkGoScope struct {
	info         types.Info
	initializers map[types.Object]ast.Expr
}

type importNames map[string]*types.Package

func (known importNames) Import(importPath string) (*types.Package, error) {
	if pkg := known[importPath]; pkg != nil {
		return pkg, nil
	}
	name := path.Base(importPath)
	if strings.HasPrefix(name, "v") && version.IsValid("go"+strings.TrimPrefix(name, "v")) {
		name = path.Base(path.Dir(importPath))
	}
	pkg := types.NewPackage(importPath, name)
	pkg.MarkComplete()
	known[importPath] = pkg
	return pkg, nil
}
func goNetworking(filename string, source []byte) ([]NetworkFinding, error) {
	positions := token.NewFileSet()
	file, err := parser.ParseFile(positions, filename, source, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	scope := networkGoScope{info: types.Info{Uses: map[*ast.Ident]types.Object{}, Defs: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{}}, initializers: map[types.Object]ast.Expr{}}
	config := types.Config{Importer: importNames{}, Error: func(error) {}}
	// Local scopes and initializers are the evidence. Unresolved dependencies
	// are expected because caller packages need not be installed on this host.
	_, _ = config.Check(file.Name.Name, positions, []*ast.File{file}, &scope.info)
	ast.Inspect(file, func(n ast.Node) bool {
		switch decl := n.(type) {
		case *ast.Field:
			for _, name := range decl.Names {
				scope.initializers[scope.info.Defs[name]] = decl.Type
			}
		case *ast.AssignStmt:
			for i, lhs := range decl.Lhs {
				if id, ok := lhs.(*ast.Ident); ok && i < len(decl.Rhs) {
					scope.initializers[scope.info.Defs[id]] = decl.Rhs[i]
				}
			}
		case *ast.ValueSpec:
			for i, id := range decl.Names {
				rhs := decl.Type
				if rhs == nil && i < len(decl.Values) {
					rhs = decl.Values[i]
				}
				scope.initializers[scope.info.Defs[id]] = rhs
			}
		case *ast.TypeSpec:
			scope.initializers[scope.info.Defs[decl.Name]] = decl.Type
		}
		return true
	})
	delete(scope.initializers, nil)
	var calls []NetworkFinding
	ast.Inspect(file, func(n ast.Node) bool {
		add := func(rule, symbol string, pos token.Pos) {
			loc := positions.Position(pos)
			calls = append(calls, NetworkFinding{Rule: rule, Symbol: symbol, Line: uint(loc.Line), Column: uint(loc.Column)})
		}
		literal := func(e ast.Expr) {
			if origin, ok := goLiteralEndpoint(e); ok {
				add(NetworkRuleEndpoint, origin, e.Pos())
			}
		}
		assigned := func(name ast.Expr, e ast.Expr) {
			if endpointName(goIdentifier(name)) {
				literal(e)
			}
		}
		switch node := n.(type) {
		case *ast.CallExpr:
			target := scope.value(node.Fun, map[types.Object]bool{})
			raw := rawGoTarget(target)
			if raw {
				add(NetworkRuleRawCall, target, node.Pos())
			}
			name := goIdentifier(node.Fun)
			if raw || endpointName(name) || strings.HasSuffix(name, "Client") {
				for _, arg := range node.Args {
					literal(arg)
				}
			}
		case *ast.ValueSpec:
			for i, name := range node.Names {
				if i < len(node.Values) {
					assigned(name, node.Values[i])
				}
			}
		case *ast.AssignStmt:
			for i, name := range node.Lhs {
				if i < len(node.Rhs) {
					assigned(name, node.Rhs[i])
				}
			}
		case *ast.KeyValueExpr:
			assigned(node.Key, node.Value)
		}
		return true
	})
	return calls, nil
}

func goIdentifier(expr ast.Expr) string {
	switch n := expr.(type) {
	case *ast.Ident:
		return n.Name
	case *ast.SelectorExpr:
		return n.Sel.Name
	}
	return ""
}

func goLiteralEndpoint(arg ast.Expr) (string, bool) {
	s, ok := arg.(*ast.BasicLit)
	if !ok || s.Kind != token.STRING {
		return "", false
	}
	value, err := strconv.Unquote(s.Value)
	if err != nil || (!strings.HasPrefix(value, "https://") && !strings.HasPrefix(value, "http://")) {
		return "", false
	}
	return endpointOrigin(value), true
}

func (s *networkGoScope) value(expr ast.Expr, seen map[types.Object]bool) string {
	switch n := expr.(type) {
	case *ast.Ident:
		obj := s.info.Uses[n]
		if imported, ok := obj.(*types.PkgName); ok {
			return imported.Imported().Path()
		}
		if obj != nil && !seen[obj] {
			seen[obj] = true
			return s.value(s.initializers[obj], seen)
		}
	case *ast.CompositeLit:
		return s.value(n.Type, seen)
	case *ast.StarExpr:
		return s.value(n.X, seen)
	case *ast.ParenExpr:
		return s.value(n.X, seen)
	case *ast.UnaryExpr:
		if n.Op == token.AND {
			return s.value(n.X, seen)
		}
	case *ast.SelectorExpr:
		if sel := s.info.Selections[n]; sel != nil {
			if field := s.initializers[sel.Obj()]; field != nil {
				return s.value(field, seen)
			}
		}
		if base := s.value(n.X, seen); base != "" {
			return base + "." + n.Sel.Name
		}
	}
	return ""
}

func rawGoTarget(target string) bool {
	switch target {
	case "net/http.Get", "net/http.Head", "net/http.Post", "net/http.PostForm", "net/http.NewRequest", "net/http.NewRequestWithContext",
		"net/http.Client.Do", "net/http.Client.Get", "net/http.Client.Head", "net/http.Client.Post", "net/http.Client.PostForm",
		"net/http.DefaultClient.Do", "net/http.DefaultClient.Get", "net/http.DefaultClient.Head", "net/http.DefaultClient.Post", "net/http.DefaultClient.PostForm",
		"net/http.RoundTripper.RoundTrip", "net/http.Transport.RoundTrip", "net/http.DefaultTransport.RoundTrip",
		"net.Dial", "net.DialTimeout", "net.Dialer.Dial", "net.Dialer.DialContext", "google.golang.org/grpc.Dial", "google.golang.org/grpc.DialContext", "google.golang.org/grpc.NewClient":
		return true
	}
	return false
}
