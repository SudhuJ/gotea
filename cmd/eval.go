package cmd

import (
	"fmt"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"gotea/internal/agent"
	"gotea/internal/eval"
	"gotea/internal/tools"
)

var evalOpts struct {
	tasks    string
	runs     int
	only     string
	agentCmd string
	label    string
	timeout  time.Duration
	out      string
	priceIn  float64
	priceOut float64
}

var evalCmd = &cobra.Command{
	Use:   "eval",
	Short: "Run the eval suite and report accuracy, cost and latency",
	Long: `Run every task in the suite against an agent and grade it with
deterministic checks. Each attempt gets a fresh copy of its fixture.

By default the agent under test is gotea itself, run in-process with the
current --model/--base-url, with tools auto-approved. To compare another
agent CLI, pass --agent-cmd with {prompt} as a placeholder, for example:

  gotea eval --label opencode \
    --agent-cmd 'opencode run -m ollama/qwen3:4b-instruct {prompt}'

Results are written as JSON and markdown to --out.`,
	RunE: func(cmd *cobra.Command, _ []string) error {
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
		defer stop()

		suite, err := eval.Load(evalOpts.tasks)
		if err != nil {
			return err
		}
		var runner eval.Runner
		model := flags.model
		if evalOpts.agentCmd != "" {
			label := evalOpts.label
			if label == "" {
				label = strings.Fields(evalOpts.agentCmd)[0]
			}
			runner = eval.External{Label: label, Template: evalOpts.agentCmd}
		} else {
			flags.yes = true // nobody is there to approve
			s, err := setup(ctx, nil)
			if err != nil {
				return err
			}
			defer s.Close()
			model = s.cfg.Model
			label := evalOpts.label
			if label == "" {
				label = "gotea"
			}
			// Each attempt gets a fresh agent whose built-in tools are rooted
			// in that attempt's temp workspace. MCP tools are shared.
			mcpTools := []tools.Tool{}
			if s.mcp != nil {
				mcpTools = s.mcp.Tools()
			}
			base := s.agent
			runner = eval.InProcess{Label: label, New: func(dir string) *agent.Agent {
				reg := tools.NewRegistry()
				_ = reg.Add(tools.Builtin(dir)...)
				_ = reg.Add(mcpTools...)
				return base.Clone(reg, agent.SystemPrompt(dir))
			}}
		}

		var only []string
		if evalOpts.only != "" {
			only = strings.Split(evalOpts.only, ",")
		}
		fmt.Fprintf(os.Stderr, "eval: %s on %s, %d tasks × %d runs\n", runner.Name(), model, len(suite.Tasks), evalOpts.runs)
		rep, err := suite.Run(ctx, runner, model, eval.Options{
			Runs: evalOpts.runs, Timeout: evalOpts.timeout, Only: only,
			Progress: func(a eval.Attempt) {
				mark := "\x1b[32mPASS\x1b[0m"
				if !a.Pass {
					mark = "\x1b[31mFAIL\x1b[0m"
				}
				fmt.Fprintf(os.Stderr, "  %s %-16s run %d  %6.1fs  %2d steps  %s\n", mark, a.Task, a.Run,
					float64(a.LatencyMS)/1000, a.Steps, oneLine(a.Answer, 60))
			},
		})
		if rep == nil {
			return err
		}
		rep.PriceIn, rep.PriceOut = evalOpts.priceIn, evalOpts.priceOut
		path, saveErr := rep.Save(evalOpts.out)
		fmt.Println(rep.Markdown())
		if saveErr != nil {
			return saveErr
		}
		fmt.Fprintf(os.Stderr, "saved %s\n", path)
		return err
	},
}

func init() {
	f := evalCmd.Flags()
	f.StringVar(&evalOpts.tasks, "tasks", "eval/tasks.yaml", "tasks file (fixtures are read from testdata/ next to it)")
	f.IntVar(&evalOpts.runs, "runs", 1, "attempts per task (pass rate over runs smooths out sampling noise)")
	f.StringVar(&evalOpts.only, "only", "", "comma-separated task ids to run")
	f.StringVar(&evalOpts.agentCmd, "agent-cmd", "", "evaluate an external agent CLI instead; {prompt} is replaced by the task")
	f.StringVar(&evalOpts.label, "label", "", "name for this agent in the report")
	f.DurationVar(&evalOpts.timeout, "timeout", 10*time.Minute, "per-attempt timeout")
	f.StringVar(&evalOpts.out, "out", "eval/results", "directory for JSON and markdown reports")
	f.Float64Var(&evalOpts.priceIn, "price-in", 0, "USD per 1M input tokens, for the cost estimate (0 for local models)")
	f.Float64Var(&evalOpts.priceOut, "price-out", 0, "USD per 1M output tokens")
	rootCmd.AddCommand(evalCmd)
}
