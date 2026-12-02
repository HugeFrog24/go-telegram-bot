package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// main hardens the process (hardenProcess: its umask and its dumpable flag)
// before it makes or opens anything: after the sandbox helper's dispatch
// and the loggers, and before the database (initDB) and the configs
// (loadConfigDir). main itself cannot run in a test, so this reads its
// source: the order of those calls in main's body (Task 8 round 2, V7).
func TestMain_HardensBeforeItOpensAnything(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", nil, 0)
	require.NoError(t, err)
	var body *ast.BlockStmt
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "main" && fn.Recv == nil {
			body = fn.Body
		}
	}
	require.NotNil(t, body, "func main")
	// first is where main first calls each function, by its source position.
	first := map[string]token.Pos{}
	ast.Inspect(body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if id, ok := call.Fun.(*ast.Ident); ok {
				if _, seen := first[id.Name]; !seen {
					first[id.Name] = call.Pos()
				}
			}
		}
		return true
	})
	for _, name := range []string{"runMediaSandbox", "initLoggers", "hardenProcess", "initDB", "loadConfigDir"} {
		require.Contains(t, first, name, "main calls %s", name)
	}
	assert.Less(t, first["runMediaSandbox"], first["hardenProcess"], "the helper's dispatch first: a helper never runs it")
	assert.Less(t, first["initLoggers"], first["hardenProcess"], "the loggers first, so its failure can be logged")
	assert.Less(t, first["hardenProcess"], first["initDB"], "hardened before the database is made or opened")
	assert.Less(t, first["hardenProcess"], first["loadConfigDir"], "hardened before the configs are read")
}
