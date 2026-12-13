package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type addIn struct {
	A int `json:"a"`
	B int `json:"b"`
}

// newTestSession runs a real MCP server in-process, connected over an
// in-memory transport, so the adapter is tested against the real protocol.
func newTestSession(t *testing.T) *sdk.ClientSession {
	t.Helper()
	ctx := context.Background()
	srv := sdk.NewServer(&sdk.Implementation{Name: "calc", Version: "1"}, nil)
	sdk.AddTool(srv, &sdk.Tool{Name: "add", Description: "add two ints", Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true}},
		func(_ context.Context, _ *sdk.CallToolRequest, in addIn) (*sdk.CallToolResult, any, error) {
			return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: itoa(in.A + in.B)}}}, nil, nil
		})
	sdk.AddTool(srv, &sdk.Tool{Name: "fail.me", Description: "always errors"},
		func(context.Context, *sdk.CallToolRequest, struct{}) (*sdk.CallToolResult, any, error) {
			return &sdk.CallToolResult{IsError: true, Content: []sdk.Content{&sdk.TextContent{Text: "boom"}}}, nil, nil
		})
	st, ct := sdk.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func TestAdapt(t *testing.T) {
	ctx := context.Background()
	ts, err := Adapt(ctx, "calc", newTestSession(t))
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]int{}
	for i, tl := range ts {
		byName[tl.Name] = i
	}
	add, ok := byName["calc__add"]
	if !ok {
		t.Fatalf("calc__add missing; got %v", byName)
	}
	if ts[add].Mutating {
		t.Error("read-only tool should not need approval")
	}
	if ts[add].Schema["type"] != "object" {
		t.Errorf("schema type = %v", ts[add].Schema["type"])
	}
	out, err := ts[add].Run(ctx, json.RawMessage(`{"a":2,"b":40}`))
	if err != nil || out != "42" {
		t.Fatalf("add = %q, %v", out, err)
	}

	fail, ok := byName["calc__fail_me"] // '.' sanitised to '_'
	if !ok {
		t.Fatalf("calc__fail_me missing; got %v", byName)
	}
	if !ts[fail].Mutating {
		t.Error("tool without read-only hint should need approval")
	}
	if _, err := ts[fail].Run(ctx, nil); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected boom error, got %v", err)
	}
}

func TestToolNameLimit(t *testing.T) {
	n := ToolName(strings.Repeat("s", 40), strings.Repeat("t", 40))
	if len(n) != 64 {
		t.Fatalf("len = %d", len(n))
	}
}
