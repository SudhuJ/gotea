package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/openai/openai-go"
	"github.com/openai/openai-go/option"

	"gotea/internal/tools"
)

// fakeLLM is a minimal OpenAI-compatible streaming endpoint. On the first
// request it asks for two tool calls; once both tool results are present it
// answers with text. It records the requests so the test can inspect them.
func fakeLLM(t *testing.T, requests *[]map[string]any) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		*requests = append(*requests, req)
		msgs := req["messages"].([]any)
		last := msgs[len(msgs)-1].(map[string]any)

		w.Header().Set("Content-Type", "text/event-stream")
		send := func(v string) { fmt.Fprintf(w, "data: %s\n\n", v) }
		if last["role"] == "user" {
			// Arguments for call 0 arrive in two fragments, like OpenAI does.
			send(`{"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"c0","type":"function","function":{"name":"sleep","arguments":"{\"ms\":"}}]}}]}`)
			send(`{"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"300, \"tag\":\"first\"}"}}]}}]}`)
			send(`{"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"c1","type":"function","function":{"name":"sleep","arguments":"{\"ms\":10,\"tag\":\"second\"}"}}]}}]}`)
			send(`{"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`)
		} else {
			send(`{"id":"2","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"<think>hmm</thi"}}]}`)
			send(`{"id":"2","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"nk>all done"}}]}`)
			send(`{"id":"2","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":50,"completion_tokens":7,"total_tokens":57}}`)
		}
		send("[DONE]")
	}))
}

type sleepIn struct {
	Ms  int    `json:"ms"`
	Tag string `json:"tag"`
}

func TestLoopRunsToolsConcurrentlyAndInOrder(t *testing.T) {
	var reqs []map[string]any
	srv := fakeLLM(t, &reqs)
	defer srv.Close()

	reg := tools.NewRegistry()
	reg.Add(tools.Tool{
		Name: "sleep", Schema: tools.SchemaFor[sleepIn](),
		Run: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var in sleepIn
			if err := json.Unmarshal(raw, &in); err != nil {
				return "", err
			}
			time.Sleep(time.Duration(in.Ms) * time.Millisecond)
			return in.Tag, nil
		},
	})
	client := openai.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("x"))
	a := New(client, reg, Config{Model: "fake", System: "sys"})

	var events []Event
	t0 := time.Now()
	res, err := a.Send(context.Background(), "go", func(e Event) { events = append(events, e) })
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "all done" {
		t.Errorf("text = %q (think block should be stripped)", res.Text)
	}
	if res.Steps != 2 || res.ToolCalls != 2 || res.Usage.CompletionTokens != 7 {
		t.Errorf("result = %+v", res)
	}
	// 300ms + 10ms run in parallel: well under the 310ms a serial run takes
	// plus request overhead. Sequential would be >= 310ms of sleeping alone.
	if el := time.Since(t0); el > 305*time.Millisecond+200*time.Millisecond {
		t.Errorf("took %v; tools did not run concurrently?", el)
	}

	// Second request must carry the assistant tool_calls, then the tool
	// results in the order the model asked (c0 then c1), even though c1
	// finished first.
	msgs := reqs[1]["messages"].([]any)
	roles := []string{}
	for _, m := range msgs {
		roles = append(roles, m.(map[string]any)["role"].(string))
	}
	if strings.Join(roles, ",") != "system,user,assistant,tool,tool" {
		t.Fatalf("roles = %v", roles)
	}
	t0m, t1m := msgs[3].(map[string]any), msgs[4].(map[string]any)
	if t0m["tool_call_id"] != "c0" || t0m["content"] != "first" || t1m["tool_call_id"] != "c1" || t1m["content"] != "second" {
		t.Fatalf("tool messages out of order: %v / %v", t0m, t1m)
	}
	// Fragmented arguments were reassembled.
	asst := msgs[2].(map[string]any)
	args := asst["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)["arguments"]
	if args != `{"ms":300, "tag":"first"}` {
		t.Fatalf("args = %v", args)
	}

	var sawReasoning bool
	for _, e := range events {
		if r, ok := e.(ReasoningDelta); ok && strings.Contains(r.Text, "hmm") {
			sawReasoning = true
		}
	}
	if !sawReasoning {
		t.Error("expected reasoning event")
	}
}

func TestUnknownToolAndDenial(t *testing.T) {
	reg := tools.NewRegistry()
	reg.Add(tools.Tool{Name: "rm", Mutating: true, Schema: map[string]any{"type": "object"},
		Run: func(context.Context, json.RawMessage) (string, error) { t.Fatal("must not run"); return "", nil }})
	a := New(openai.Client{}, reg, Config{Approve: func(context.Context, ToolCall) bool { return false }})
	outs := a.runTools(context.Background(), []ToolCall{{ID: "1", Name: "nope"}, {ID: "2", Name: "rm"}}, func(Event) {})
	if !outs[0].failed || !strings.Contains(outs[0].content, "unknown tool") {
		t.Errorf("out0 = %+v", outs[0])
	}
	if !outs[1].failed || !strings.Contains(outs[1].content, "denied") {
		t.Errorf("out1 = %+v", outs[1])
	}
}

func TestThinkFilter(t *testing.T) {
	var f thinkFilter
	var vis, rea string
	for _, c := range []string{"a<th", "ink>b", "c</", "think>d<", "x"} {
		v, r := f.feed(c)
		vis += v
		rea += r
	}
	if vis != "ad<x" || rea != "bc" {
		t.Fatalf("vis=%q rea=%q", vis, rea)
	}
}

func TestFitContextElidesOldestToolOutputs(t *testing.T) {
	a := New(openai.Client{}, tools.NewRegistry(), Config{System: "sys", ContextTokens: 1024 + 700})
	big := strings.Repeat("x", 1500) // ~500 tokens at 3 bytes/token
	a.history = append(a.history,
		openai.UserMessage("task"),
		assistantMsg{calls: []ToolCall{{ID: "1", Name: "t", Args: json.RawMessage("{}")}}}.param(),
		openai.ToolMessage(big, "1"),
		assistantMsg{calls: []ToolCall{{ID: "2", Name: "t", Args: json.RawMessage("{}")}}}.param(),
		openai.ToolMessage(big, "2"),
	)
	if n := a.fitContext(); n != 1 {
		t.Fatalf("elided %d, want 1", n)
	}
	if a.history[3].OfTool.Content.OfString.Value != elided {
		t.Error("oldest tool output should be elided")
	}
	if a.history[5].OfTool.Content.OfString.Value != big {
		t.Error("latest tool output must be kept")
	}
	if a.history[1].OfUser == nil {
		t.Error("task message must be kept")
	}
}
