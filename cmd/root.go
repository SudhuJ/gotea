// Package cmd wires the Cobra command tree. Each command builds what it
// needs through setup(), so `gotea --version` never touches the network or
// starts MCP servers and stays as fast as the binary can start.
package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/openai/openai-go"
	"github.com/openai/openai-go/option"
	"github.com/spf13/cobra"

	"gotea/internal/agent"
	"gotea/internal/config"
	"gotea/internal/mcp"
	"gotea/internal/tools"
)

var version = "dev" // set by -ldflags "-X gotea/cmd.version=..."

type globalFlags struct {
	configPath string
	model      string
	baseURL    string
	dir        string
	yes        bool
	noMCP      bool
	maxSteps   int
	think      string
	contextTok int
}

var flags globalFlags

var rootCmd = &cobra.Command{
	Use:   "gotea",
	Short: "A terminal coding agent with MCP tool support",
	Long: `gotea connects an LLM (any OpenAI-compatible API, Ollama by default)
to built-in coding tools and to tools discovered at runtime from MCP servers.

Run with no arguments for the interactive UI, or use "gotea run" for
one-shot, scriptable tasks.`,
	Version:       version,
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runTUI(cmd.Context())
	},
}

func Execute() {
	if err := rootCmd.ExecuteContext(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func init() {
	pf := rootCmd.PersistentFlags()
	pf.StringVar(&flags.configPath, "config", "", "config file (default "+config.DefaultPath()+")")
	pf.StringVarP(&flags.model, "model", "m", "", "model name (env LLM_MODEL, default "+config.DefaultModel+")")
	pf.StringVar(&flags.baseURL, "base-url", "", "OpenAI-compatible base URL (env LLM_BASE_URL)")
	pf.StringVarP(&flags.dir, "dir", "C", ".", "workspace root")
	pf.BoolVarP(&flags.yes, "yes", "y", false, "approve all file edits, shell commands and MCP calls without asking")
	pf.BoolVar(&flags.noMCP, "no-mcp", false, "don't start MCP servers")
	pf.IntVar(&flags.maxSteps, "max-steps", 25, "max model round trips per message")
	pf.IntVar(&flags.contextTok, "context", 0, "model context window in tokens; old tool outputs are trimmed to fit (default: auto, 4096 for Ollama)")
	pf.StringVar(&flags.think, "think", "", `reasoning for thinking models on Ollama: "on", "off" or "" (model default)`)
}

// session bundles everything a command needs to talk to the model.
type session struct {
	cfg   *config.Config
	agent *agent.Agent
	reg   *tools.Registry
	mcp   *mcp.Manager
	root  string
}

func (s *session) Close() {
	if s.mcp != nil {
		s.mcp.Close()
	}
}

// setup loads config, starts MCP servers and builds the agent. approve may
// be nil (approve everything).
func setup(ctx context.Context, approve func(context.Context, agent.ToolCall) bool) (*session, error) {
	cfg, err := config.Load(flags.configPath)
	if err != nil {
		return nil, err
	}
	if flags.model != "" {
		cfg.Model = flags.model
	}
	if flags.baseURL != "" {
		cfg.BaseURL = flags.baseURL
	}
	if flags.contextTok > 0 {
		cfg.ContextTokens = flags.contextTok
	}
	root, err := filepath.Abs(flags.dir)
	if err != nil {
		return nil, err
	}
	if st, err := os.Stat(root); err != nil || !st.IsDir() {
		return nil, fmt.Errorf("workspace %s is not a directory", root)
	}

	s := &session{cfg: cfg, root: root, reg: tools.NewRegistry()}
	if err := s.reg.Add(tools.Builtin(root)...); err != nil {
		return nil, err
	}
	if !flags.noMCP && len(cfg.MCPServers) > 0 {
		s.mcp = mcp.Connect(ctx, cfg.MCPServers, 30*time.Second)
		for name, err := range s.mcp.Errors {
			fmt.Fprintf(os.Stderr, "warning: MCP server %q failed: %v\n", name, err)
		}
		if err := s.reg.Add(s.mcp.Tools()...); err != nil {
			s.Close()
			return nil, err
		}
	}

	client := openai.NewClient(
		option.WithBaseURL(cfg.BaseURL),
		option.WithAPIKey(cfg.APIKey),
		option.WithMaxRetries(2),
	)
	var reqOpts []agent.RequestOption
	switch flags.think {
	case "on":
		reqOpts = append(reqOpts, option.WithJSONSet("think", true))
	case "off":
		reqOpts = append(reqOpts, option.WithJSONSet("think", false))
	}
	if flags.yes {
		approve = nil
	}
	s.agent = agent.New(client, s.reg, agent.Config{
		Model:          cfg.Model,
		System:         agent.SystemPrompt(root),
		MaxSteps:       flags.maxSteps,
		Approve:        approve,
		RequestOptions: reqOpts,
		ContextTokens:  cfg.ContextTokens,
	})
	return s, nil
}
