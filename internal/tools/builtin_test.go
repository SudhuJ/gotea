package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func run(t *testing.T, root, name, args string) (string, error) {
	t.Helper()
	for _, tl := range Builtin(root) {
		if tl.Name == name {
			return tl.Run(context.Background(), json.RawMessage(args))
		}
	}
	t.Fatalf("no tool %s", name)
	return "", nil
}

func TestWorkspaceEscape(t *testing.T) {
	root := t.TempDir()
	for _, p := range []string{"../x", "/etc/passwd", "a/../../x"} {
		if _, err := run(t, root, "read_file", `{"path":"`+p+`"}`); err == nil || !strings.Contains(err.Error(), "outside the workspace") {
			t.Errorf("%s: expected escape error, got %v", p, err)
		}
	}
}

func TestEditFile(t *testing.T) {
	root := t.TempDir()
	if _, err := run(t, root, "edit_file", `{"path":"d/a.txt","old_string":"","new_string":"x = 1\nx = 1\ny = 2\n"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, root, "edit_file", `{"path":"d/a.txt","old_string":"x = 1","new_string":"x = 3"}`); err == nil || !strings.Contains(err.Error(), "2 times") {
		t.Fatalf("expected ambiguity error, got %v", err)
	}
	if _, err := run(t, root, "edit_file", `{"path":"d/a.txt","old_string":"y = 2","new_string":"y = 5"}`); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(root, "d/a.txt"))
	if string(b) != "x = 1\nx = 1\ny = 5\n" {
		t.Fatalf("content = %q", b)
	}
}

func TestBadArgsIsErrorNotPanic(t *testing.T) {
	if _, err := run(t, t.TempDir(), "read_file", `{"path":`); err == nil {
		t.Fatal("expected error")
	}
}

func TestGrepAndList(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "a.go"), []byte("package a\nfunc Foo() {}\n"), 0o644)
	os.WriteFile(filepath.Join(root, "b.txt"), []byte("Foo here too\n"), 0o644)
	os.MkdirAll(filepath.Join(root, ".git"), 0o755)
	os.WriteFile(filepath.Join(root, ".git", "Foo"), []byte("Foo\n"), 0o644)

	out, err := run(t, root, "grep", `{"pattern":"Foo","glob":"*.go"}`)
	if err != nil || out != "a.go:2: func Foo() {}\n" {
		t.Fatalf("grep = %q, %v", out, err)
	}
	out, _ = run(t, root, "list_dir", `{}`)
	if !strings.Contains(out, "a.go") || strings.Contains(out, ".git/Foo") {
		t.Fatalf("list_dir = %q", out)
	}
}

func TestBash(t *testing.T) {
	out, err := run(t, t.TempDir(), "bash", `{"command":"echo hi; exit 3"}`)
	if err != nil || !strings.Contains(out, "hi") || !strings.Contains(out, "exit code 3") {
		t.Fatalf("bash = %q, %v", out, err)
	}
	out, _ = run(t, t.TempDir(), "bash", `{"command":"sleep 5 | cat","timeout_seconds":1}`)
	if !strings.Contains(out, "timed out") {
		t.Fatalf("expected timeout, got %q", out)
	}
}

func TestTruncate(t *testing.T) {
	s := strings.Repeat("a", 100) + strings.Repeat("b", 100)
	out := Truncate(s, 60)
	if !strings.HasPrefix(out, "aaaa") || !strings.HasSuffix(out, "bbbb") || !strings.Contains(out, "omitted") {
		t.Fatalf("got %q", out)
	}
}

func TestEditFileLooseWhitespace(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "m.go")
	os.WriteFile(p, []byte("package m\n\nfunc Add(a, b int) int {\n\treturn a - b\n}\n\n\nfunc Sub() {}\n"), 0o644)
	// Spaces instead of tabs, and one blank line where the file has two.
	out, err := run(t, root, "edit_file", `{"path":"m.go","old_string":"func Add(a, b int) int {\n    return a - b\n}\n\nfunc Sub() {}","new_string":"func Add(a, b int) int {\n    return a + b\n}\n\nfunc Sub() {}"}`)
	if err != nil || !strings.Contains(out, "ignoring whitespace") {
		t.Fatalf("out=%q err=%v", out, err)
	}
	b, _ := os.ReadFile(p)
	if !strings.Contains(string(b), "\treturn a + b\n") {
		t.Fatalf("indentation not mapped back to tabs: %q", b)
	}
}

func TestEditFileMismatchHint(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "s.py"), []byte("def f():\n    x = 1\n    return x\n"), 0o644)
	_, err := run(t, root, "edit_file", `{"path":"s.py","old_string":"def f():\n    x = 2\n    return x","new_string":"pass"}`)
	if err == nil || !strings.Contains(err.Error(), `old_string has "x = 2" but the file has "x = 1"`) {
		t.Fatalf("err = %v", err)
	}
}

func TestEditFileEmptyOldStringNeverOverwrites(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "go.mod"), []byte("module x\n"), 0o644)
	if _, err := run(t, root, "edit_file", `{"path":"go.mod","old_string":"","new_string":"oops"}`); err == nil {
		t.Fatal("expected refusal to overwrite")
	}
	if b, _ := os.ReadFile(filepath.Join(root, "go.mod")); string(b) != "module x\n" {
		t.Fatalf("go.mod changed: %q", b)
	}
}

func TestGrepGlobs(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "stats.py"), []byte("def maximum(xs):\n"), 0o644)
	os.WriteFile(filepath.Join(root, "test_stats.py"), []byte("from stats import maximum\n"), 0o644)
	os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n"), 0o644)

	out, _ := run(t, root, "grep", `{"pattern":"maximum","glob":"*.go,*.py"}`)
	if strings.Count(out, "maximum") != 2 {
		t.Fatalf("comma globs: %q", out)
	}
	out, _ = run(t, root, "grep", `{"pattern":"maximum","glob":"{*.py}"}`)
	if strings.Count(out, "maximum") != 2 {
		t.Fatalf("brace globs: %q", out)
	}
	// A glob that excludes every match must say so, not just "no matches".
	out, _ = run(t, root, "grep", `{"pattern":"maximum","glob":"*.go"}`)
	if !strings.Contains(out, "2 other file(s) were skipped") || !strings.Contains(out, "Omit glob") {
		t.Fatalf("excluded hint: %q", out)
	}
	out, _ = run(t, root, "grep", `{"pattern":"nothing"}`)
	if out != "no matches (3 file(s) searched)" {
		t.Fatalf("plain miss: %q", out)
	}
}

func TestCommandHint(t *testing.T) {
	for _, c := range []struct {
		cmd, out string
		want     bool
	}{
		{"go test mathx/mathx_test.go -v", "undefined: Add", true},
		{"cd x && go test -v foo_test.go", "", true},
		{"go test mathx/...", "package mathx/... is not in std", true},
		{"go test ./...", "FAIL", false},
		{"go test ./mathx", "FAIL", false},
		{"go vet x.go", "", false},
	} {
		if got := commandHint(c.cmd, c.out) != ""; got != c.want {
			t.Errorf("commandHint(%q) = %v, want %v", c.cmd, got, c.want)
		}
	}
}

func TestEditAmbiguityHint(t *testing.T) {
	root := t.TempDir()
	src := "package m\n\nfunc Add(a, b int) int {\n\treturn a - b\n}\n\nfunc Sub(a, b int) int {\n\treturn a - b\n}\n"
	os.WriteFile(filepath.Join(root, "m.go"), []byte(src), 0o644)
	for _, old := range []string{"\treturn a - b", "    return a - b\n"} { // exact, then loose
		args, _ := json.Marshal(map[string]string{"path": "m.go", "old_string": old, "new_string": "\treturn a + b"})
		_, err := run(t, root, "edit_file", string(args))
		if err == nil || !strings.Contains(err.Error(), `line 4, below "func Add(a, b int) int {"`) ||
			!strings.Contains(err.Error(), `line 8, below "func Sub(a, b int) int {"`) {
			t.Fatalf("old %q: err = %v", old, err)
		}
	}
}
