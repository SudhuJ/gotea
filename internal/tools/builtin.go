package tools

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// MaxOutput caps what one tool call returns to the model. Bigger outputs are
// cut down to head + tail so the context window isn't flooded.
const MaxOutput = 24 * 1024

// Truncate keeps the first and last part of s when it exceeds max bytes.
func Truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	head, tail := max*2/3, max/3
	return s[:head] + fmt.Sprintf("\n\n... [%d bytes omitted] ...\n\n", len(s)-head-tail) + s[len(s)-tail:]
}

// Workspace confines file tools to one root directory. Paths the model
// passes are resolved against Root, and anything that escapes it is refused.
type Workspace struct{ Root string }

func (w Workspace) resolve(p string) (string, error) {
	if p == "" {
		p = "."
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(w.Root, p)
	}
	p = filepath.Clean(p)
	rel, err := filepath.Rel(w.Root, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q is outside the workspace %s", p, w.Root)
	}
	return p, nil
}

func (w Workspace) rel(p string) string {
	if r, err := filepath.Rel(w.Root, p); err == nil {
		return r
	}
	return p
}

// skipDir lists directories that are never useful to walk.
var skipDir = map[string]bool{".git": true, "node_modules": true, ".venv": true, "__pycache__": true, "vendor": true, "dist": true, "target": true}

// Builtin returns the built-in tool set bound to a workspace root.
func Builtin(root string) []Tool {
	w := Workspace{Root: root}
	return []Tool{
		{
			Name:        "read_file",
			Description: "Read a text file in the workspace. Optionally pass offset (1-based start line) and limit (number of lines) for large files.",
			Schema:      SchemaFor[readFileIn](),
			Source:      "builtin",
			Run:         typed(w.readFile),
		},
		{
			Name:        "list_dir",
			Description: "List files and directories under a path (default: workspace root), recursively up to depth (default 2). Directories end with '/'.",
			Schema:      SchemaFor[listDirIn](),
			Source:      "builtin",
			Run:         typed(w.listDir),
		},
		{
			Name:        "grep",
			Description: "Search file contents with a Go regular expression. Returns path:line: text for each match. Use glob (e.g. '*.go') to filter file names.",
			Schema:      SchemaFor[grepIn](),
			Source:      "builtin",
			Run:         typed(w.grep),
		},
		{
			Name: "edit_file",
			Description: "Edit a file by replacing old_string with new_string. old_string should be only the few lines you are changing " +
				"(add a neighbouring line if needed to make it unique), never the whole file. It must match exactly once; " +
				"small whitespace differences are tolerated. To add new code, use the line before the insertion point as old_string " +
				"and repeat it at the start of new_string. To create a new file, pass an empty old_string and the full content as new_string " +
				"(this fails if the file already exists).",
			Schema:   SchemaFor[editFileIn](),
			Source:   "builtin",
			Mutating: true,
			Run:      typed(w.editFile),
		},
		{
			Name:        "bash",
			Description: "Run a shell command with bash in the workspace root and return its combined stdout/stderr and exit code. Use for builds, tests, git, etc.",
			Schema:      SchemaFor[bashIn](),
			Source:      "builtin",
			Mutating:    true,
			Run:         typed(w.bash),
		},
	}
}

// ---------------------------------------------------------------- read_file

type readFileIn struct {
	Path   string `json:"path" jsonschema:"required" jsonschema_description:"File path, relative to the workspace root"`
	Offset int    `json:"offset,omitempty" jsonschema_description:"1-based line number to start reading from"`
	Limit  int    `json:"limit,omitempty" jsonschema_description:"Maximum number of lines to return (default 2000)"`
}

func (w Workspace) readFile(_ context.Context, in readFileIn) (string, error) {
	p, err := w.resolve(in.Path)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(p)
	if err != nil {
		return "", err
	}
	if st.IsDir() {
		return "", fmt.Errorf("%s is a directory; use list_dir", in.Path)
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	if isBinary(data) {
		return "", fmt.Errorf("%s looks like a binary file (%d bytes)", in.Path, len(data))
	}
	if in.Offset <= 1 && in.Limit <= 0 && len(data) <= MaxOutput {
		return string(data), nil
	}
	lines := strings.SplitAfter(string(data), "\n")
	start := max(in.Offset, 1) - 1
	if start >= len(lines) {
		return "", fmt.Errorf("offset %d is past the end of the file (%d lines)", in.Offset, len(lines))
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 2000
	}
	end := min(start+limit, len(lines))
	out := strings.Join(lines[start:end], "")
	if end < len(lines) {
		out += fmt.Sprintf("\n[showing lines %d-%d of %d; pass offset to read more]", start+1, end, len(lines))
	}
	return Truncate(out, MaxOutput), nil
}

func isBinary(b []byte) bool {
	return bytes.IndexByte(b[:min(len(b), 8000)], 0) >= 0
}

// ----------------------------------------------------------------- list_dir

type listDirIn struct {
	Path  string `json:"path,omitempty" jsonschema_description:"Directory path relative to the workspace root (default '.')"`
	Depth int    `json:"depth,omitempty" jsonschema_description:"Recursion depth (default 2)"`
}

func (w Workspace) listDir(_ context.Context, in listDirIn) (string, error) {
	root, err := w.resolve(in.Path)
	if err != nil {
		return "", err
	}
	depth := in.Depth
	if depth <= 0 {
		depth = 2
	}
	const maxEntries = 500
	var b strings.Builder
	n := 0
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable entries are skipped, not fatal
		}
		if p == root {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		level := strings.Count(rel, string(filepath.Separator)) + 1
		if d.IsDir() && (skipDir[d.Name()] || level > depth) {
			if level <= depth {
				fmt.Fprintf(&b, "%s/ (skipped)\n", rel)
			}
			return filepath.SkipDir
		}
		if level > depth {
			return nil
		}
		if n++; n > maxEntries {
			return errStop
		}
		if d.IsDir() {
			rel += "/"
		}
		b.WriteString(rel + "\n")
		return nil
	})
	if errors.Is(err, errStop) {
		b.WriteString(fmt.Sprintf("[truncated at %d entries; list a subdirectory]\n", maxEntries))
	} else if err != nil {
		return "", err
	}
	if b.Len() == 0 {
		return "(empty directory)", nil
	}
	return b.String(), nil
}

var errStop = errors.New("stop")

// --------------------------------------------------------------------- grep

type grepIn struct {
	Pattern string `json:"pattern" jsonschema:"required" jsonschema_description:"Go regular expression (RE2 syntax)"`
	Path    string `json:"path,omitempty" jsonschema_description:"File or directory to search (default '.')"`
	Glob    string `json:"glob,omitempty" jsonschema_description:"Only search files whose base name matches this glob, e.g. '*.go'; several globs separated by commas, e.g. '*.go,*.py'. Omit to search every file."`
}

type grepHit struct {
	path string
	line int
	text string
}

// grep walks the tree once and fans file scanning out to a pool of
// goroutines, one per CPU. Results are sorted at the end so output is
// deterministic regardless of scheduling.
// splitGlobs splits "*.go, *.py" or "{*.go,*.py}" into separate patterns.
func splitGlobs(g string) []string {
	g = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(g), "{"), "}")
	var out []string
	for _, p := range strings.FieldsFunc(g, func(r rune) bool { return r == ',' || r == ' ' }) {
		out = append(out, p)
	}
	return out
}

func matchAny(globs []string, name string) bool {
	for _, g := range globs {
		if ok, _ := filepath.Match(g, name); ok {
			return true
		}
	}
	return false
}

func (w Workspace) grep(ctx context.Context, in grepIn) (string, error) {
	re, err := regexp.Compile(in.Pattern)
	if err != nil {
		return "", fmt.Errorf("bad regex: %w", err)
	}
	root, err := w.resolve(in.Path)
	if err != nil {
		return "", err
	}
	const maxHits = 200
	paths := make(chan string, 64)
	var (
		mu       sync.Mutex
		hits     []grepHit
		wg       sync.WaitGroup
		searched int
		excluded int
	)
	globs := splitGlobs(in.Glob)
	for range runtime.NumCPU() {
		wg.Go(func() {
			for p := range paths {
				local := scanFile(p, re)
				if len(local) > 0 {
					mu.Lock()
					hits = append(hits, local...)
					mu.Unlock()
				}
			}
		})
	}
	walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			if p != root && skipDir[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if len(globs) > 0 && !matchAny(globs, d.Name()) {
			excluded++
			return nil
		}
		searched++
		paths <- p
		return nil
	})
	close(paths)
	wg.Wait()
	if walkErr != nil {
		return "", walkErr
	}
	if len(hits) == 0 {
		// A small model often narrows the search with the wrong glob and
		// then concludes a name has no other uses; say what was skipped.
		if excluded > 0 {
			return fmt.Sprintf("no matches in the %d file(s) matching glob %q; %d other file(s) were skipped by the glob. Omit glob to search every file.", searched, in.Glob, excluded), nil
		}
		return fmt.Sprintf("no matches (%d file(s) searched)", searched), nil
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].path != hits[j].path {
			return hits[i].path < hits[j].path
		}
		return hits[i].line < hits[j].line
	})
	var b strings.Builder
	for i, h := range hits {
		if i == maxHits {
			fmt.Fprintf(&b, "[%d more matches omitted; narrow the pattern or path]\n", len(hits)-maxHits)
			break
		}
		fmt.Fprintf(&b, "%s:%d: %s\n", w.rel(h.path), h.line, h.text)
	}
	return Truncate(b.String(), MaxOutput), nil
}

func scanFile(p string, re *regexp.Regexp) []grepHit {
	f, err := os.Open(p)
	if err != nil {
		return nil
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || st.Size() > 4<<20 {
		return nil
	}
	head := make([]byte, 8000)
	n, _ := f.Read(head)
	if isBinary(head[:n]) {
		return nil
	}
	if _, err := f.Seek(0, 0); err != nil {
		return nil
	}
	var out []grepHit
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for ln := 1; sc.Scan(); ln++ {
		line := sc.Text()
		if re.MatchString(line) {
			if len(line) > 300 {
				line = line[:300] + "…"
			}
			out = append(out, grepHit{p, ln, line})
		}
	}
	return out
}

// ---------------------------------------------------------------- edit_file

type editFileIn struct {
	Path      string `json:"path" jsonschema:"required" jsonschema_description:"File path relative to the workspace root"`
	OldString string `json:"old_string" jsonschema_description:"Exact text to replace; empty only to create a new file"`
	NewString string `json:"new_string" jsonschema:"required" jsonschema_description:"Replacement text (or full file content when old_string is empty)"`
}

func (w Workspace) editFile(_ context.Context, in editFileIn) (string, error) {
	p, err := w.resolve(in.Path)
	if err != nil {
		return "", err
	}
	if in.OldString == "" {
		// Creating only. Letting an empty old_string overwrite an existing
		// file meant a confused model could wipe e.g. go.mod in one call
		// (seen in evals); whole-file rewrites must go through old_string.
		if st, err := os.Stat(p); err == nil && st.Size() > 0 {
			return "", fmt.Errorf("%s already exists; to change it, pass the lines to replace as old_string", in.Path)
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(p, []byte(in.NewString), 0o644); err != nil {
			return "", err
		}
		return fmt.Sprintf("wrote %s (%d bytes)", in.Path, len(in.NewString)), nil
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	content := string(data)
	note := ""
	switch n := strings.Count(content, in.OldString); n {
	case 1:
		content = strings.Replace(content, in.OldString, in.NewString, 1)
	case 0:
		// Exact match failed: retry ignoring whitespace differences, but
		// only accept a unique match.
		switch ms := findLoose(content, in.OldString); len(ms) {
		case 1:
			content = applyLoose(content, ms[0], in.NewString)
			note = " (matched ignoring whitespace differences; indentation follows the file)"
		case 0:
			return "", fmt.Errorf("old_string not found in %s. %s", in.Path, mismatchHint(content, in.OldString))
		default:
			starts := make([]int, len(ms))
			for i, m := range ms {
				starts[i] = m.startLine
			}
			return "", fmt.Errorf("old_string matches %d places in %s (ignoring whitespace). %s", len(ms), in.Path, ambiguityHint(content, starts))
		}
	default:
		return "", fmt.Errorf("old_string occurs %d times in %s. %s", n, in.Path, ambiguityHint(content, exactStarts(content, in.OldString)))
	}
	st, _ := os.Stat(p)
	if err := os.WriteFile(p, []byte(content), st.Mode().Perm()); err != nil {
		return "", err
	}
	return fmt.Sprintf("edited %s%s", in.Path, note), nil
}

// --------------------------------------------------------------------- bash

type bashIn struct {
	Command        string `json:"command" jsonschema:"required" jsonschema_description:"The shell command to run"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty" jsonschema_description:"Timeout in seconds (default 60, max 300)"`
}

func (w Workspace) bash(ctx context.Context, in bashIn) (string, error) {
	timeout := time.Duration(in.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	timeout = min(timeout, 300*time.Second)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "bash", "-c", in.Command)
	cmd.Dir = w.Root
	cmd.Stdin = nil
	// Own process group, so a timeout kills the whole pipeline, not just bash.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	out, err := cmd.CombinedOutput()

	res := Truncate(string(out), MaxOutput)
	var exitErr *exec.ExitError
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		res += fmt.Sprintf("\n[killed: timed out after %s]", timeout)
	case errors.As(err, &exitErr):
		res += fmt.Sprintf("\n[exit code %d]", exitErr.ExitCode())
	case err != nil:
		return "", err
	default:
		res += "\n[exit code 0]"
	}
	if err != nil {
		if h := commandHint(in.Command, string(out)); h != "" {
			res += "\n[hint: " + h + "]"
		}
	}
	return strings.TrimLeft(res, "\n"), nil
}

// goTestFile matches `go test` given .go files, and goTestBarePkg a relative
// package path without the leading "./" (e.g. `go test mathx/...`).
var (
	goTestFile    = regexp.MustCompile(`\bgo\s+test\b[^|;&]*\s\S+\.go\b`)
	goTestBarePkg = regexp.MustCompile(`\bgo\s+test\b[^|;&]*\s[a-zA-Z_][\w-]*/`)
)

// commandHint explains well-known command mistakes whose error output
// misleads a model. `go test x_test.go` compiles only the listed files, so
// it fails with "undefined: Foo" even when the code is correct, and models
// then go on to "fix" code that isn't broken.
func commandHint(command, output string) string {
	switch {
	case goTestFile.MatchString(command):
		return "go test with .go file arguments compiles only those files, so names from the rest of the package are undefined. Run the package instead: go test ./... or go test ./<dir>"
	case goTestBarePkg.MatchString(command) && strings.Contains(output, "is not in std"):
		return "relative package paths need a leading ./ (e.g. go test ./mathx/...), or run go test ./..."
	}
	return ""
}
