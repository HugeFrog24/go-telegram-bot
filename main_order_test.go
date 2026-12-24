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
	first := firstCalls(t, "main.go", "main")
	for _, name := range []string{"runMediaSandbox", "initLoggers", "hardenProcess", "initDB", "loadConfigDir"} {
		require.Contains(t, first, name, "main calls %s", name)
	}
	assert.Less(t, first["runMediaSandbox"], first["hardenProcess"], "the helper's dispatch first: a helper never runs it")
	assert.Less(t, first["initLoggers"], first["hardenProcess"], "the loggers first, so its failure can be logged")
	assert.Less(t, first["hardenProcess"], first["initDB"], "hardened before the database is made or opened")
	assert.Less(t, first["hardenProcess"], first["loadConfigDir"], "hardened before the configs are read")
}

// The data directory and the database's files are made private before the
// database is opened: a descriptor of a file SQLite has open that the process
// closes drops SQLite's locks on it.
func TestInitDB_MakesTheDataPrivateBeforeItOpensTheDatabase(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	first := firstCalls(t, "database.go", "initDB")
	require.Contains(t, first, "makeDataPrivate")
	require.Contains(t, first, "openDB")
	assert.Less(t, first["makeDataPrivate"], first["openDB"])
}

// firstCalls is where function fn of file first calls each function it calls
// by a plain name, by its source position.
func firstCalls(t *testing.T, file, fn string) map[string]token.Pos {
	t.Helper()
	parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
	require.NoError(t, err)
	var body *ast.BlockStmt
	for _, decl := range parsed.Decls {
		if d, ok := decl.(*ast.FuncDecl); ok && d.Name.Name == fn && d.Recv == nil {
			body = d.Body
		}
	}
	require.NotNil(t, body, "func %s", fn)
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
	return first
}
