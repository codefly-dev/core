package semantic

import (
	"strings"

	sitter "github.com/tree-sitter/go-tree-sitter"
)

// Record ECMAScript module bindings so an HTTP function renamed on import is
// checked the same way as its original spelling. Server exports in these
// modules remain usable.
func jsNetworkNames(root *sitter.Node, body []byte) map[string]string {
	names := map[string]string{}
	walkSyntax(root, func(n *sitter.Node) {
		switch n.Kind() {
		case nodeFunctionDeclaration:
			name := n.ChildByFieldName("name")
			if name != nil && n.Parent().Kind() == "program" {
				names[name.Utf8Text(body)] = "local"
			}
		case nodeImportStatement:
			src := n.ChildByFieldName("source")
			if src == nil {
				return
			}
			module := strings.Trim(src.Utf8Text(body), "'\x22")
			walkSyntax(n, func(binding *sitter.Node) {
				switch binding.Kind() {
				case "import_clause", "namespace_import":
					id := binding.NamedChild(0)
					if id != nil && id.Kind() == nodeIdentifier {
						names[id.Utf8Text(body)] = module
					}
				case "import_specifier":
					orig := binding.ChildByFieldName("name")
					if orig == nil {
						return
					}
					loc := binding.ChildByFieldName("alias")
					if loc == nil {
						loc = orig
					}
					names[loc.Utf8Text(body)] = module + "." + orig.Utf8Text(body)
				}
			})
		case nodeVariableDeclarator:
			lhs, rhs := n.ChildByFieldName("name"), n.ChildByFieldName("value")
			if lhs == nil || rhs == nil || lhs.Kind() != nodeIdentifier {
				return
			}
			target := rhs.Utf8Text(body)
			if rhs.Kind() == nodeCallExpression && semanticCallName(rhs, body) == "require" {
				target = firstStringLiteral(rhs, body)
			}
			if target == jsFetch || target == jsGlobalFetch || target == jsWindowFetch || target == "http" || target == "https" || strings.HasPrefix(target, "node:") {
				names[lhs.Utf8Text(body)] = target
			}
		}
	})
	return names
}

func jsRawTarget(name string) bool {
	switch name {
	case jsFetch, jsWindowFetch, "self.fetch", jsGlobalFetch, "XMLHttpRequest", "WebSocket", "EventSource", "navigator.sendBeacon", "node-fetch", "cross-fetch":
		return true
	}
	module, method, _ := strings.Cut(name, ".")
	switch strings.TrimPrefix(module, "node:") {
	case "http", "https", "http2":
		return method == httpRequestMethod || method == httpGetMethod || method == socketConnectMethod
	case "net", "tls":
		return method == socketConnectMethod || method == "createConnection"
	case "axios", "ky", "got", "superagent", "undici":
		switch method {
		case "", jsFetch, httpRequestMethod, httpGetMethod, "head", "post", "put", "patch", "delete", "stream", socketConnectMethod, "create", "Agent", "Client", "Pool":
			return true
		}
	}
	return false
}
