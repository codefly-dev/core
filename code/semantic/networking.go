package semantic

import (
	"context"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/codefly-dev/core/code"

	sitter "github.com/tree-sitter/go-tree-sitter"
)

const (
	nodeTypeIdentifier = "type_identifier"
	nodeAttribute      = "attribute"
	// NetworkRuleRawCall identifies a direct call to a transport.
	NetworkRuleRawCall = "raw-network-call"
	// NetworkRuleEndpoint identifies a literal used as an endpoint.
	NetworkRuleEndpoint     = "hardcoded-endpoint"
	networkJavaScript       = "javascript"
	networkTypeScript       = "typescript"
	networkPython           = "python"
	networkRust             = "rust"
	networkShell            = "shell"
	nodeString              = "string"
	nodeAssignment          = "assignment"
	nodeFunctionDeclaration = "function_declaration"
	nodeImportStatement     = "import_statement"
	nodeIdentifier          = "identifier"
	nodeVariableDeclarator  = "variable_declarator"
	nodeCallExpression      = "call_expression"
	nodeStringLiteral       = "string_literal"
	jsFetch                 = "fetch"
	httpGetMethod           = "get"
	socketConnectMethod     = "connect"
	jsGlobalFetch           = "globalThis.fetch"
	httpRequestMethod       = "request"
	jsWindowFetch           = "window.fetch"
	endpointURLName         = "url"
)

// NetworkFinding identifies a caller that bypasses the generated service client
// or assigns a literal network endpoint. An endpoint finding contains only the origin, without userinfo, path or query.
type NetworkFinding struct {
	Rule   string
	Symbol string
	Line   uint
	Column uint
}

// Networking inspects a single authored file, including test source. The second
// result reports whether this analyzer recognizes its language.
func (a *Analyzer) Networking(ctx context.Context, path string, body []byte) ([]NetworkFinding, bool, error) {
	ext := strings.ToLower(filepath.Ext(path))
	script, _ := code.ScriptLanguage(body)
	if ext == ".sh" || ext == ".bash" || ext == "" && script == networkShell {
		return shellNetworking(path, body)
	}
	language, ok := semanticLanguageForExtension(ext)
	if !ok && script != "" {
		language, ok = semanticLanguageByName(script)
	}
	if !ok {
		return nil, false, nil
	}
	if language.name == "go" {
		findings, err := goNetworking(path, body)
		return findings, true, err
	}
	findings, err := networkSyntax(ctx, language, path, body)
	if err != nil && ctx.Err() == nil && (language.name == networkTypeScript || language.name == networkJavaScript) {
		return transpiledNetworking(ctx, path, body)
	}
	return findings, true, err
}

func networkSyntax(ctx context.Context, language semanticLanguage, path string, body []byte) ([]NetworkFinding, error) {
	tree, err := parseSyntaxTree(ctx, language.grammar, body)
	if err != nil {
		return nil, err
	}
	defer tree.Close()
	root := tree.RootNode()
	if root.HasError() {
		return nil, fmt.Errorf("%s", treeSitterSyntaxDiagnostic(root))
	}
	bindings, _ := semanticImportBindings(language.name, path, root, body)
	names := map[string]string{}
	for _, binding := range bindings {
		local := binding.Local
		if local == "" {
			local = filepath.Base(binding.Path)
		}
		qualified := binding.Path
		if binding.Member != "" {
			qualified += "." + binding.Member
		}
		names[local] = qualified
	}
	if language.name == networkJavaScript || language.name == networkTypeScript {
		names = jsNetworkNames(root, body)
	}
	var findings []NetworkFinding
	walkSyntax(root, func(n *sitter.Node) {
		rule := ""
		symbol := ""
		if target := rawNetworkCall(language.name, n, body, names); target != "" {
			symbol = target
			rule = NetworkRuleRawCall
		} else if literalNetworkEndpoint(n, body) {
			rule = NetworkRuleEndpoint
			symbol = endpointOrigin(n.Utf8Text(body))
		}
		if rule != "" {
			point := n.StartPosition()
			findings = append(findings, NetworkFinding{Rule: rule, Symbol: symbol, Line: point.Row + 1, Column: point.Column + 1})
		}
	})
	return findings, nil
}

// A continuation on the result of a call is a different operation. The
// semantic index's display name intentionally truncates complex receivers;
// using it here would count fetch(route).then(read) as two network calls.
func networkCallName(n *sitter.Node, body []byte) string {
	var target *sitter.Node
	switch n.Kind() {
	case "call", nodeCallExpression:
		target = n.ChildByFieldName("function")
	case "new_expression":
		target = n.ChildByFieldName("constructor")
	}
	return networkMember(target, body)
}

func networkMember(n *sitter.Node, body []byte) string {
	if n == nil {
		return ""
	}
	switch n.Kind() {
	case nodeIdentifier, "property_identifier", nodeTypeIdentifier, "scoped_identifier":
		return n.Utf8Text(body)
	case "member_expression", nodeAttribute, "subscript_expression":
		base := networkMember(n.ChildByFieldName("object"), body)
		if base == "" {
			return ""
		}
		for _, field := range []string{"property", nodeAttribute, "index"} {
			if part := n.ChildByFieldName(field); part != nil {
				if field == "index" && part.Kind() != nodeString {
					return ""
				}
				return base + "." + strings.Trim(part.Utf8Text(body), "'\"")
			}
		}
	}
	return ""
}

func rawNetworkCall(language string, n *sitter.Node, body []byte, names map[string]string) string {
	name := networkCallName(n, body)
	if name == "" {
		return ""
	}
	head, rest, dotted := strings.Cut(name, ".")
	if resolved, ok := names[head]; ok {
		name = resolved
		if dotted {
			name += "." + rest
		}
	}
	switch language {
	case networkJavaScript, networkTypeScript:
		if jsRawTarget(name) {
			return name
		}
	case networkPython:
		module, method, ok := strings.Cut(name, ".")
		if ok && (module == "requests" || module == "httpx" || module == "aiohttp") {
			switch method {
			case httpRequestMethod, httpGetMethod, "post", "head", "patch", "put", "delete", "options", "Session", "Client", "AsyncClient", "ClientSession":
				return name
			}
		}
		if name == "urllib.request.urlopen" || name == "socket.create_connection" {
			return name
		}
	case networkRust:
		if strings.HasPrefix(name, "reqwest::") || strings.HasPrefix(name, "ureq::") {
			return name
		}
	}
	return ""
}

func literalNetworkEndpoint(n *sitter.Node, body []byte) bool {
	switch n.Kind() {
	case "interpreted_string_literal", "raw_string_literal", nodeString, nodeStringLiteral, "template_string":
	default:
		return false
	}
	value := strings.TrimLeft(n.Utf8Text(body), "'\"\x60")
	if !strings.HasPrefix(value, "https://") && !strings.HasPrefix(value, "http://") && !strings.HasPrefix(value, "wss://") && !strings.HasPrefix(value, "ws://") {
		return false
	}
	// Restrict literal checks to arguments and values explicitly named as
	// endpoints: docs links, package IDs and schema URIs also look like URLs.
	for p := n.Parent(); p != nil; p = p.Parent() {
		var key *sitter.Node
		switch p.Kind() {
		case "arguments", "argument_list":
			call := p.Parent()
			if call == nil {
				return false
			}
			name := semanticCallName(call, body)
			if call.Kind() == "new_expression" {
				if ctor := call.ChildByFieldName("constructor"); ctor != nil {
					name = ctor.Utf8Text(body)
				}
			}
			return endpointName(name) || strings.HasSuffix(name, "Client") || jsRawTarget(name)
		case nodeVariableDeclarator:
			key = p.ChildByFieldName("name")
		case nodeAssignment, "assignment_expression", "short_var_declaration", "assignment_statement":
			key = p.ChildByFieldName("left")
		case "pair", "keyed_element":
			key = p.ChildByFieldName("key")
		case "expression_list", "literal_element", "parenthesized_expression":
			continue
		default:
			return false
		}
		return key != nil && endpointName(key.Utf8Text(body))
	}
	return false
}

func endpointName(name string) bool {
	name = strings.ToLower(strings.Trim(name, "'\""))
	return strings.Contains(name, "endpoint") || strings.HasSuffix(name, "baseurl") || strings.HasSuffix(name, "base_url") || strings.HasSuffix(name, "serverurl") || strings.HasSuffix(name, "server_url") || name == endpointURLName
}

// endpointOrigin omits all user information, paths, queries, and fragments.
func endpointOrigin(text string) string {
	value := strings.Trim(text, "\"'\x60")
	u, err := url.Parse(value)
	if err != nil || u.Hostname() == "" {
		return "literal-endpoint"
	}
	return u.Scheme + "://" + u.Host
}
