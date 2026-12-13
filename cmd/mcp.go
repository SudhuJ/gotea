package cmd

import (
	"fmt"
	"os"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"gotea/internal/config"
	"gotea/internal/mcp"
)

var mcpCmd = &cobra.Command{
	Use:   "mcp",
	Short: "Inspect configured MCP servers",
}

var mcpListCmd = &cobra.Command{
	Use:   "list",
	Short: "Connect to every configured MCP server and list its tools",
	RunE: func(cmd *cobra.Command, _ []string) error {
		cfg, err := config.Load(flags.configPath)
		if err != nil {
			return err
		}
		if len(cfg.MCPServers) == 0 {
			fmt.Printf("No MCP servers configured. Add an \"mcpServers\" block to %s, e.g.\n\n", config.DefaultPath())
			fmt.Println(`{
  "mcpServers": {
    "fs": { "command": "npx", "args": ["-y", "@modelcontextprotocol/server-filesystem", "."] }
  }
}`)
			return nil
		}
		t0 := time.Now()
		m := mcp.Connect(cmd.Context(), cfg.MCPServers, 30*time.Second)
		defer m.Close()
		total := time.Since(t0)

		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		for _, s := range m.Servers {
			fmt.Fprintf(w, "%s\t%d tools\tconnected in %s\n", s.Name, len(s.Tools), s.Elapsed.Round(time.Millisecond))
			for _, t := range s.Tools {
				rw := "read-only"
				if t.Mutating {
					rw = "needs approval"
				}
				fmt.Fprintf(w, "  %s\t%s\t%s\n", t.Name, rw, oneLine(t.Description, 70))
			}
		}
		for name, err := range m.Errors {
			fmt.Fprintf(w, "%s\tFAILED\t%v\n", name, err)
		}
		w.Flush()
		fmt.Printf("\n%d servers connected concurrently in %s\n", len(m.Servers), total.Round(time.Millisecond))
		return nil
	},
}

func init() {
	mcpCmd.AddCommand(mcpListCmd)
	rootCmd.AddCommand(mcpCmd)
}
