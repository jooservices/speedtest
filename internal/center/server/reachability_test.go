package server

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// AC1 of JOOST-204: no function defined in internal/ or cmd/ outside a _test.go file may have its
// only callers in test files. Such a function is dead weight that the suite then pins: the tests
// pass, and they describe behaviour the product never runs.
//
// The check reads the packages themselves rather than a list of names, so a function that becomes
// test-only later fails it too. It judges functions declared without a receiver and with an
// unexported name, because a reference is matched by name within its own package: an exported
// function can be used from another package, where the same name belongs to a different key, and a
// method can be reached through an interface with no name of its own at the call site. Any mention
// of the name counts, not only a call, so a function passed as a value is reachable.

type goFile struct {
	syntax *ast.File
	key    string // "<directory>:<package>."
	isTest bool
}

type functionReferences struct {
	productionUses int
	testUses       int
}

func TestAC1NoTestOnlyProductionFunctionsRemain(t *testing.T) {
	files, err := parseProductionTree()
	if err != nil {
		t.Fatal(err)
	}
	var violations []string
	for name, refs := range functionReferenceCounts(files) {
		if refs.productionUses == 0 && refs.testUses > 0 {
			violations = append(violations, fmt.Sprintf("%s (%d test callers, 0 production callers)", name, refs.testUses))
		}
	}
	sort.Strings(violations)
	if len(violations) > 0 {
		t.Fatalf("functions whose only callers are tests:\n  %s", strings.Join(violations, "\n  "))
	}
}

// parseProductionTree parses every Go file of internal/ and cmd/, test files included.
func parseProductionTree() ([]goFile, error) {
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		return nil, fmt.Errorf("locate the reachability test source")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(source), "../../.."))
	var files []goFile
	for _, directory := range []string{"internal", "cmd"} {
		if err := filepath.WalkDir(filepath.Join(root, directory), collectGoFile(root, &files)); err != nil {
			return nil, err
		}
	}
	return files, nil
}

// collectGoFile is the walk step: it parses each Go file of the tree and skips the directories that
// hold another checkout or test data.
func collectGoFile(root string, files *[]goFile) fs.WalkDirFunc {
	return func(path string, entry fs.DirEntry, walkErr error) error {
		switch {
		case walkErr != nil:
			return walkErr
		case entry.IsDir() && (entry.Name() == ".worktrees" || entry.Name() == "testdata"):
			return filepath.SkipDir
		case entry.IsDir() || !strings.HasSuffix(path, ".go"):
			return nil
		}
		file, err := readGoFile(root, path)
		if err != nil {
			return err
		}
		*files = append(*files, file)
		return nil
	}
}

func readGoFile(root, path string) (goFile, error) {
	syntax, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		return goFile{}, err
	}
	directory, err := filepath.Rel(root, filepath.Dir(path))
	if err != nil {
		return goFile{}, err
	}
	return goFile{syntax: syntax, key: directory + ":" + syntax.Name.Name + ".", isTest: strings.HasSuffix(path, "_test.go")}, nil
}

// functionReferenceCounts counts the uses of every function the production files declare. The
// declarations are collected over the whole tree first, because a package's files are read in no
// particular order and a use may be read before the file that declares the name.
func functionReferenceCounts(files []goFile) map[string]functionReferences {
	declared := map[string]bool{}
	for _, file := range files {
		if file.isTest {
			continue
		}
		for _, name := range declaredFunctions(file.syntax) {
			declared[file.key+name] = true
		}
	}
	counts := make(map[string]functionReferences, len(declared))
	for _, file := range files {
		countNameUses(file, declared, counts)
	}
	for name := range declared {
		if _, seen := counts[name]; !seen {
			counts[name] = functionReferences{}
		}
	}
	return counts
}

func declaredFunctions(syntax *ast.File) []string {
	var names []string
	for _, declaration := range syntax.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if !ok || function.Recv != nil || function.Name.IsExported() {
			continue
		}
		names = append(names, function.Name.Name)
	}
	return names
}

// countNameUses counts every mention of a declared name except the declaration's own, so a
// function used as a value counts as reachable.
func countNameUses(file goFile, declared map[string]bool, counts map[string]functionReferences) {
	own := map[*ast.Ident]bool{}
	for _, declaration := range file.syntax.Decls {
		if function, ok := declaration.(*ast.FuncDecl); ok {
			own[function.Name] = true
		}
	}
	ast.Inspect(file.syntax, func(node ast.Node) bool {
		identifier, ok := node.(*ast.Ident)
		if !ok || own[identifier] {
			return true
		}
		name := file.key + identifier.Name
		if !declared[name] {
			return true
		}
		refs := counts[name]
		if file.isTest {
			refs.testUses++
		} else {
			refs.productionUses++
		}
		counts[name] = refs
		return true
	})
}
