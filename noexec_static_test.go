package gitproto_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestNoRepoExecStatic pins the only way this module's library and command start
// a process: GitRepo.cmd runs git, with a fixed subcommand. It parses every
// non-test file, whatever its build tags. testdata and internal/ci (a CI tool
// that runs "go test", not part of the library) are left out.
func TestNoRepoExecStatic(t *testing.T) {
	// Files allowed to import os/exec: gitproc_*.go only configure the *exec.Cmd.
	execFiles := []string{"gitproc_other.go", "gitproc_unix.go", "gitrepo.go"}
	wantCommands := []string{"cat-file", "for-each-ref", "pack-objects", "rev-parse", "symbolic-ref"}

	var gotImports, starts, commands []string
	parsed := 0
	fset := token.NewFileSet()
	err := filepath.WalkDir(".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		p = filepath.ToSlash(p)
		if d.IsDir() {
			if d.Name() == "testdata" || p == "internal/ci" || (p != "." && strings.HasPrefix(d.Name(), ".")) {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			return err
		}
		parsed++
		names := map[string]string{} // local package name -> import path
		for _, im := range f.Imports {
			path, err := strconv.Unquote(im.Path.Value)
			if err != nil {
				return err
			}
			name := path[strings.LastIndex(path, "/")+1:]
			if im.Name != nil {
				name = im.Name.Name
				if name == "." && (path == "os" || path == "os/exec" || path == "syscall") {
					t.Errorf("%s: dot import of %s hides process starts", p, path)
				}
			}
			names[name] = path
			switch path {
			case "os/exec":
				gotImports = append(gotImports, p)
			case "C", "plugin":
				t.Errorf("%s: imports %q", p, path)
			}
		}
		for _, decl := range f.Decls {
			fn := ""
			if fd, ok := decl.(*ast.FuncDecl); ok {
				fn = fd.Name.Name
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.SelectorExpr:
					x, ok := n.X.(*ast.Ident)
					if !ok {
						return true
					}
					switch names[x.Name] + "." + n.Sel.Name {
					case "os/exec.Command", "os/exec.CommandContext",
						"os.StartProcess", "syscall.Exec", "syscall.ForkExec", "syscall.StartProcess",
						"syscall.CreateProcess", "golang.org/x/sys/unix.Exec",
						"golang.org/x/sys/windows.CreateProcess":
						starts = append(starts, p+":"+fn+":"+n.Sel.Name)
					}
				case *ast.CompositeLit:
					// exec.Cmd{...} would start a process without Command.
					if s, ok := n.Type.(*ast.SelectorExpr); ok {
						if x, ok := s.X.(*ast.Ident); ok && names[x.Name] == "os/exec" && s.Sel.Name == "Cmd" {
							starts = append(starts, p+":"+fn+":Cmd{}")
						}
					}
					// WritePack's argument list.
					if a, ok := n.Type.(*ast.ArrayType); ok && fn == "WritePack" && len(n.Elts) > 0 {
						if id, ok := a.Elt.(*ast.Ident); ok && id.Name == "string" {
							commands = append(commands, literal(n.Elts[0]))
						}
					}
				case *ast.CallExpr:
					// g.run(ctx, stdin, "<subcommand>", ...)
					if s, ok := n.Fun.(*ast.SelectorExpr); ok && s.Sel.Name == "run" && len(n.Args) > 2 {
						if x, ok := s.X.(*ast.Ident); ok && x.Name == "g" {
							commands = append(commands, literal(n.Args[2]))
						}
					}
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if parsed < 20 {
		t.Fatalf("parsed %d files: the walk is not seeing the module", parsed)
	}
	slices.Sort(gotImports)
	if !slices.Equal(gotImports, execFiles) {
		t.Errorf("files importing os/exec = %q, want %q", gotImports, execFiles)
	}
	if want := []string{"gitrepo.go:cmd:CommandContext"}; !slices.Equal(starts, want) {
		t.Errorf("process starts = %q, want %q", starts, want)
	}
	slices.Sort(commands)
	commands = slices.Compact(commands)
	if !slices.Equal(commands, wantCommands) {
		t.Errorf("git subcommands = %q, want %q: a new one needs its own look at what repository config it runs", commands, wantCommands)
	}
}

// literal is the value of a string literal, or "<not a literal>".
func literal(e ast.Expr) string {
	if b, ok := e.(*ast.BasicLit); ok && b.Kind == token.STRING {
		if s, err := strconv.Unquote(b.Value); err == nil {
			return s
		}
	}
	return "<not a literal>"
}
