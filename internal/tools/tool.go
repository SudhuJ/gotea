// Package tools defines the Tool type shared by built-in tools and MCP tools,
// plus a Registry the agent uses to advertise and dispatch them.
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"

	"github.com/invopop/jsonschema"
)

// Tool is anything the model can call. Built-in tools and tools discovered
// from MCP servers at runtime are both turned into this one shape, so the
// agent loop never needs to know where a tool came from.
type Tool struct {
	Name        string
	Description string
	// Schema is the JSON Schema of the arguments object.
	Schema map[string]any
	// Mutating tools (writes, shell) go through the approval hook first.
	Mutating bool
	// Source is "builtin" or the MCP server name; used for display only.
	Source string
	Run    func(ctx context.Context, args json.RawMessage) (string, error)
}

// Registry holds tools by name, keeping registration order stable so the
// tool list sent to the model (and therefore the prompt prefix) is
// deterministic across runs.
type Registry struct {
	byName map[string]Tool
	order  []string
}

func NewRegistry() *Registry {
	return &Registry{byName: map[string]Tool{}}
}

// Add registers tools. A duplicate name is an error rather than a silent
// overwrite, because two MCP servers exposing the same tool name is a
// config problem the user should see.
func (r *Registry) Add(ts ...Tool) error {
	for _, t := range ts {
		if _, dup := r.byName[t.Name]; dup {
			return fmt.Errorf("duplicate tool name %q", t.Name)
		}
		r.byName[t.Name] = t
		r.order = append(r.order, t.Name)
	}
	return nil
}

func (r *Registry) Get(name string) (Tool, bool) {
	t, ok := r.byName[name]
	return t, ok
}

func (r *Registry) All() []Tool {
	out := make([]Tool, 0, len(r.order))
	for _, n := range r.order {
		out = append(out, r.byName[n])
	}
	return out
}

func (r *Registry) Names() []string {
	out := append([]string(nil), r.order...)
	sort.Strings(out)
	return out
}

// SchemaFor reflects a Go struct into a JSON Schema object. Struct tags
// (`json`, `jsonschema_description`, `jsonschema:"required"`) drive it.
func SchemaFor[T any]() map[string]any {
	r := jsonschema.Reflector{AllowAdditionalProperties: false, DoNotReference: true}
	var v T
	b, err := json.Marshal(r.Reflect(v))
	if err != nil {
		panic(err) // programmer error: schema types are static
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		panic(err)
	}
	delete(m, "$schema") // some OpenAI-compatible servers reject it
	delete(m, "$id")
	return m
}

// typed adapts a func taking a decoded struct into a Tool.Run. Bad JSON from
// the model becomes an error result, never a panic: the model can read the
// error and retry with corrected arguments.
func typed[T any](fn func(ctx context.Context, in T) (string, error)) func(context.Context, json.RawMessage) (string, error) {
	return func(ctx context.Context, raw json.RawMessage) (string, error) {
		var in T
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &in); err != nil {
				return "", fmt.Errorf("invalid arguments: %w", err)
			}
		}
		return fn(ctx, in)
	}
}
