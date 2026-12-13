// Command bench compares gotea against another terminal agent CLI on the
// costs that come from the runtime rather than the model:
//
//   - binary size on disk
//   - cold start: wall time and peak RSS of `<bin> --version`
//   - time until the interactive UI first paints, in a pseudo-terminal
//   - resident memory of the whole process tree once the UI is idle
//   - optionally, wall time and peak RSS of one headless task (--task)
//
// It needs only Linux /proc and util-linux `script` (for the pty).
//
//	go run ./bench --a ./gotea --b ~/.opencode/bin/opencode
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type target struct {
	Name    string `json:"name"`
	Bin     string `json:"bin"`
	Version string `json:"version"`

	SizeMB         float64 `json:"binary_mb"`
	StartP50MS     float64 `json:"start_p50_ms"`
	StartMinMS     float64 `json:"start_min_ms"`
	StartRSSMB     float64 `json:"start_peak_rss_mb"`
	FirstPaintMS   float64 `json:"tui_first_paint_ms"`
	IdleRSSMB      float64 `json:"tui_idle_tree_rss_mb"`
	IdleProcs      int     `json:"tui_idle_processes"`
	TaskWallS      float64 `json:"task_wall_s,omitempty"`
	TaskPeakRSSMB  float64 `json:"task_peak_rss_mb,omitempty"`
	TaskOutputHead string  `json:"task_output_head,omitempty"`
}

func main() {
	var (
		a, b         = flag.String("a", "./gotea", "first binary"), flag.String("b", "", "second binary (optional)")
		runs         = flag.Int("runs", 20, "cold start repetitions")
		idle         = flag.Duration("idle", 4*time.Second, "how long to let the TUI settle before sampling memory")
		task         = flag.String("task", "", "optional headless task prompt to time end to end")
		aTask, bTask = flag.String("a-task", "{bin} run --yes --no-mcp {prompt}", "command template for --task on -a"), flag.String("b-task", "{bin} run {prompt}", "command template for --task on -b")
		taskDir      = flag.String("task-dir", "eval/testdata/goapp", "directory to run --task in (copied first)")
		out          = flag.String("out", "bench/results", "directory for the JSON result")
	)
	flag.Parse()

	var ts []*target
	for _, p := range []struct{ bin, tmpl string }{{*a, *aTask}, {*b, *bTask}} {
		if p.bin == "" {
			continue
		}
		bin, err := resolve(p.bin)
		if err != nil {
			fatal(err)
		}
		t := &target{Name: filepath.Base(bin), Bin: bin}
		fmt.Fprintf(os.Stderr, "== %s\n", bin)
		measure(t, *runs, *idle)
		if *task != "" {
			runTask(t, p.tmpl, *task, *taskDir)
		}
		ts = append(ts, t)
	}
	report(ts)
	if err := os.MkdirAll(*out, 0o755); err == nil {
		p := filepath.Join(*out, time.Now().Format("20060102-150405")+".json")
		data, _ := json.MarshalIndent(ts, "", "  ")
		if os.WriteFile(p, data, 0o644) == nil {
			fmt.Fprintln(os.Stderr, "saved", p)
		}
	}
}

func resolve(p string) (string, error) {
	if strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		p = filepath.Join(home, p[2:])
	}
	if !strings.Contains(p, "/") {
		lp, err := exec.LookPath(p)
		if err != nil {
			return "", err
		}
		p = lp
	}
	p, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(p)
}

func measure(t *target, runs int, idle time.Duration) {
	if st, err := os.Stat(t.Bin); err == nil {
		t.SizeMB = float64(st.Size()) / (1 << 20)
	}
	if out, err := exec.Command(t.Bin, "--version").Output(); err == nil {
		t.Version = strings.TrimSpace(string(out))
	}

	// Cold start. One warm-up run fills the page cache so every tool is
	// measured from the same (warm disk cache) state.
	_, _ = exec.Command(t.Bin, "--version").Output()
	var walls []float64
	var peak int64
	for range runs {
		cmd := exec.Command(t.Bin, "--version")
		t0 := time.Now()
		if err := cmd.Run(); err != nil {
			fatal(fmt.Errorf("%s --version: %w", t.Bin, err))
		}
		walls = append(walls, ms(time.Since(t0)))
		peak = max(peak, cmd.ProcessState.SysUsage().(*syscall.Rusage).Maxrss)
	}
	sort.Float64s(walls)
	t.StartP50MS, t.StartMinMS = walls[len(walls)/2], walls[0]
	t.StartRSSMB = float64(peak) / 1024
	fmt.Fprintf(os.Stderr, "   start  p50 %.1fms  min %.1fms  rss %.1fMB\n", t.StartP50MS, t.StartMinMS, t.StartRSSMB)

	// Interactive UI in a pty: time to first paint, then idle memory.
	cmd := exec.Command("script", "-qfec", "stty cols 120 rows 40; exec "+t.Bin, "/dev/null")
	cmd.Dir, _ = os.MkdirTemp("", "bench-tui-")
	defer os.RemoveAll(cmd.Dir)
	stdin, _ := cmd.StdinPipe() // keep stdin open so the TUI doesn't see EOF
	defer stdin.Close()
	stdout, _ := cmd.StdoutPipe()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	t0 := time.Now()
	if err := cmd.Start(); err != nil {
		fatal(err)
	}
	painted := make(chan time.Duration, 1)
	go func() {
		// "First paint" = the UI has written a screenful's worth of output
		// (>= 1 KiB), not just the alt-screen escape.
		var n int
		buf := make([]byte, 4096)
		sent := false
		for {
			k, err := stdout.Read(buf)
			n += k
			// Behave like a real terminal: answer the colour and cursor
			// queries TUIs send at startup. Without this, any TUI that asks
			// blocks until its query times out, which measures the harness,
			// not the program.
			chunk := string(buf[:k])
			for _, q := range terminalQueries {
				if strings.Contains(chunk, q.ask) {
					_, _ = io.WriteString(stdin, q.reply)
				}
			}
			if !sent && n >= 1024 {
				painted <- time.Since(t0)
				sent = true
			}
			if err != nil {
				if !sent {
					painted <- -1
				}
				return
			}
		}
	}()
	select {
	case d := <-painted:
		t.FirstPaintMS = ms(d)
	case <-time.After(30 * time.Second):
		t.FirstPaintMS = -1
	}
	time.Sleep(idle)
	// Sum RSS over the tree below `script`, i.e. the agent and any helper
	// processes (servers, LSPs, workers) it started.
	child := children(cmd.Process.Pid)
	var rssKB int64
	var procs int
	for _, pid := range child {
		for _, p := range tree(pid) {
			rssKB += rss(p)
			procs++
		}
	}
	t.IdleRSSMB, t.IdleProcs = float64(rssKB)/1024, procs
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	_ = cmd.Wait()
	fmt.Fprintf(os.Stderr, "   tui    first paint %.0fms  idle rss %.1fMB in %d processes\n", t.FirstPaintMS, t.IdleRSSMB, t.IdleProcs)
}

var terminalQueries = []struct{ ask, reply string }{
	{"\x1b]11;?", "\x1b]11;rgb:1e1e/1e1e/1e1e\x1b\\"}, // background colour
	{"\x1b]10;?", "\x1b]10;rgb:d4d4/d4d4/d4d4\x1b\\"}, // foreground colour
	{"\x1b[6n", "\x1b[1;1R"},                          // cursor position
	{"\x1b[c", "\x1b[?62;22c"},                        // primary device attributes
}

func runTask(t *target, tmpl, prompt, dir string) {
	work, _ := os.MkdirTemp("", "bench-task-")
	defer os.RemoveAll(work)
	if err := exec.Command("cp", "-r", dir+"/.", work).Run(); err != nil {
		fatal(err)
	}
	line := strings.NewReplacer("{bin}", t.Bin, "{prompt}", "'"+strings.ReplaceAll(prompt, "'", `'\''`)+"'").Replace(tmpl)
	cmd := exec.Command("bash", "-c", "exec "+line)
	cmd.Dir = work
	t0 := time.Now()
	out, err := cmd.Output()
	t.TaskWallS = time.Since(t0).Seconds()
	if cmd.ProcessState != nil {
		// RUSAGE of the waited process: its own peak RSS (children it
		// waited on are included in the kernel's accounting for it).
		t.TaskPeakRSSMB = float64(cmd.ProcessState.SysUsage().(*syscall.Rusage).Maxrss) / 1024
	}
	head := strings.TrimSpace(string(out))
	if len(head) > 160 {
		head = head[:160] + "…"
	}
	t.TaskOutputHead = head
	if err != nil {
		t.TaskOutputHead = "ERROR " + err.Error() + ": " + head
	}
	fmt.Fprintf(os.Stderr, "   task   %.1fs  peak rss %.1fMB  → %s\n", t.TaskWallS, t.TaskPeakRSSMB, t.TaskOutputHead)
}

func children(pid int) []int {
	var out []int
	tasks, _ := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/children", pid))
	for _, f := range tasks {
		b, _ := os.ReadFile(f)
		for _, s := range strings.Fields(string(b)) {
			if n, err := strconv.Atoi(s); err == nil {
				out = append(out, n)
			}
		}
	}
	return out
}

func tree(pid int) []int {
	out := []int{pid}
	for _, c := range children(pid) {
		out = append(out, tree(c)...)
	}
	return out
}

func rss(pid int) int64 {
	f, err := os.Open(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "VmRSS:"); ok {
			n, _ := strconv.ParseInt(strings.Fields(v)[0], 10, 64)
			return n
		}
	}
	return 0
}

func report(ts []*target) {
	row := func(label string, f func(*target) string) {
		fmt.Printf("| %s |", label)
		for _, t := range ts {
			fmt.Printf(" %s |", f(t))
		}
		fmt.Println()
	}
	fmt.Printf("\n| metric |")
	for _, t := range ts {
		fmt.Printf(" %s %s |", t.Name, t.Version)
	}
	fmt.Printf("\n|---|%s\n", strings.Repeat("---|", len(ts)))
	row("binary size", func(t *target) string { return fmt.Sprintf("%.1f MB", t.SizeMB) })
	row("cold start p50 (`--version`)", func(t *target) string { return fmt.Sprintf("%.1f ms", t.StartP50MS) })
	row("cold start peak RSS", func(t *target) string { return fmt.Sprintf("%.1f MB", t.StartRSSMB) })
	row("TUI first paint", func(t *target) string { return fmt.Sprintf("%.0f ms", t.FirstPaintMS) })
	row("TUI idle RSS (process tree)", func(t *target) string { return fmt.Sprintf("%.1f MB (%d procs)", t.IdleRSSMB, t.IdleProcs) })
	if len(ts) > 0 && ts[0].TaskWallS > 0 {
		row("headless task wall time", func(t *target) string { return fmt.Sprintf("%.1f s", t.TaskWallS) })
		row("headless task peak RSS", func(t *target) string { return fmt.Sprintf("%.1f MB", t.TaskPeakRSSMB) })
	}
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "bench:", err)
	os.Exit(1)
}
