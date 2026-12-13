package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"gotea/internal/agent"
)

var (
	runJSON    bool
	runVerbose bool
)

var runCmd = &cobra.Command{
	Use:   "run [task...]",
	Short: "Run one task non-interactively and print the answer",
	Long: `Run a single task to completion without the interactive UI.

The answer streams to stdout and tool activity goes to stderr, so the output
can be piped. With --json a single JSON object with the answer, step count,
token usage and timings is printed instead (used by "gotea eval").
Pass "-" to read the task from stdin.

Without --yes, mutating tool calls ask for confirmation on the terminal, and
are denied when there is no terminal.`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		task := strings.Join(args, " ")
		if task == "-" {
			b, err := io.ReadAll(os.Stdin)
			if err != nil {
				return err
			}
			task = string(b)
		}
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer stop()

		s, err := setup(ctx, ttyApprove)
		if err != nil {
			return err
		}
		defer s.Close()

		res, err := s.agent.Send(ctx, task, func(e agent.Event) { printEvent(e, !runJSON) })
		if runJSON {
			out := struct {
				agent.Result
				Model string `json:"model"`
				Error string `json:"error,omitempty"`
			}{Result: res, Model: s.cfg.Model}
			if err != nil {
				out.Error = err.Error()
			}
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			if encErr := enc.Encode(out); encErr != nil {
				return encErr
			}
			if err != nil && !errors.Is(err, agent.ErrMaxSteps) {
				os.Exit(1)
			}
			return nil
		}
		fmt.Println()
		fmt.Fprintf(os.Stderr, "\x1b[2m[%d steps · %d tool calls · %d+%d tokens · %s]\x1b[0m\n",
			res.Steps, res.ToolCalls, res.Usage.PromptTokens, res.Usage.CompletionTokens, res.Duration.Round(1e6))
		return err
	},
}

func init() {
	runCmd.Flags().BoolVar(&runJSON, "json", false, "print a JSON result instead of streaming text")
	runCmd.Flags().BoolVarP(&runVerbose, "verbose", "v", false, "also print reasoning and tool output to stderr")
	rootCmd.AddCommand(runCmd)
}

func printEvent(e agent.Event, streamText bool) {
	const dim, reset = "\x1b[2m", "\x1b[0m"
	switch e := e.(type) {
	case agent.TextDelta:
		if streamText {
			fmt.Print(e.Text)
		}
	case agent.ReasoningDelta:
		if runVerbose {
			fmt.Fprint(os.Stderr, dim+e.Text+reset)
		}
	case agent.ContextTrimmed:
		fmt.Fprintf(os.Stderr, "%s%s%s\n", dim, e, reset)
	case agent.ToolCallStart:
		fmt.Fprintf(os.Stderr, "%s→ %s %s%s\n", dim, e.Name, oneLine(e.Args, 120), reset)
	case agent.ToolCallEnd:
		switch {
		case e.Denied:
			fmt.Fprintf(os.Stderr, "%s✗ %s denied%s\n", dim, e.Name, reset)
		case e.Err != nil:
			fmt.Fprintf(os.Stderr, "%s✗ %s: %s%s\n", dim, e.Name, oneLine(e.Err.Error(), 160), reset)
		case runVerbose:
			fmt.Fprintf(os.Stderr, "%s✓ %s (%s)\n%s%s\n", dim, e.Name, e.Duration.Round(1e6), oneLine(e.Output, 400), reset)
		}
	}
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		s = s[:n] + "…"
	}
	return s
}

// ttyApprove asks on the controlling terminal. Without one (CI, pipes) it
// denies, which is the safe default; pass --yes to allow everything.
func ttyApprove(_ context.Context, c agent.ToolCall) bool {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer tty.Close()
	fmt.Fprintf(tty, "\x1b[33mAllow %s %s? [y/N] \x1b[0m", c.Name, oneLine(string(c.Args), 200))
	line, _ := bufio.NewReader(tty).ReadString('\n')
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), "y")
}
