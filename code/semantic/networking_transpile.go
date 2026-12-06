package semantic

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/evanw/esbuild/pkg/api"
	"github.com/go-sourcemap/sourcemap"
)

// TypeScript evolves faster than the tree-sitter grammar. Inspect executable
// JavaScript when a valid authored file contains newer syntax, and report each
// finding at its source position, including code inside JSX expressions.
func transpiledNetworking(ctx context.Context, path string, body []byte) ([]NetworkFinding, bool, error) {
	loader := api.LoaderTS
	switch strings.ToLower(filepath.Ext(path)) {
	case ".tsx":
		loader = api.LoaderTSX
	case ".jsx", ".js", ".mjs", ".cjs":
		loader = api.LoaderJSX
	}
	result := api.Transform(string(body), api.TransformOptions{Loader: loader, Sourcefile: path, Sourcemap: api.SourceMapExternal, TreeShaking: api.TreeShakingFalse, Target: api.ESNext})
	if len(result.Errors) > 0 {
		problem := result.Errors[0]
		if problem.Location != nil {
			return nil, true, fmt.Errorf("source syntax error at %d:%d", problem.Location.Line, problem.Location.Column+1)
		}
		return nil, true, fmt.Errorf("could not parse %s source", filepath.Ext(path))
	}
	sourceMap, err := sourcemap.Parse(path+".map", result.Map)
	if err != nil {
		return nil, true, fmt.Errorf("read source map: %w", err)
	}
	js, _ := semanticLanguageForExtension(".js")
	findings, err := networkSyntax(ctx, js, path, result.Code)
	if err != nil {
		return nil, true, err
	}
	for i, found := range findings {
		_, _, line, col, ok := sourceMap.Source(int(found.Line), int(found.Column)-1)
		if !ok {
			return nil, true, fmt.Errorf("network finding on generated line %d has no source position", found.Line)
		}
		findings[i].Line, findings[i].Column = uint(line), uint(col+1)
	}
	return findings, true, nil
}
