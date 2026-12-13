// Package eval runs a suite of coding tasks against an agent and measures
// accuracy (checks passed), cost (tokens) and latency. Every attempt runs in
// a fresh copy of a fixture directory and is graded by deterministic checks
// on the final answer and the files, never by another LLM.
//
// The agent under test is either gotea itself (in-process, with full token
// and step accounting) or any external CLI (e.g. opencode) given as a
// command template, which is timed end to end.
package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"gotea/internal/agent"
)

// ------------------------------------------------------------------ suite

type Check struct {
	Type    string `yaml:"type" json:"type"`
	Path    string `yaml:"path,omitempty" json:"path,omitempty"`
	Value   string `yaml:"value,omitempty" json:"value,omitempty"`
	Pattern string `yaml:"pattern,omitempty" json:"pattern,omitempty"`
	Run     string `yaml:"run,omitempty" json:"run,omitempty"`
}

type Task struct {
	ID       string  `yaml:"id"`
	Category string  `yaml:"category"`
	Fixture  string  `yaml:"fixture"`
	Prompt   string  `yaml:"prompt"`
	Checks   []Check `yaml:"checks"`
}

type Suite struct {
	Tasks []Task `yaml:"tasks"`
	// FixtureDir holds one directory per fixture name.
	FixtureDir string `yaml:"-"`
}

// Load reads a tasks file. Fixtures are looked up in testdata/ next to it.
func Load(path string) (*Suite, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var s Suite
	if err := yaml.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	s.FixtureDir = filepath.Join(filepath.Dir(path), "testdata")
	seen := map[string]bool{}
	for _, t := range s.Tasks {
		if seen[t.ID] {
			return nil, fmt.Errorf("duplicate task id %q", t.ID)
		}
		seen[t.ID] = true
		if _, err := os.Stat(filepath.Join(s.FixtureDir, t.Fixture)); err != nil {
			return nil, fmt.Errorf("task %s: fixture %q: %w", t.ID, t.Fixture, err)
		}
		for _, c := range t.Checks {
			if err := c.validate(); err != nil {
				return nil, fmt.Errorf("task %s: %w", t.ID, err)
			}
		}
	}
	return &s, nil
}

func (c Check) validate() error {
	switch c.Type {
	case "answer_contains", "file_contains", "file_not_contains":
		if c.Value == "" {
			return fmt.Errorf("%s needs value", c.Type)
		}
	case "answer_regex", "answer_not_regex", "file_regex":
		if _, err := regexp.Compile(c.Pattern); err != nil {
			return fmt.Errorf("%s: %w", c.Type, err)
		}
	case "command":
		if c.Run == "" {
			return fmt.Errorf("command needs run")
		}
	default:
		return fmt.Errorf("unknown check type %q", c.Type)
	}
	if strings.HasPrefix(c.Type, "file_") && c.Path == "" {
		return fmt.Errorf("%s needs path", c.Type)
	}
	return nil
}

// ----------------------------------------------------------------- runners

// Outcome is what an agent produced for one attempt.
type Outcome struct {
	Answer     string
	Steps      int
	ToolCalls  int
	ToolErrors int
	Usage      agent.Usage
	FirstToken time.Duration
	Err        error
	Transcript string // tool activity, for debugging failures
}

// Runner executes one task prompt inside workspace dir.
type Runner interface {
	Name() string
	Run(ctx context.Context, dir, prompt string) Outcome
}

// InProcess runs gotea's own agent loop directly.
type InProcess struct {
	Label string
	// New builds a fresh agent rooted at dir (fresh history per attempt).
	New func(dir string) *agent.Agent
}

func (r InProcess) Name() string { return r.Label }

func (r InProcess) Run(ctx context.Context, dir, prompt string) Outcome {
	var tr strings.Builder
	res, err := r.New(dir).Send(ctx, prompt, func(e agent.Event) {
		switch e := e.(type) {
		case agent.ToolCallStart:
			fmt.Fprintf(&tr, "→ %s %s\n", e.Name, e.Args)
		case agent.ToolCallEnd:
			if e.Err != nil {
				fmt.Fprintf(&tr, "  ✗ %v\n", e.Err)
			}
		case agent.ContextTrimmed:
			fmt.Fprintf(&tr, "  %s\n", e)
		}
	})
	return Outcome{
		Answer: res.Text, Steps: res.Steps, ToolCalls: res.ToolCalls, ToolErrors: res.ToolErrors,
		Usage: res.Usage, FirstToken: res.FirstToken, Err: err, Transcript: tr.String(),
	}
}

// External runs another agent CLI. Template is a shell command where
// {prompt} is replaced by the shell-quoted prompt; it runs in the workspace,
// and its stdout is taken as the answer.
type External struct {
	Label    string
	Template string
}

func (r External) Name() string { return r.Label }

func (r External) Run(ctx context.Context, dir, prompt string) Outcome {
	cmdline := strings.ReplaceAll(r.Template, "{prompt}", shellQuote(prompt))
	cmd := exec.CommandContext(ctx, "bash", "-c", cmdline)
	cmd.Dir = dir
	cmd.Stdin = nil
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err != nil {
		err = fmt.Errorf("%w: %s", err, tail(stderr.String(), 300))
	}
	return Outcome{Answer: stripANSI(stdout.String()), Err: err, Transcript: tail(stderr.String(), 2000)}
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

var ansiRe = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)

func stripANSI(s string) string { return ansiRe.ReplaceAllString(s, "") }

func tail(s string, n int) string {
	if len(s) > n {
		return "…" + s[len(s)-n:]
	}
	return s
}

// ------------------------------------------------------------------ results

type CheckResult struct {
	Check
	Pass   bool   `json:"pass"`
	Detail string `json:"detail,omitempty"`
}

type Attempt struct {
	Task       string        `json:"task"`
	Category   string        `json:"category"`
	Run        int           `json:"run"`
	Pass       bool          `json:"pass"`
	Checks     []CheckResult `json:"checks"`
	Answer     string        `json:"answer"`
	Error      string        `json:"error,omitempty"`
	Steps      int           `json:"steps"`
	ToolCalls  int           `json:"tool_calls"`
	ToolErrors int           `json:"tool_errors"`
	Usage      agent.Usage   `json:"usage"`
	LatencyMS  int64         `json:"latency_ms"`
	FirstTokMS int64         `json:"first_token_ms"`
	Transcript string        `json:"transcript,omitempty"`
}

type Report struct {
	Agent      string    `json:"agent"`
	Model      string    `json:"model"`
	StartedAt  time.Time `json:"started_at"`
	Runs       int       `json:"runs_per_task"`
	Attempts   []Attempt `json:"attempts"`
	PriceIn    float64   `json:"price_in_per_mtok"`
	PriceOut   float64   `json:"price_out_per_mtok"`
	TotalWallS float64   `json:"total_wall_s"`
}

type Options struct {
	Runs     int
	Timeout  time.Duration
	Only     []string
	Progress func(a Attempt)
}

// Run executes every task Runs times, sequentially. A local model on one GPU
// gains nothing from running attempts in parallel, and sequential runs keep
// latency numbers clean.
func (s *Suite) Run(ctx context.Context, r Runner, model string, opt Options) (*Report, error) {
	rep := &Report{Agent: r.Name(), Model: model, StartedAt: time.Now(), Runs: opt.Runs}
	t0 := time.Now()
	for _, t := range s.Tasks {
		if len(opt.Only) > 0 && !slices.Contains(opt.Only, t.ID) {
			continue
		}
		for i := 1; i <= opt.Runs; i++ {
			if ctx.Err() != nil {
				return rep, ctx.Err()
			}
			a, err := s.attempt(ctx, r, t, i, opt.Timeout)
			if err != nil {
				return rep, err
			}
			rep.Attempts = append(rep.Attempts, a)
			if opt.Progress != nil {
				opt.Progress(a)
			}
		}
	}
	rep.TotalWallS = time.Since(t0).Seconds()
	return rep, nil
}

func (s *Suite) attempt(ctx context.Context, r Runner, t Task, run int, timeout time.Duration) (Attempt, error) {
	dir, err := os.MkdirTemp("", "gotea-eval-"+t.ID+"-")
	if err != nil {
		return Attempt{}, err
	}
	defer os.RemoveAll(dir)
	if err := copyDir(filepath.Join(s.FixtureDir, t.Fixture), dir); err != nil {
		return Attempt{}, err
	}

	actx, cancel := context.WithTimeout(ctx, timeout)
	t0 := time.Now()
	out := r.Run(actx, dir, t.Prompt)
	lat := time.Since(t0)
	cancel()

	a := Attempt{
		Task: t.ID, Category: t.Category, Run: run, Answer: out.Answer,
		Steps: out.Steps, ToolCalls: out.ToolCalls, ToolErrors: out.ToolErrors, Usage: out.Usage,
		LatencyMS: lat.Milliseconds(), FirstTokMS: out.FirstToken.Milliseconds(), Transcript: out.Transcript,
	}
	if out.Err != nil {
		a.Error = out.Err.Error()
	}
	a.Pass = out.Err == nil
	for _, c := range t.Checks {
		cr := grade(ctx, c, dir, out.Answer)
		a.Checks = append(a.Checks, cr)
		a.Pass = a.Pass && cr.Pass
	}
	return a, nil
}

func grade(ctx context.Context, c Check, dir, answer string) CheckResult {
	res := CheckResult{Check: c}
	readFile := func() (string, bool) {
		b, err := os.ReadFile(filepath.Join(dir, c.Path))
		if err != nil {
			res.Detail = "file missing: " + c.Path
			return "", false
		}
		return string(b), true
	}
	switch c.Type {
	case "answer_contains":
		res.Pass = strings.Contains(strings.ToLower(answer), strings.ToLower(c.Value))
	case "answer_regex":
		res.Pass = regexp.MustCompile(c.Pattern).MatchString(answer)
	case "answer_not_regex":
		res.Pass = !regexp.MustCompile(c.Pattern).MatchString(answer)
	case "file_contains":
		if s, ok := readFile(); ok {
			res.Pass = strings.Contains(s, c.Value)
		}
	case "file_not_contains":
		if s, ok := readFile(); ok {
			res.Pass = !strings.Contains(s, c.Value)
		}
	case "file_regex":
		if s, ok := readFile(); ok {
			res.Pass = regexp.MustCompile(c.Pattern).MatchString(s)
		}
	case "command":
		cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(cctx, "bash", "-c", c.Run)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		res.Pass = err == nil
		if err != nil {
			res.Detail = tail(strings.TrimSpace(string(out)), 300)
		}
	}
	return res
}

func copyDir(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		info, _ := d.Info()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
		if err != nil {
			return err
		}
		_, err = io.Copy(out, in)
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		return err
	})
}

// ------------------------------------------------------------------ summary

type Summary struct {
	Attempts      int
	Passed        int
	PassRate      float64
	ByCategory    map[string][2]int // passed, total
	P50, P95      time.Duration
	MeanSteps     float64
	MeanToolCalls float64
	ToolErrorRate float64
	TokensIn      int64
	TokensOut     int64
	CostUSD       float64
}

func (r *Report) Summary() Summary {
	s := Summary{Attempts: len(r.Attempts), ByCategory: map[string][2]int{}}
	var lats []time.Duration
	var steps, calls, toolErrs int
	for _, a := range r.Attempts {
		c := s.ByCategory[a.Category]
		c[1]++
		if a.Pass {
			s.Passed++
			c[0]++
		}
		s.ByCategory[a.Category] = c
		lats = append(lats, time.Duration(a.LatencyMS)*time.Millisecond)
		steps += a.Steps
		calls += a.ToolCalls
		toolErrs += a.ToolErrors
		s.TokensIn += a.Usage.PromptTokens
		s.TokensOut += a.Usage.CompletionTokens
	}
	if s.Attempts == 0 {
		return s
	}
	n := float64(s.Attempts)
	s.PassRate = float64(s.Passed) / n
	s.MeanSteps = float64(steps) / n
	s.MeanToolCalls = float64(calls) / n
	if calls > 0 {
		s.ToolErrorRate = float64(toolErrs) / float64(calls)
	}
	sort.Slice(lats, func(i, j int) bool { return lats[i] < lats[j] })
	pct := func(p float64) time.Duration { return lats[min(int(float64(len(lats))*p), len(lats)-1)] }
	s.P50, s.P95 = pct(0.5), pct(0.95)
	s.CostUSD = float64(s.TokensIn)/1e6*r.PriceIn + float64(s.TokensOut)/1e6*r.PriceOut
	return s
}

// Markdown renders a per-task table plus the headline numbers.
func (r *Report) Markdown() string {
	var b strings.Builder
	s := r.Summary()
	fmt.Fprintf(&b, "## %s · %s · %s\n\n", r.Agent, r.Model, r.StartedAt.Format("2006-01-02 15:04"))
	fmt.Fprintf(&b, "| metric | value |\n|---|---|\n")
	fmt.Fprintf(&b, "| pass rate | **%.0f%%** (%d/%d) |\n", s.PassRate*100, s.Passed, s.Attempts)
	cats := make([]string, 0, len(s.ByCategory))
	for c := range s.ByCategory {
		cats = append(cats, c)
	}
	sort.Strings(cats)
	for _, c := range cats {
		v := s.ByCategory[c]
		fmt.Fprintf(&b, "| · %s | %d/%d |\n", c, v[0], v[1])
	}
	fmt.Fprintf(&b, "| latency p50 / p95 | %s / %s |\n", s.P50.Round(100*time.Millisecond), s.P95.Round(100*time.Millisecond))
	if s.TokensIn+s.TokensOut > 0 {
		fmt.Fprintf(&b, "| mean steps / tool calls | %.1f / %.1f |\n", s.MeanSteps, s.MeanToolCalls)
		fmt.Fprintf(&b, "| tool error rate | %.0f%% |\n", s.ToolErrorRate*100)
		fmt.Fprintf(&b, "| tokens in / out | %d / %d |\n", s.TokensIn, s.TokensOut)
		fmt.Fprintf(&b, "| est. cost | $%.4f |\n", s.CostUSD)
	}
	fmt.Fprintf(&b, "| wall time | %.0fs |\n\n", r.TotalWallS)

	fmt.Fprintf(&b, "| task | category | pass | latency | steps | failed checks |\n|---|---|---|---|---|---|\n")
	for _, a := range r.Attempts {
		mark := "✅"
		if !a.Pass {
			mark = "❌"
		}
		var failed []string
		for _, c := range a.Checks {
			if !c.Pass {
				failed = append(failed, c.Type)
			}
		}
		if a.Error != "" {
			failed = append(failed, "error: "+tail(a.Error, 60))
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %.1fs | %d | %s |\n", a.Task, a.Category, mark,
			float64(a.LatencyMS)/1000, a.Steps, strings.Join(failed, ", "))
	}
	return b.String()
}

func (r *Report) Save(dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	name := fmt.Sprintf("%s-%s-%s", r.StartedAt.Format("20060102-150405"), sanitize(r.Agent), sanitize(r.Model))
	p := filepath.Join(dir, name+".json")
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(p, b, 0o644); err != nil {
		return "", err
	}
	return p, os.WriteFile(filepath.Join(dir, name+".md"), []byte(r.Markdown()), 0o644)
}

var unsafe = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

func sanitize(s string) string { return unsafe.ReplaceAllString(s, "_") }
