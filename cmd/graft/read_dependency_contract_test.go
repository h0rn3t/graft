package main

import (
	"bytes"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// newDependencyFixture indexes a module that imports the standard library and
// two packages of a module outside the repository, one named unlike its path.
func newDependencyFixture(t *testing.T) (root, dependency string) {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("the go command is unavailable")
	}
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOWORK", "off")
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, dependency = filepath.Join(parent, "repo"), filepath.Join(parent, "dep")
	for path, source := range map[string]string{
		filepath.Join(dependency, "go.mod"):                 "module example.com/dep\n\ngo 1.21\n",
		filepath.Join(dependency, "wire", "wire.go"):        "package wire\n\n// Conn is one connection.\ntype Conn struct{ open bool }\n\n// Close ends the connection.\nfunc (c *Conn) Close() { c.open = reset() }\n\nfunc reset() bool { return false }\n\nfunc Dial() *Conn { return dialHere() }\n",
		filepath.Join(dependency, "wire", "wire_test.go"):   "package wire\n\nfunc OnlyInTests() {}\n",
		filepath.Join(dependency, "wire", "dial_plan9.go"):  "package wire\n\nfunc dialHere() *Conn { return nil }\n",
		filepath.Join(dependency, "wire", "dial_other.go"):  "//go:build !plan9\n\npackage wire\n\nfunc dialHere() *Conn { return &Conn{open: true} }\n",
		filepath.Join(dependency, "wire", "sub", "sub.go"):  "package sub\n\nfunc InSubpackage() {}\n",
		filepath.Join(dependency, "go-codec", "codec.go"):   "package codec\n\nfunc Encode() string { return \"encoded\" }\n",
		filepath.Join(dependency, "go-tree-kit", "kit.go"):  "package tree_kit\n\nfunc Grow() int { return 3 }\n",
		filepath.Join(dependency, "unused", "unused.go"):    "package unused\n\nfunc Never() {}\n",
		filepath.Join(root, "go.mod"):                       "module example.com/repo\n\ngo 1.21\n\nrequire example.com/dep v0.0.0\n\nreplace example.com/dep => ../dep\n",
		filepath.Join(root, "main.go"):                      "package main\n\nimport (\n\t\"strings\"\n\n\tcodec \"example.com/dep/go-codec\"\n\tw \"example.com/dep/wire\"\n\tkit \"example.com/dep/go-tree-kit\"\n\t\"example.com/missing/gone\"\n)\n\nfunc main() { w.Dial().Close(); _ = strings.ToUpper(codec.Encode()); gone.Away(); kit.Grow() }\n",
		filepath.Join(root, "local", "strings", "local.go"): "package strings\n\nfunc Fields() string { return \"the repository's own\" }\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var stdout, stderr strings.Builder
	if status := run([]string{"build", root, "--no-lsp"}, &stdout, &stderr); status != 0 {
		t.Fatalf("run(build %q) status = %d, want 0; stderr = %q", root, status, stderr.String())
	}
	return root, dependency
}

func TestReadDependencySymbolContract(t *testing.T) {
	root, dependency := newDependencyFixture(t)
	wire := filepath.ToSlash(filepath.Join(dependency, "wire"))
	for _, tt := range []struct {
		name     string
		selector string
		want     []string
		missing  []string
		wantErr  bool
	}{
		{name: "package name", selector: "wire.Conn", want: []string{"type Conn struct{ open bool }", wire + "/wire.go:L", "example.com/dep"}},
		{name: "import alias", selector: "w.Conn", want: []string{"type Conn struct{ open bool }"}},
		{name: "import path", selector: "example.com/dep/wire.Conn", want: []string{"type Conn struct{ open bool }"}},
		{name: "method with its callees", selector: "wire.Conn.Close", want: []string{"c.open = reset()", "func reset() bool", wire + "/wire.go:L9"}},
		{name: "unexported", selector: "wire.reset", want: []string{"return false"}},
		{name: "package named unlike its path", selector: "codec.Encode", want: []string{`return "encoded"`}},
		{name: "underscore for a hyphen", selector: "tree_kit.Grow", want: []string{"return 3"}},
		{name: "file of this platform", selector: "wire.dialHere", want: []string{"open: true"}, missing: []string{"return nil"}},
		{name: "standard library", selector: "strings.ToUpper", want: []string{"func ToUpper(s string) string", "standard library"}},
		{name: "the repository first", selector: "strings.Fields", want: []string{"the repository's own"}, missing: []string{"standard library"}},
		{name: "misspelled", selector: "wire.Dail", want: []string{"example.com/dep/wire", "Did you mean Dial?"}, wantErr: true},
		{name: "test file", selector: "wire.OnlyInTests", want: []string{"no exact symbol"}, wantErr: true},
		{name: "subpackage", selector: "wire.InSubpackage", want: []string{"no exact symbol"}, wantErr: true},
		{name: "package not imported", selector: "unused.Never", want: []string{"no exact symbol"}, wantErr: true},
		{name: "package without source here", selector: "gone.Away", want: []string{"no exact symbol", "example.com/missing/gone"}, wantErr: true},
		{name: "no package", selector: "Conn", want: []string{"no exact symbol"}, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			status := run([]string{"read", tt.selector, root}, &stdout, &stderr)
			cli := stdout.String() + stderr.String()
			if (status != 0) != tt.wantErr {
				t.Errorf("run(read %q) status = %d, want error %t; output = %q", tt.selector, status, tt.wantErr, cli)
			}
			mcp := mcpCall(t.Context(), root, filepath.Join(root, "graft"), "", "graft_read_symbol", map[string]any{"symbol": tt.selector})
			for surface, got := range map[string]string{"CLI": cli, "MCP": mcp.text} {
				for _, want := range tt.want {
					if !strings.Contains(got, want) {
						t.Errorf("%s read %q = %q, want it to contain %q", surface, tt.selector, got, want)
					}
				}
				for _, unwanted := range tt.missing {
					if strings.Contains(got, unwanted) {
						t.Errorf("%s read %q = %q, want it without %q", surface, tt.selector, got, unwanted)
					}
				}
			}
		})
	}
}

func TestReadDependencyIgnoredByGit(t *testing.T) {
	root, dependency := newDependencyFixture(t)
	if output, err := exec.Command("git", "init", "-q", dependency).CombinedOutput(); err != nil {
		t.Skipf("git init: %v: %s", err, output)
	}
	if err := os.WriteFile(filepath.Join(dependency, ".gitignore"), []byte("*\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if status := run([]string{"read", "wire.Conn", root}, &stdout, &stderr); status != 0 || !strings.Contains(stdout.String(), "type Conn struct") {
		t.Errorf("run(read wire.Conn) in an ignored tree = (%d, %q, %q), want its source", status, stdout.String(), stderr.String())
	}
}

func TestReadDependencyInABatch(t *testing.T) {
	root, _ := newDependencyFixture(t)
	var stdout, stderr bytes.Buffer
	if status := run([]string{"read", "main", "--also", "wire.Conn", "--also", "codec.Encode", root}, &stdout, &stderr); status != 0 {
		t.Fatalf("run(read batch) status = %d, want 0; stderr = %q", status, stderr.String())
	}
	for _, want := range []string{"func main()", "type Conn struct", `return "encoded"`} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("run(read batch) = %q, want it to contain %q", stdout.String(), want)
		}
	}
}

func TestReadDependencyWritesNothing(t *testing.T) {
	root, dependency := newDependencyFixture(t)
	list := func() []string {
		t.Helper()
		files := make(map[string]struct{})
		for _, dir := range []string{dependency, filepath.Join(root, "local")} {
			if err := filepath.WalkDir(dir, func(path string, _ os.DirEntry, err error) error {
				files[path] = struct{}{}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		return slices.Sorted(maps.Keys(files))
	}
	before := list()
	var stdout, stderr bytes.Buffer
	if status := run([]string{"read", "wire.Conn", root}, &stdout, &stderr); status != 0 {
		t.Fatalf("run(read wire.Conn) status = %d, want 0; stderr = %q", status, stderr.String())
	}
	if after := list(); !slices.Equal(after, before) {
		t.Errorf("files after run(read wire.Conn) = %v, want %v", after, before)
	}
}

func TestReadDependencyWithoutGo(t *testing.T) {
	root, _ := newDependencyFixture(t)
	t.Setenv("PATH", t.TempDir())
	var stdout, stderr bytes.Buffer
	if status := run([]string{"read", "wire.Conn", "--no-refresh", root}, &stdout, &stderr); status == 0 || !strings.Contains(stderr.String(), "no exact symbol") {
		t.Errorf("run(read wire.Conn) without go = (%d, %q), want an error naming no exact symbol", status, stderr.String())
	}
}
