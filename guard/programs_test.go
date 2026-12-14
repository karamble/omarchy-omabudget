package guard

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// bareProgramNames are programs this plugin and its siblings start. Written
// as a bare word they are looked up through whatever PATH the process
// inherited, so a directory early on it can stand in for them. Only the
// absolute path is allowed. The list catches a name handed to a runner
// function as well as one handed to exec directly.
var bareProgramNames = map[string]bool{
	"herdr": true, "notify-send": true, "wl-copy": true, "xdg-open": true,
	"gh": true, "stty": true, "git": true, "make": true, "sh": true, "bash": true,
	"omarchy-notification-send":                          true,
	"omarchy-launch-floating-terminal-with-presentation": true,
	"omarchy-restart-shell":                              true,
}

// programSources lists the shipped files with the given extension, tests
// excluded, skipping what never ships.
func programSources(t *testing.T, ext string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if path != ".." && (strings.HasPrefix(name, ".") || name == "vendor" ||
				name == "node_modules" || name == "bin" || name == "docs" || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Ext(name) == ext && !strings.HasSuffix(name, "_test.go") {
			out = append(out, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) == 0 {
		t.Fatalf("no %s files found: the walk has drifted", ext)
	}
	return out
}

// TestProgramsAreNamedAbsolutely fails on an exec.Command whose program is
// not an absolute path, whether written in place or through a package-level
// constant, and on a bare program name passed anywhere as a string literal.
func TestProgramsAreNamedAbsolutely(t *testing.T) {
	fset := token.NewFileSet()
	var files []*ast.File
	named := map[string][]string{}
	for _, path := range programSources(t, ".go") {
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		files = append(files, f)
		for _, decl := range f.Decls {
			g, ok := decl.(*ast.GenDecl)
			if !ok || (g.Tok != token.CONST && g.Tok != token.VAR) {
				continue
			}
			for _, spec := range g.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, name := range vs.Names {
					if i >= len(vs.Values) {
						continue
					}
					if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						v, _ := strconv.Unquote(lit.Value)
						named[name.Name] = append(named[name.Name], v)
					}
				}
			}
		}
	}

	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			at := fset.Position(call.Pos())
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
				if x, ok := sel.X.(*ast.Ident); ok && x.Name == "exec" {
					program := -1
					switch sel.Sel.Name {
					case "Command":
						program = 0
					case "CommandContext":
						program = 1
					}
					if program >= 0 && program < len(call.Args) {
						switch a := call.Args[program].(type) {
						case *ast.BasicLit:
							if v, _ := strconv.Unquote(a.Value); !strings.HasPrefix(v, "/") {
								t.Errorf("%s: exec of %q, which is not an absolute path", at, v)
							}
						case *ast.Ident:
							for _, v := range named[a.Name] {
								if !strings.HasPrefix(v, "/") {
									t.Errorf("%s: exec of %s = %q, which is not an absolute path", at, a.Name, v)
								}
							}
						}
					}
				}
			}
			for _, arg := range call.Args {
				if lit, ok := arg.(*ast.BasicLit); ok && lit.Kind == token.STRING {
					if v, _ := strconv.Unquote(lit.Value); bareProgramNames[v] {
						t.Errorf("%s: %q passed by bare name; name it by its absolute path", at, v)
					}
				}
			}
			return true
		})
	}
}

var (
	// The first element of a Process command, whether declared or assigned
	// later in script, or of an execDetached array.
	qmlProgram = regexp.MustCompile(`(?:\bcommand\s*[:=]\s*|execDetached\(\s*)\[\s*"([^"]*)"`)
	qmlProcess = regexp.MustCompile(`(?m)^\s*Process\s*\{`)
	qmlCleared = regexp.MustCompile(`clearEnvironment\s*:\s*true`)
)

// TestQMLProgramsAreNamedAbsolutely is the same rule for what the panel and
// the service start.
func TestQMLProgramsAreNamedAbsolutely(t *testing.T) {
	for _, path := range programSources(t, ".qml") {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range qmlProgram.FindAllStringSubmatch(string(raw), -1) {
			if !strings.HasPrefix(m[1], "/") {
				t.Errorf("%s: starts %q by bare name; name it by its absolute path", path, m[1])
			}
		}
	}
}

// TestEveryProcessClearsItsEnvironment keeps each child to the environment
// the plugin hands it. One that inherits the shell's gets its proxies, its
// PATH and anything else set there, none of which the plugin chose.
func TestEveryProcessClearsItsEnvironment(t *testing.T) {
	for _, path := range programSources(t, ".qml") {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		src := string(raw)
		for _, loc := range qmlProcess.FindAllStringIndex(src, -1) {
			if !qmlCleared.MatchString(block(src, loc[1]-1)) {
				line := strings.Count(src[:loc[0]], "\n") + 2
				t.Errorf("%s:%d: a Process without clearEnvironment: true", path, line)
			}
		}
	}
}

// block returns the text from the brace at open to its match.
func block(src string, open int) string {
	depth := 0
	for i := open; i < len(src); i++ {
		switch src[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return src[open : i+1]
			}
		}
	}
	return src[open:]
}
