// Package agent implements the tool-calling loop: send the conversation to
// the model, stream the reply, run any requested tools concurrently, feed the
// results back, and repeat until the model answers without calling tools.
//
// The agent knows nothing about terminals. It reports progress through an
// emit callback, so the same loop drives the Bubble Tea UI, the headless
// `run` command and the eval harness.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/openai/openai-go"
	"github.com/openai/openai-go/option"
	"github.com/tidwall/gjson"

	"gotea/internal/tools"
)

// ---------------------------------------------------------------- events

// Event is one of the types below. Consumers type-switch on it.
type Event any

type TextDelta struct{ Text string }

// ReasoningDelta carries "thinking" tokens from reasoning models (Ollama
// reports them in a separate `reasoning` field). Shown dimmed, never stored.
type ReasoningDelta struct{ Text string }

type ToolCallStart struct {
	ID, Name, Args string
}

type ToolCallEnd struct {
	ID, Name, Output string
	Err              error
	Denied           bool
	Duration         time.Duration
}

// StepDone fires after each model round trip.
type StepDone struct {
	Step       int
	Usage      Usage
	Latency    time.Duration // request start → stream end
	FirstToken time.Duration // request start → first streamed byte
}

// ------------------------------------------------------------------ types

type Usage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
}

func (u *Usage) add(o Usage) {
	u.PromptTokens += o.PromptTokens
	u.CompletionTokens += o.CompletionTokens
}

// Result summarises one user turn.
type Result struct {
	Text       string        `json:"answer"`
	Steps      int           `json:"steps"`
	ToolCalls  int           `json:"tool_calls"`
	ToolErrors int           `json:"tool_errors"`
	Usage      Usage         `json:"usage"`
	Duration   time.Duration `json:"duration_ns"`
	FirstToken time.Duration `json:"first_token_ns"`
}

// ToolCall is what the approval hook sees.
type ToolCall struct {
	ID, Name string
	Args     json.RawMessage
}

type Config struct {
	Model       string
	System      string
	MaxSteps    int           // model round trips per user turn (default 25)
	ToolTimeout time.Duration // per tool call (default 2m)
	// Approve gates Mutating tools. nil approves everything. It is called
	// sequentially, before any tool of the batch starts, so a UI can ask the
	// user one question at a time.
	Approve func(ctx context.Context, call ToolCall) bool
	// RequestOptions are passed to every chat completion request, e.g. extra
	// JSON fields for a specific backend.
	RequestOptions []RequestOption
	// ContextTokens is the server's context window. When > 0, old tool
	// outputs are elided to keep each request inside it (see context.go).
	ContextTokens int
}

var ErrMaxSteps = errors.New("agent stopped: step limit reached")

type Agent struct {
	client  openai.Client
	tools   *tools.Registry
	cfg     Config
	history []openai.ChatCompletionMessageParamUnion
	specs   []openai.ChatCompletionToolParam

	bytesPerToken float64
}

func New(client openai.Client, reg *tools.Registry, cfg Config) *Agent {
	if cfg.MaxSteps <= 0 {
		cfg.MaxSteps = 25
	}
	if cfg.ToolTimeout <= 0 {
		cfg.ToolTimeout = 2 * time.Minute
	}
	a := &Agent{client: client, tools: reg, cfg: cfg, bytesPerToken: 3}
	if cfg.System != "" {
		a.history = append(a.history, openai.SystemMessage(cfg.System))
	}
	// Tool specs are built once. Keeping them byte-identical across requests
	// keeps the prompt prefix stable, which lets servers reuse their cache.
	for _, t := range reg.All() {
		a.specs = append(a.specs, openai.ChatCompletionToolParam{
			Function: openai.FunctionDefinitionParam{
				Name:        t.Name,
				Description: openai.String(t.Description),
				Parameters:  openai.FunctionParameters(t.Schema),
			},
		})
	}
	return a
}

func (a *Agent) Model() string { return a.cfg.Model }

// Reset clears the conversation but keeps the system prompt.
func (a *Agent) Reset() {
	if a.cfg.System != "" {
		a.history = a.history[:1]
	} else {
		a.history = nil
	}
}

// Send runs one user turn to completion. emit may be nil. Events can be
// emitted from several goroutines; Send serialises them, so emit itself
// needn't be thread-safe.
func (a *Agent) Send(ctx context.Context, input string, emit func(Event)) (Result, error) {
	var mu sync.Mutex
	safeEmit := func(e Event) {
		if emit != nil {
			mu.Lock()
			emit(e)
			mu.Unlock()
		}
	}
	start := time.Now()
	res := Result{}
	a.history = append(a.history, openai.UserMessage(input))

	for step := 1; step <= a.cfg.MaxSteps; step++ {
		if n := a.fitContext(); n > 0 {
			safeEmit(ContextTrimmed{Elided: n, Estimated: a.estimateTokens(), Budget: a.cfg.ContextTokens})
		}
		msg, st, err := a.complete(ctx, step, safeEmit)
		a.calibrate(st.Usage.PromptTokens)
		res.Steps = step
		res.Usage.add(st.Usage)
		if step == 1 {
			res.FirstToken = st.FirstToken
		}
		if err != nil {
			res.Duration = time.Since(start)
			return res, err
		}
		a.history = append(a.history, msg.param())
		safeEmit(st)

		if len(msg.calls) == 0 {
			res.Text = msg.text
			res.Duration = time.Since(start)
			return res, nil
		}

		outs := a.runTools(ctx, msg.calls, safeEmit)
		for i, c := range msg.calls {
			a.history = append(a.history, openai.ToolMessage(outs[i].content, c.ID))
			res.ToolCalls++
			if outs[i].failed {
				res.ToolErrors++
			}
		}
		if ctx.Err() != nil {
			res.Duration = time.Since(start)
			return res, ctx.Err()
		}
	}
	res.Duration = time.Since(start)
	return res, ErrMaxSteps
}

// --------------------------------------------------------------- streaming

type assistantMsg struct {
	text  string
	calls []ToolCall
}

func (m assistantMsg) param() openai.ChatCompletionMessageParamUnion {
	p := openai.ChatCompletionAssistantMessageParam{}
	if m.text != "" || len(m.calls) == 0 {
		p.Content.OfString = openai.String(m.text)
	}
	for _, c := range m.calls {
		p.ToolCalls = append(p.ToolCalls, openai.ChatCompletionMessageToolCallParam{
			ID: c.ID,
			Function: openai.ChatCompletionMessageToolCallFunctionParam{
				Name:      c.Name,
				Arguments: string(c.Args),
			},
		})
	}
	return openai.ChatCompletionMessageParamUnion{OfAssistant: &p}
}

// partialCall accumulates one streamed tool call. OpenAI sends the arguments
// in fragments keyed by index; Ollama sends each call whole. Both work here.
type partialCall struct {
	id, name string
	args     strings.Builder
}

func (a *Agent) complete(ctx context.Context, step int, emit func(Event)) (assistantMsg, StepDone, error) {
	params := openai.ChatCompletionNewParams{
		Model:         openai.ChatModel(a.cfg.Model),
		Messages:      a.history,
		StreamOptions: openai.ChatCompletionStreamOptionsParam{IncludeUsage: openai.Bool(true)},
	}
	if len(a.specs) > 0 {
		params.Tools = a.specs
	}
	st := StepDone{Step: step}
	t0 := time.Now()
	stream := a.client.Chat.Completions.NewStreaming(ctx, params, a.cfg.RequestOptions...)
	defer stream.Close()

	var (
		text  strings.Builder
		calls []*partialCall
		think thinkFilter
	)
	for stream.Next() {
		chunk := stream.Current()
		if st.FirstToken == 0 {
			st.FirstToken = time.Since(t0)
		}
		if chunk.Usage.PromptTokens > 0 || chunk.Usage.CompletionTokens > 0 {
			st.Usage = Usage{chunk.Usage.PromptTokens, chunk.Usage.CompletionTokens}
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		delta := chunk.Choices[0].Delta
		if r := gjson.Get(delta.RawJSON(), "reasoning").String(); r != "" {
			emit(ReasoningDelta{r})
		}
		if delta.Content != "" {
			visible, reasoning := think.feed(delta.Content)
			if reasoning != "" {
				emit(ReasoningDelta{reasoning})
			}
			if visible != "" {
				text.WriteString(visible)
				emit(TextDelta{visible})
			}
		}
		for _, tc := range delta.ToolCalls {
			i := int(tc.Index)
			for len(calls) <= i {
				calls = append(calls, &partialCall{})
			}
			pc := calls[i]
			if tc.ID != "" {
				pc.id = tc.ID
			}
			if tc.Function.Name != "" {
				pc.name = tc.Function.Name
			}
			pc.args.WriteString(tc.Function.Arguments)
		}
	}
	st.Latency = time.Since(t0)
	if err := stream.Err(); err != nil {
		return assistantMsg{}, st, fmt.Errorf("model request failed: %w", err)
	}

	msg := assistantMsg{text: strings.TrimSpace(text.String())}
	for i, pc := range calls {
		if pc.name == "" {
			continue
		}
		id := pc.id
		if id == "" {
			id = fmt.Sprintf("call_%d_%d", step, i)
		}
		args := json.RawMessage(strings.TrimSpace(pc.args.String()))
		if len(args) == 0 {
			args = json.RawMessage("{}")
		}
		msg.calls = append(msg.calls, ToolCall{ID: id, Name: pc.name, Args: args})
	}
	return msg, st, nil
}

// thinkFilter splits <think>...</think> blocks out of streamed content, for
// models that inline their reasoning in the content field. Tags may be split
// across chunks, so it buffers a possible partial tag.
type thinkFilter struct {
	in  bool
	buf string
}

var tagRe = regexp.MustCompile(`</?think>`)

func (f *thinkFilter) feed(s string) (visible, reasoning string) {
	s = f.buf + s
	f.buf = ""
	var vis, rea strings.Builder
	for {
		loc := tagRe.FindStringIndex(s)
		if loc == nil {
			break
		}
		if f.in {
			rea.WriteString(s[:loc[0]])
		} else {
			vis.WriteString(s[:loc[0]])
		}
		f.in = s[loc[0]+1] != '/'
		s = s[loc[1]:]
	}
	// Hold back a trailing "<", "</thi" etc. until the next chunk.
	if n := partialTagSuffix(s); n > 0 {
		f.buf = s[len(s)-n:]
		s = s[:len(s)-n]
	}
	if f.in {
		rea.WriteString(s)
	} else {
		vis.WriteString(s)
	}
	return vis.String(), rea.String()
}

// partialTagSuffix reports how many trailing bytes of s could be the start
// of a think tag.
func partialTagSuffix(s string) int {
	best := 0
	for _, tag := range []string{"<think>", "</think>"} {
		for n := len(tag) - 1; n > best; n-- {
			if strings.HasSuffix(s, tag[:n]) {
				best = n
				break
			}
		}
	}
	return best
}

// RequestOption is re-exported so callers don't import the SDK's option package.
type RequestOption = option.RequestOption

// ------------------------------------------------------------ tool running

type toolOut struct {
	content string
	failed  bool
}

// runTools executes one batch of tool calls. Approval questions are asked
// one by one first; then every approved call runs in its own goroutine with
// its own timeout. Results are written into a slice by index, so they go
// back to the model in the order the model asked for them, however the
// goroutines finish. Every call always gets an output, even on cancel,
// because the API rejects an assistant tool_call without a matching reply.
func (a *Agent) runTools(ctx context.Context, calls []ToolCall, emit func(Event)) []toolOut {
	outs := make([]toolOut, len(calls))
	approved := make([]bool, len(calls))
	for i, c := range calls {
		emit(ToolCallStart{ID: c.ID, Name: c.Name, Args: string(c.Args)})
		t, ok := a.tools.Get(c.Name)
		switch {
		case !ok:
			outs[i] = toolOut{fmt.Sprintf("error: unknown tool %q. Available tools: %s", c.Name, strings.Join(a.tools.Names(), ", ")), true}
			emit(ToolCallEnd{ID: c.ID, Name: c.Name, Err: errors.New("unknown tool")})
		case t.Mutating && a.cfg.Approve != nil && !a.cfg.Approve(ctx, c):
			outs[i] = toolOut{"error: the user denied this tool call. Ask them how to proceed or try another approach.", true}
			emit(ToolCallEnd{ID: c.ID, Name: c.Name, Denied: true})
		default:
			approved[i] = true
		}
	}

	var wg sync.WaitGroup
	for i, c := range calls {
		if !approved[i] {
			continue
		}
		t, _ := a.tools.Get(c.Name)
		wg.Go(func() {
			tctx, cancel := context.WithTimeout(ctx, a.cfg.ToolTimeout)
			defer cancel()
			t0 := time.Now()
			out, err := safeRun(tctx, t, c.Args)
			end := ToolCallEnd{ID: c.ID, Name: c.Name, Output: out, Err: err, Duration: time.Since(t0)}
			if err != nil {
				outs[i] = toolOut{"error: " + err.Error(), true}
			} else {
				outs[i] = toolOut{tools.Truncate(out, tools.MaxOutput), false}
			}
			emit(end)
		})
	}
	wg.Wait()
	return outs
}

// safeRun turns a panicking tool (e.g. a buggy MCP adapter) into an error.
func safeRun(ctx context.Context, t tools.Tool, args json.RawMessage) (out string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("tool panicked: %v", r)
		}
	}()
	return t.Run(ctx, args)
}

// Clone returns a new agent with the same client and settings but its own
// tool registry, system prompt and empty history. The eval harness uses it
// to give every attempt a workspace of its own.
func (a *Agent) Clone(reg *tools.Registry, system string) *Agent {
	cfg := a.cfg
	cfg.System = system
	return New(a.client, reg, cfg)
}
