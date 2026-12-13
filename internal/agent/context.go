package agent

import (
	"encoding/json"
	"fmt"

	"github.com/openai/openai-go"
)

// Context budgeting.
//
// Local servers have small context windows (Ollama defaults to 4096 tokens)
// and, when a prompt doesn't fit, silently drop its *beginning*, which is
// the system prompt and the user's task. The model then wanders. To avoid
// that, the agent estimates the prompt size before each request and, when
// it is over budget, replaces the oldest tool outputs with a short
// placeholder. Tool outputs are the bulk of the history and can always be
// fetched again; the task and the model's own messages are never removed.

const elided = "[output removed to fit the context window; call the tool again if you need it]"

// replyReserve is room left for the model's answer.
const replyReserve = 1024

// estimateTokens converts request bytes to tokens with a ratio learnt from
// the server's reported usage (starting at a conservative 3 bytes/token).
func (a *Agent) estimateTokens() int {
	b, _ := json.Marshal(a.history)
	s, _ := json.Marshal(a.specs)
	return int(float64(len(b)+len(s)) / a.bytesPerToken)
}

// calibrate updates bytes/token from a real prompt_tokens count.
func (a *Agent) calibrate(promptTokens int64) {
	if promptTokens <= 0 {
		return
	}
	b, _ := json.Marshal(a.history)
	s, _ := json.Marshal(a.specs)
	if r := float64(len(b)+len(s)) / float64(promptTokens); r > 1 && r < 8 {
		a.bytesPerToken = r
	}
}

// fitContext elides old tool outputs until the estimate fits the budget.
// Outputs after the most recent assistant message (the ones the model is
// about to read) are kept. Returns how many outputs were elided.
func (a *Agent) fitContext() int {
	if a.cfg.ContextTokens <= 0 {
		return 0
	}
	budget := a.cfg.ContextTokens - replyReserve
	if a.estimateTokens() <= budget {
		return 0
	}
	lastAssistant := -1
	for i, m := range a.history {
		if m.OfAssistant != nil {
			lastAssistant = i
		}
	}
	n := 0
	for i, m := range a.history {
		if i >= lastAssistant {
			break
		}
		t := m.OfTool
		if t == nil || t.Content.OfString.Value == elided || len(t.Content.OfString.Value) < 200 {
			continue
		}
		t.Content.OfString = openai.String(elided)
		n++
		if a.estimateTokens() <= budget {
			break
		}
	}
	return n
}

// ContextTrimmed is emitted when old tool outputs were elided.
type ContextTrimmed struct {
	Elided    int
	Estimated int
	Budget    int
}

func (c ContextTrimmed) String() string {
	return fmt.Sprintf("context: elided %d old tool outputs (~%d/%d tokens)", c.Elided, c.Estimated, c.Budget)
}
