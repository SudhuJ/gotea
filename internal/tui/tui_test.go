package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/openai/openai-go"

	"gotea/internal/agent"
	"gotea/internal/tools"
)

// newLoadedModel builds a UI holding a long conversation: n user/assistant
// pairs with tool calls, roughly what a long coding session looks like.
func newLoadedModel(n int) *Model {
	reg := tools.NewRegistry()
	reg.Add(tools.Builtin("/tmp")...)
	a := agent.New(openai.Client{}, reg, agent.Config{Model: "bench"})
	m := New(a, reg, &Bridge{}, "bench")
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	para := strings.Repeat("The quick brown fox jumps over the lazy dog. ", 12)
	for i := range n {
		m.addBlock(kUser, "please refactor the parser and run the tests")
		id := string(rune('a' + i%26))
		m.applyEvent(agent.ToolCallStart{ID: id, Name: "read_file", Args: `{"path":"parser.go"}`})
		m.applyEvent(agent.ToolCallEnd{ID: id, Name: "read_file", Output: "line\nline\nline"})
		m.applyEvent(agent.TextDelta{Text: para})
	}
	m.Update(agentEventMsg{agent.TextDelta{Text: "warm"}})
	m.View()
	return m
}

// BenchmarkStreamingFrame measures one frame while a reply streams in: the
// Update that appends a token and rebuilds the viewport, plus View.
func BenchmarkStreamingFrame(b *testing.B) {
	m := newLoadedModel(200)
	m.running = true
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		m.Update(agentEventMsg{agent.TextDelta{Text: "token "}})
		_ = m.View()
	}
}

func TestFrameBudget(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	m := newLoadedModel(200)
	m.running = true
	m.frames = nil
	for range 500 {
		m.Update(agentEventMsg{agent.TextDelta{Text: "token "}})
		_ = m.View()
	}
	s := m.Stats()
	t.Logf("%s", s)
	if s.P99.Milliseconds() >= 16 {
		t.Errorf("p99 frame %s exceeds a 60fps budget", s.P99)
	}
}
