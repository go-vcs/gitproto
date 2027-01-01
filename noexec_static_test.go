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

// gitCalls is every call, in non-test code, that hands arguments to the git
// child: "file:function:method:subcommand". A call whose subcommand is not a
// string literal is pinned too, and checkArgs says what its "args" may be.
var gitCalls = []string{
	"gitrepo.go:CommonCommits:run:cat-file",
	"gitrepo.go:WritePack:cmd:<not a literal>", // args, "pack-objects" first
	"gitrepo.go:refsViaGit:run:for-each-ref",
	"gitrepo.go:refsViaGit:run:symbolic-ref",
	"gitrepo.go:revParse:run:rev-parse",
	"gitrepo.go:run:cmd:<not a literal>", // forwards its own callers' args
	"refs_files.go:catFileLines:run:cat-file",
}

// systemSymbols is everything non-test code takes from syscall and
// golang.org/x/sys. None starts a process or loads code; look at what a new one
// can do before adding it.
var systemSymbols = map[string]string{
	"syscall": "FILETYPE_REGULAR_FILE Kill O_NONBLOCK RawConn SIGKILL SIGSTOP Signal Stat_t SysProcAttr",
	"golang.org/x/sys/unix": "AT_SYMLINK_NOFOLLOW EINTR ELOOP ENOTDIR Fstatat O_CLOEXEC O_DIRECTORY " +
		"O_NOFOLLOW O_RDONLY Open Openat S_IFLNK S_IFMT Stat_t",
	"golang.org/x/sys/windows": "ByHandleFileInformation CloseHandle CreateFile CreateWellKnownSid " +
		"ERROR_NONE_MAPPED FILE_ATTRIBUTE_DIRECTORY FILE_ATTRIBUTE_REPARSE_POINT " +
		"FILE_FLAG_BACKUP_SEMANTICS FILE_FLAG_OPEN_REPARSE_POINT FILE_LIST_DIRECTORY " +
		"FILE_READ_ATTRIBUTES FILE_SHARE_READ FILE_SHARE_WRITE GetCurrentProcessToken " +
		"GetFileInformationByHandle GetSecurityInfo Handle OPEN_EXISTING OWNER_SECURITY_INFORMATION " +
		"SE_FILE_OBJECT Token UTF16PtrFromString WinBuiltinAdministratorsSid",
}

// TestNoRepoExecStatic pins how this module's library and command start a
// process: GitRepo.cmd runs git, and every subcommand it can be given is listed
// in gitCalls. It parses every non-test file, whatever its build tags.
// testdata and internal/ci (a CI tool that runs "go test", not part of the
// library) are left out.
//
// A process can also be started through syscall or golang.org/x/sys, under too
// many names to list (Syscall9, a LazyProc's Call), so every symbol taken from
// them must be in systemSymbols. Assembly files are refused.
//
// It reads this module's source only. It does not see processes started by a
// dependency or by a standard package other than those above, by go:linkname,
// or through reflection.
func TestNoRepoExecStatic(t *testing.T) {
	// Files allowed to import os/exec: gitproc_*.go only configure the *exec.Cmd.
	execFiles := []string{"gitproc_other.go", "gitproc_unix.go", "gitrepo.go"}

	var gotImports, starts, calls []string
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
		if ext := filepath.Ext(p); ext == ".s" || ext == ".syso" {
			t.Errorf("%s: code this test cannot read", p)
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
				if name == "." && (path == "os" || path == "os/exec" || path == "syscall" || strings.HasPrefix(path, "golang.org/x/sys/")) {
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
				if p == "gitrepo.go" && (fn == "cmd" || fn == "run" || fn == "WritePack") {
					checkArgs(t, fn, fd)
				}
			}
			var stack []ast.Node // ancestors of the node being visited
			ast.Inspect(decl, func(n ast.Node) bool {
				if n == nil {
					stack = stack[:len(stack)-1]
					return true
				}
				var parent ast.Node
				if len(stack) > 0 {
					parent = stack[len(stack)-1]
				}
				stack = append(stack, n)
				switch n := n.(type) {
				case *ast.SelectorExpr:
					// Any receiver: GitRepo's cmd and run, called or taken
					// as a value. They are unexported, so only this
					// directory's package can name them; a run method in
					// another package is something else.
					if at := map[string]int{"cmd": 1, "run": 2}[n.Sel.Name]; at > 0 && !strings.Contains(p, "/") {
						call, ok := parent.(*ast.CallExpr)
						if !ok || call.Fun != n || len(call.Args) <= at {
							t.Errorf("%s: %s: %q used other than in a call with a subcommand", p, fn, n.Sel.Name)
							return true
						}
						calls = append(calls, p+":"+fn+":"+n.Sel.Name+":"+literal(call.Args[at]))
					}
					x, ok := n.X.(*ast.Ident)
					if !ok {
						return true
					}
					path := names[x.Name]
					if path == "syscall" || strings.HasPrefix(path, "golang.org/x/sys/") {
						if !slices.Contains(strings.Fields(systemSymbols[path]), n.Sel.Name) {
							t.Errorf("%s: %s: %s.%s is not in systemSymbols", p, fn, path, n.Sel.Name)
						}
					}
					switch path + "." + n.Sel.Name {
					case "os/exec.Cmd":
						// Only *exec.Cmd: a value (literal, variable,
						// new, embedding) could be started without Command.
						if _, ok := parent.(*ast.StarExpr); !ok {
							starts = append(starts, p+":"+fn+":exec.Cmd")
						}
					case "os/exec.Command", "os/exec.CommandContext", "os.StartProcess":
						starts = append(starts, p+":"+fn+":"+n.Sel.Name)
					}
				case *ast.AssignStmt:
					// A built command's program and arguments stay as built.
					if names["exec"] == "os/exec" || slices.Contains(execFiles, p) {
						for _, l := range n.Lhs {
							if i, ok := l.(*ast.IndexExpr); ok {
								l = i.X
							}
							if s, ok := l.(*ast.SelectorExpr); ok && (s.Sel.Name == "Args" || s.Sel.Name == "Path") {
								t.Errorf("%s: %s: assigns to .%s of a command", p, fn, s.Sel.Name)
							}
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
	slices.Sort(calls)
	if !slices.Equal(calls, gitCalls) {
		t.Errorf("calls handing git a subcommand:\n got %q\nwant %q\na new one needs its own look at what repository config it runs", calls, gitCalls)
	}
}

// checkArgs allows "args", in the functions that pass a non-literal to git, only
// to be spread into cmd or CommandContext, kept in a gitError, and, in
// WritePack, declared as a literal starting with "pack-objects" and appended to.
func checkArgs(t *testing.T, fn string, fd *ast.FuncDecl) {
	t.Helper()
	allowed := map[*ast.Ident]bool{}
	allow := func(e ast.Expr) {
		if id, ok := e.(*ast.Ident); ok {
			allowed[id] = true
		}
	}
	declared := 0
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			if s, ok := n.Fun.(*ast.SelectorExpr); ok && (s.Sel.Name == "cmd" || s.Sel.Name == "CommandContext") && n.Ellipsis.IsValid() {
				allow(n.Args[len(n.Args)-1])
			}
		case *ast.KeyValueExpr:
			if k, ok := n.Key.(*ast.Ident); ok && k.Name == "args" {
				allow(n.Key)
				allow(n.Value)
			}
		case *ast.AssignStmt:
			if fn != "WritePack" || len(n.Lhs) != 1 || len(n.Rhs) != 1 {
				return true
			}
			if id, ok := n.Lhs[0].(*ast.Ident); !ok || id.Name != "args" {
				return true
			}
			switch r := n.Rhs[0].(type) {
			case *ast.CompositeLit:
				if n.Tok == token.DEFINE && len(r.Elts) > 0 && literal(r.Elts[0]) == "pack-objects" {
					declared++
					allow(n.Lhs[0])
				}
			case *ast.CallExpr:
				if f, ok := r.Fun.(*ast.Ident); ok && f.Name == "append" && len(r.Args) > 0 {
					if a, ok := r.Args[0].(*ast.Ident); ok && a.Name == "args" {
						allow(n.Lhs[0])
						allow(a)
					}
				}
			}
		}
		return true
	})
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id.Name == "args" && !allowed[id] {
			t.Errorf("gitrepo.go: %s: unlisted use of args, which can change the git subcommand", fn)
		}
		return true
	})
	if fn == "WritePack" && declared != 1 {
		t.Errorf(`gitrepo.go: WritePack: args is not declared once as []string{"pack-objects", ...}`)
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
