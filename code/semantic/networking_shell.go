package semantic

import (
	"bytes"
	"path/filepath"

	"mvdan.cc/sh/v3/syntax"
)

func shellNetworking(path string, body []byte) ([]NetworkFinding, bool, error) {
	f, err := syntax.NewParser().Parse(bytes.NewReader(body), path)
	if err != nil {
		return nil, true, err
	}
	var result []NetworkFinding
	syntax.Walk(f, func(node syntax.Node) bool {
		cmd, ok := node.(*syntax.CallExpr)
		if !ok || len(cmd.Args) == 0 {
			return true
		}
		name := filepath.Base(cmd.Args[0].Lit())
		if name == "curl" || name == "wget" || name == "httpie" || name == "grpcurl" {
			p := cmd.Pos()
			result = append(result, NetworkFinding{Rule: NetworkRuleRawCall, Symbol: name, Line: uint(p.Line()), Column: uint(p.Col())})
		}
		return true
	})
	return result, true, nil
}
