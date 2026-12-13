package cmd

import (
	"context"
	"fmt"
	"os"
	"strings"

	"gotea/internal/tui"
)

func runTUI(ctx context.Context) error {
	bridge := &tui.Bridge{}
	s, err := setup(ctx, bridge.Approve)
	if err != nil {
		return err
	}
	defer s.Close()

	var info strings.Builder
	fmt.Fprintf(&info, "gotea %s · %s @ %s\nworkspace %s", version, s.cfg.Model, s.cfg.BaseURL, s.root)
	if s.mcp != nil {
		for _, srv := range s.mcp.Servers {
			fmt.Fprintf(&info, "\nmcp %s: %d tools", srv.Name, len(srv.Tools))
		}
		for name, err := range s.mcp.Errors {
			fmt.Fprintf(&info, "\nmcp %s: FAILED (%v)", name, err)
		}
	}
	if flags.yes {
		info.WriteString("\n--yes: all tool calls are auto-approved")
	}
	info.WriteString("\ntype /help for commands")

	stats, err := tui.Run(tui.New(s.agent, s.reg, bridge, info.String()))
	tui.WriteStats(stats)
	if stats.Frames > 0 {
		fmt.Fprintln(os.Stderr, stats)
	}
	return err
}
