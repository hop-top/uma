package irc

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// ircModule is the one third-party module the adapter imports: the IRC line
// parser and connection of the receiver. It has no dependencies of its own,
// and its version is pinned exactly: see docs/dependencies.md.
const (
	ircModule  = "github.com/ergochat/irc-go"
	ircVersion = "v0.7.0"
)

// TestImportsPublicPackagesOnly pins the module boundary: the adapter's
// transitive imports are the standard library, this module, public packages
// of the uma root module and ircModule.
func TestImportsPublicPackagesOnly(t *testing.T) {
	cmd := exec.Command("go", "list", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}} {{with .Module}}{{.Path}}{{end}}{{end}}", ".")
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	var umaDeps, ircDeps int
	for line := range strings.Lines(string(out)) {
		pkg, mod, _ := strings.Cut(strings.TrimSpace(line), " ")
		switch {
		case pkg == "", mod == "hop.top/uma/adapter/chat/irc":
		case mod == ircModule:
			ircDeps++
		case mod != "hop.top/uma":
			t.Errorf("%s comes from module %q", pkg, mod)
		case slices.Contains(strings.Split(pkg, "/"), "internal"):
			t.Errorf("%s is an internal package", pkg)
		default:
			umaDeps++
		}
	}
	if umaDeps == 0 || ircDeps == 0 {
		t.Fatalf("no uma (%d) or %s (%d) dependencies listed; wrong directory?", umaDeps, ircModule, ircDeps)
	}
}

// TestIRCModuleIsPinnedExactly pins go.mod: the one third-party requirement
// is ircModule at ircVersion, with nothing indirect behind it.
func TestIRCModuleIsPinnedExactly(t *testing.T) {
	b, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatal(err)
	}
	var third []string
	for line := range strings.Lines(string(b)) {
		f := strings.Fields(line)
		if len(f) >= 2 && f[0] == "require" {
			f = f[1:]
		}
		if len(f) >= 2 && strings.Contains(f[0], ".") && !strings.HasPrefix(f[0], "hop.top/") && strings.HasPrefix(f[1], "v") {
			third = append(third, f[0]+" "+f[1])
		}
	}
	if want := []string{ircModule + " " + ircVersion}; !slices.Equal(third, want) {
		t.Errorf("go.mod requires %v, want exactly %v", third, want)
	}
}

// TestNoInitRegistration pins that the package registers nothing at import.
func TestNoInitRegistration(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "init" {
				t.Errorf("%s declares init", fset.Position(fn.Pos()))
			}
		}
	}
}
