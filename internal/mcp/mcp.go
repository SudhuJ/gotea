// Package mcp connects to Model Context Protocol servers over stdio,
// discovers their tools at runtime, and adapts each one into a tools.Tool,
// so the agent calls MCP tools exactly like built-in ones.
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"gotea/internal/config"
	"gotea/internal/tools"
)

// Server is one connected MCP server.
type Server struct {
	Name    string
	Session *sdk.ClientSession
	Tools   []tools.Tool
	Elapsed time.Duration // connect + list tools
}

// Manager owns the live sessions and closes them on shutdown.
type Manager struct {
	Servers []*Server
	Errors  map[string]error
}

func (m *Manager) Tools() []tools.Tool {
	var out []tools.Tool
	for _, s := range m.Servers {
		out = append(out, s.Tools...)
	}
	return out
}

func (m *Manager) Close() {
	for _, s := range m.Servers {
		_ = s.Session.Close()
	}
}

// Connect starts every enabled server concurrently. Startup cost is then the
// slowest server rather than the sum of all of them. A server that fails is
// recorded in Errors and skipped: one broken server shouldn't stop the agent.
func Connect(ctx context.Context, servers map[string]config.Server, timeout time.Duration) *Manager {
	m := &Manager{Errors: map[string]error{}}
	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)
	for name, sc := range servers {
		if sc.Disabled {
			continue
		}
		wg.Go(func() {
			cctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			s, err := connectOne(cctx, name, sc)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				m.Errors[name] = err
				return
			}
			m.Servers = append(m.Servers, s)
		})
	}
	wg.Wait()
	// Goroutines finish in random order; sort so tool order is stable.
	sort.Slice(m.Servers, func(i, j int) bool { return m.Servers[i].Name < m.Servers[j].Name })
	return m
}

func connectOne(ctx context.Context, name string, sc config.Server) (*Server, error) {
	t0 := time.Now()
	// The process must outlive the connect timeout, so it is not bound to ctx.
	cmd := exec.Command(sc.Command, sc.Args...)
	cmd.Env = os.Environ()
	for k, v := range sc.Env {
		cmd.Env = append(cmd.Env, k+"="+os.ExpandEnv(v))
	}
	// Server stderr goes to a log file, never to the terminal UI.
	if f := logFile(name); f != nil {
		cmd.Stderr = f
	}
	client := sdk.NewClient(&sdk.Implementation{Name: "gotea", Version: "0.1.0"}, nil)
	session, err := client.Connect(ctx, &sdk.CommandTransport{Command: cmd}, nil)
	if err != nil {
		return nil, fmt.Errorf("start %q: %w", sc.Command, err)
	}
	ts, err := Adapt(ctx, name, session)
	if err != nil {
		_ = session.Close()
		return nil, err
	}
	return &Server{Name: name, Session: session, Tools: ts, Elapsed: time.Since(t0)}, nil
}

func logFile(server string) *os.File {
	dir, err := os.UserCacheDir()
	if err != nil {
		return nil
	}
	dir = filepath.Join(dir, "gotea")
	if os.MkdirAll(dir, 0o755) != nil {
		return nil
	}
	f, err := os.OpenFile(filepath.Join(dir, "mcp-"+server+".log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return nil
	}
	return f
}

// Adapt lists a session's tools (following pagination) and wraps each one.
func Adapt(ctx context.Context, server string, session *sdk.ClientSession) ([]tools.Tool, error) {
	var out []tools.Tool
	for t, err := range session.Tools(ctx, nil) {
		if err != nil {
			return nil, fmt.Errorf("list tools: %w", err)
		}
		out = append(out, wrap(server, session, t))
	}
	return out, nil
}

var badChars = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// ToolName namespaces a tool as server__tool, because two servers may both
// expose e.g. "search". OpenAI limits names to [a-zA-Z0-9_-]{1,64}.
func ToolName(server, tool string) string {
	n := badChars.ReplaceAllString(server, "_") + "__" + badChars.ReplaceAllString(tool, "_")
	if len(n) > 64 {
		n = n[:64]
	}
	return n
}

func wrap(server string, session *sdk.ClientSession, t *sdk.Tool) tools.Tool {
	readOnly := t.Annotations != nil && t.Annotations.ReadOnlyHint
	desc := t.Description
	if desc == "" {
		desc = t.Title
	}
	return tools.Tool{
		Name:        ToolName(server, t.Name),
		Description: fmt.Sprintf("[%s] %s", server, desc),
		Schema:      normalizeSchema(t.InputSchema),
		// MCP tools can do anything, so they need approval unless the
		// server marks them read-only.
		Mutating: !readOnly,
		Source:   server,
		Run: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var args map[string]any
			if len(raw) > 0 {
				if err := json.Unmarshal(raw, &args); err != nil {
					return "", fmt.Errorf("invalid arguments: %w", err)
				}
			}
			res, err := session.CallTool(ctx, &sdk.CallToolParams{Name: t.Name, Arguments: args})
			if err != nil {
				return "", err
			}
			text := renderContent(res)
			if res.IsError {
				return "", errors.New(text)
			}
			return text, nil
		},
	}
}

// normalizeSchema converts whatever the server sent into a plain JSON object
// schema. Some OpenAI-compatible backends reject a schema without "type" or
// "properties", so those get filled in.
func normalizeSchema(s any) map[string]any {
	m := map[string]any{}
	if b, err := json.Marshal(s); err == nil {
		_ = json.Unmarshal(b, &m)
	}
	if m == nil {
		m = map[string]any{}
	}
	delete(m, "$schema")
	if _, ok := m["type"]; !ok {
		m["type"] = "object"
	}
	if _, ok := m["properties"]; !ok {
		m["properties"] = map[string]any{}
	}
	return m
}

func renderContent(res *sdk.CallToolResult) string {
	var parts []string
	for _, c := range res.Content {
		switch c := c.(type) {
		case *sdk.TextContent:
			parts = append(parts, c.Text)
		case *sdk.ImageContent:
			parts = append(parts, fmt.Sprintf("[image %s, %d bytes omitted]", c.MIMEType, len(c.Data)))
		default:
			b, _ := json.Marshal(c)
			parts = append(parts, string(b))
		}
	}
	if len(parts) == 0 && res.StructuredContent != nil {
		b, _ := json.Marshal(res.StructuredContent)
		parts = append(parts, string(b))
	}
	return strings.Join(parts, "\n")
}
