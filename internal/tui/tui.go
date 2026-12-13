// Package tui is the interactive Bubble Tea front end.
//
// Concurrency model: the agent runs in its own goroutine and pushes every
// event into the Bubble Tea program with Program.Send. Update never blocks:
// it only appends to state and re-renders. Approval questions travel the
// other way through a reply channel the agent goroutine waits on.
package tui

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"gotea/internal/agent"
	"gotea/internal/tools"
)

// ------------------------------------------------------------------ styles

var (
	stUser      = lipgloss.NewStyle().Foreground(lipgloss.Color("12")).Bold(true)
	stAssistant = lipgloss.NewStyle().Foreground(lipgloss.Color("11")).Bold(true)
	stDim       = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	stOK        = lipgloss.NewStyle().Foreground(lipgloss.Color("10"))
	stErr       = lipgloss.NewStyle().Foreground(lipgloss.Color("9"))
	stWarn      = lipgloss.NewStyle().Foreground(lipgloss.Color("11"))
	stStatus    = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
)

// ---------------------------------------------------------------- messages

type agentEventMsg struct{ e agent.Event }

type turnDoneMsg struct {
	res agent.Result
	err error
}

type approvalMsg struct {
	call  agent.ToolCall
	reply chan bool
}

// ------------------------------------------------------------------ blocks

type blockKind int

const (
	kUser blockKind = iota
	kAssistant
	kReasoning
	kTool
	kInfo
	kError
)

type block struct {
	kind  blockKind
	text  strings.Builder
	tool  *toolState
	cache string // rendered output; "" means re-render
	width int    // width the cache was rendered at
}

type toolState struct {
	id, name, args string
	done, failed   bool
	denied         bool
	summary        string
	dur            time.Duration
}

// ------------------------------------------------------------------- model

// Bridge lets the agent goroutine reach the running program.
type Bridge struct{ p *tea.Program }

func (b *Bridge) send(m tea.Msg) {
	if b.p != nil {
		b.p.Send(m)
	}
}

// Approve is an agent.Config.Approve hook that asks inside the UI.
func (b *Bridge) Approve(ctx context.Context, c agent.ToolCall) bool {
	reply := make(chan bool, 1)
	b.send(approvalMsg{call: c, reply: reply})
	select {
	case ok := <-reply:
		return ok
	case <-ctx.Done():
		return false
	}
}

type Model struct {
	agent  *agent.Agent
	reg    *tools.Registry
	bridge *Bridge
	info   string // startup banner

	vp      viewport.Model
	input   textarea.Model
	spin    spinner.Model
	width   int
	height  int
	ready   bool
	blocks  []*block
	toolIdx map[string]*block

	running  bool
	cancel   context.CancelFunc
	pending  *approvalMsg
	usage    agent.Usage
	lastTurn agent.Result

	// Frame timing: time spent rebuilding content in Update plus View.
	frames  []time.Duration
	pendDur time.Duration
}

func New(a *agent.Agent, reg *tools.Registry, b *Bridge, info string) *Model {
	ta := textarea.New()
	ta.Placeholder = "Ask gotea… (Enter to send, Alt+Enter for newline, /help)"
	ta.ShowLineNumbers = false
	ta.SetHeight(3)
	ta.CharLimit = 0
	ta.Prompt = "┃ "
	ta.FocusedStyle.CursorLine = lipgloss.NewStyle()
	ta.KeyMap.InsertNewline.SetKeys("alt+enter", "ctrl+j")
	ta.Focus()

	sp := spinner.New()
	sp.Spinner = spinner.MiniDot

	m := &Model{agent: a, reg: reg, bridge: b, info: info, input: ta, spin: sp, toolIdx: map[string]*block{}}
	m.addBlock(kInfo, info)
	return m
}

// Run starts the program and returns frame statistics on exit.
func Run(m *Model) (FrameStats, error) {
	p := tea.NewProgram(m, tea.WithAltScreen())
	m.bridge.p = p
	_, err := p.Run()
	return m.Stats(), err
}

func (m *Model) Init() tea.Cmd { return tea.Batch(textarea.Blink, m.spin.Tick) }

func (m *Model) addBlock(k blockKind, text string) *block {
	b := &block{kind: k}
	b.text.WriteString(text)
	m.blocks = append(m.blocks, b)
	return b
}

// lastBlock returns the trailing block if it has kind k.
func (m *Model) lastBlock(k blockKind) *block {
	if n := len(m.blocks); n > 0 && m.blocks[n-1].kind == k {
		return m.blocks[n-1]
	}
	return nil
}

// ------------------------------------------------------------------ update

func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd
	contentChanged := false

	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.input.SetWidth(msg.Width)
		vh := max(msg.Height-m.input.Height()-2, 3)
		if !m.ready {
			m.vp = viewport.New(msg.Width, vh)
			m.vp.KeyMap.Up.SetKeys("up")     // free k/j etc. for typing
			m.vp.KeyMap.Down.SetKeys("down") //
			m.ready = true
		} else {
			m.vp.Width, m.vp.Height = msg.Width, vh
		}
		contentChanged = true

	case tea.KeyMsg:
		if m.pending != nil {
			switch strings.ToLower(msg.String()) {
			case "y", "enter":
				m.answer(true)
			case "n", "esc", "ctrl+c":
				m.answer(false)
			}
			contentChanged = true
			break
		}
		switch msg.String() {
		case "ctrl+c":
			if m.running {
				m.cancel()
				return m, nil
			}
			return m, tea.Quit
		case "esc":
			if m.running {
				m.cancel()
			}
			return m, nil
		case "pgup", "pgdown", "up", "down":
			var cmd tea.Cmd
			m.vp, cmd = m.vp.Update(msg)
			return m, cmd
		case "enter":
			if m.running {
				return m, nil
			}
			text := strings.TrimSpace(m.input.Value())
			if text == "" {
				return m, nil
			}
			m.input.Reset()
			cmds = append(cmds, m.submit(text))
			contentChanged = true
		default:
			var cmd tea.Cmd
			m.input, cmd = m.input.Update(msg)
			cmds = append(cmds, cmd)
		}

	case tea.MouseMsg:
		var cmd tea.Cmd
		m.vp, cmd = m.vp.Update(msg)
		cmds = append(cmds, cmd)

	case agentEventMsg:
		m.applyEvent(msg.e)
		contentChanged = true

	case approvalMsg:
		m.pending = &msg
		contentChanged = true

	case turnDoneMsg:
		m.running = false
		m.lastTurn = msg.res
		m.usage.PromptTokens += msg.res.Usage.PromptTokens
		m.usage.CompletionTokens += msg.res.Usage.CompletionTokens
		if msg.err != nil {
			if msg.err == context.Canceled {
				m.addBlock(kInfo, "interrupted")
			} else {
				m.addBlock(kError, msg.err.Error())
			}
		}
		contentChanged = true

	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spin, cmd = m.spin.Update(msg)
		cmds = append(cmds, cmd)
		if m.running {
			contentChanged = m.hasRunningTool()
		}

	default:
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		cmds = append(cmds, cmd)
	}

	if contentChanged && m.ready {
		t0 := time.Now()
		atBottom := m.vp.AtBottom() || m.running
		m.vp.SetContent(m.renderBlocks())
		if atBottom {
			m.vp.GotoBottom()
		}
		m.pendDur = time.Since(t0)
	}
	return m, tea.Batch(cmds...)
}

func (m *Model) answer(ok bool) {
	m.pending.reply <- ok
	m.pending = nil
}

func (m *Model) hasRunningTool() bool {
	for _, b := range m.toolIdx {
		if !b.tool.done {
			return true
		}
	}
	return false
}

func (m *Model) submit(text string) tea.Cmd {
	if strings.HasPrefix(text, "/") {
		m.command(text)
		return nil
	}
	m.addBlock(kUser, text)
	m.running = true
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	a, br := m.agent, m.bridge
	// The agent turn runs on its own goroutine; the UI keeps rendering.
	go func() {
		defer cancel()
		res, err := a.Send(ctx, text, func(e agent.Event) { br.send(agentEventMsg{e}) })
		br.send(turnDoneMsg{res, err})
	}()
	return nil
}

func (m *Model) command(text string) {
	switch strings.Fields(text)[0] {
	case "/clear":
		m.agent.Reset()
		m.blocks = nil
		m.toolIdx = map[string]*block{}
		m.addBlock(kInfo, "conversation cleared")
	case "/tools":
		var b strings.Builder
		for _, t := range m.reg.All() {
			fmt.Fprintf(&b, "%-28s %-10s %s\n", t.Name, t.Source, firstLine(t.Description, 60))
		}
		m.addBlock(kInfo, strings.TrimRight(b.String(), "\n"))
	case "/stats":
		s := m.Stats()
		m.addBlock(kInfo, s.String())
	case "/quit", "/exit":
		m.addBlock(kInfo, "use Ctrl+C to quit")
	default:
		m.addBlock(kInfo, "commands: /clear  /tools  /stats  ·  Esc interrupts a turn · Ctrl+C quits")
	}
}

func (m *Model) applyEvent(e agent.Event) {
	switch e := e.(type) {
	case agent.TextDelta:
		b := m.lastBlock(kAssistant)
		if b == nil {
			b = m.addBlock(kAssistant, "")
		}
		b.text.WriteString(e.Text)
		b.cache = ""
	case agent.ReasoningDelta:
		b := m.lastBlock(kReasoning)
		if b == nil {
			b = m.addBlock(kReasoning, "")
		}
		b.text.WriteString(e.Text)
		b.cache = ""
	case agent.ContextTrimmed:
		m.addBlock(kInfo, e.String())
	case agent.ToolCallStart:
		b := m.addBlock(kTool, "")
		b.tool = &toolState{id: e.ID, name: e.Name, args: e.Args}
		m.toolIdx[e.ID] = b
	case agent.ToolCallEnd:
		if b, ok := m.toolIdx[e.ID]; ok {
			t := b.tool
			t.done, t.dur, t.denied = true, e.Duration, e.Denied
			switch {
			case e.Denied:
				t.failed, t.summary = true, "denied"
			case e.Err != nil:
				t.failed, t.summary = true, firstLine(e.Err.Error(), 100)
			default:
				t.summary = summarize(e.Output)
			}
			b.cache = ""
			delete(m.toolIdx, e.ID)
		}
	}
}

// ------------------------------------------------------------------ render

func (m *Model) renderBlocks() string {
	w := max(m.width-2, 20)
	parts := make([]string, 0, len(m.blocks))
	for _, b := range m.blocks {
		// Running tool blocks animate the spinner, so they always re-render.
		if b.cache == "" || b.width != w || (b.kind == kTool && !b.tool.done) {
			b.cache = m.renderBlock(b, w)
			b.width = w
		}
		parts = append(parts, b.cache)
	}
	return strings.Join(parts, "\n")
}

func (m *Model) renderBlock(b *block, w int) string {
	wrap := lipgloss.NewStyle().Width(w)
	switch b.kind {
	case kUser:
		return "\n" + stUser.Render("you") + "\n" + wrap.Render(b.text.String())
	case kAssistant:
		return "\n" + stAssistant.Render(m.agent.Model()) + "\n" + wrap.Render(strings.TrimSpace(b.text.String()))
	case kReasoning:
		t := strings.TrimSpace(b.text.String())
		if len(t) > 240 {
			t = "…" + t[len(t)-240:]
		}
		return stDim.Width(w).Italic(true).Render("thinking: " + strings.Join(strings.Fields(t), " "))
	case kTool:
		t := b.tool
		args := firstLine(compactArgs(t.args), max(w-len(t.name)-6, 10))
		switch {
		case !t.done:
			return fmt.Sprintf("%s %s %s", m.spin.View(), t.name, stDim.Render(args))
		case t.failed:
			return fmt.Sprintf("%s %s %s %s", stErr.Render("✗"), t.name, stDim.Render(args), stErr.Render(t.summary))
		default:
			return fmt.Sprintf("%s %s %s %s", stOK.Render("✓"), t.name, stDim.Render(args),
				stDim.Render(fmt.Sprintf("· %s · %s", t.summary, t.dur.Round(time.Millisecond))))
		}
	case kError:
		return stErr.Width(w).Render("error: " + b.text.String())
	default:
		return stDim.Width(w).Render(b.text.String())
	}
}

func (m *Model) View() string {
	if !m.ready {
		return "starting…"
	}
	t0 := time.Now()
	var bottom string
	if m.pending != nil {
		c := m.pending.call
		bottom = stWarn.Render(fmt.Sprintf("Allow %s?", c.Name)) + " " +
			stDim.Render(firstLine(compactArgs(string(c.Args)), m.width-20)) + "\n" +
			stWarn.Render("[y]es / [n]o") + "\n"
	} else {
		bottom = m.input.View()
	}
	out := m.vp.View() + "\n" + m.statusLine() + "\n" + bottom

	// A frame = content rebuild in Update (if any) + this View call.
	m.frames = append(m.frames, m.pendDur+time.Since(t0))
	m.pendDur = 0
	return out
}

func (m *Model) statusLine() string {
	state := "ready"
	if m.running {
		state = m.spin.View() + " working (Esc to stop)"
	}
	last := ""
	if m.lastTurn.Steps > 0 {
		last = fmt.Sprintf(" · last: %s, %d steps, ttft %s", m.lastTurn.Duration.Round(10*time.Millisecond),
			m.lastTurn.Steps, m.lastTurn.FirstToken.Round(10*time.Millisecond))
	}
	frame := ""
	if n := len(m.frames); n > 0 {
		frame = fmt.Sprintf(" · frame %s", m.frames[n-1].Round(10*time.Microsecond))
	}
	s := fmt.Sprintf(" %s · %s · %d tools · tokens %d↑ %d↓%s%s",
		state, m.agent.Model(), len(m.reg.All()), m.usage.PromptTokens, m.usage.CompletionTokens, last, frame)
	return stStatus.Width(m.width).MaxHeight(1).Render(s)
}

// ----------------------------------------------------------------- helpers

func firstLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if n > 0 && len(s) > n {
		s = s[:n] + "…"
	}
	return s
}

func compactArgs(s string) string {
	s = strings.TrimSpace(s)
	if s == "{}" {
		return ""
	}
	return s
}

func summarize(out string) string {
	lines := strings.Count(strings.TrimRight(out, "\n"), "\n") + 1
	if strings.TrimSpace(out) == "" {
		return "no output"
	}
	if lines == 1 {
		return firstLine(out, 60)
	}
	return fmt.Sprintf("%d lines", lines)
}

// --------------------------------------------------------------- frame stats

type FrameStats struct {
	Frames        int
	P50, P99, Max time.Duration
}

func (s FrameStats) String() string {
	if s.Frames == 0 {
		return "no frames rendered"
	}
	return fmt.Sprintf("frames: %d · render p50 %s · p99 %s · max %s", s.Frames,
		s.P50.Round(time.Microsecond), s.P99.Round(time.Microsecond), s.Max.Round(time.Microsecond))
}

func (m *Model) Stats() FrameStats {
	if len(m.frames) == 0 {
		return FrameStats{}
	}
	d := slices.Clone(m.frames)
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
	pct := func(p float64) time.Duration { return d[min(int(float64(len(d))*p), len(d)-1)] }
	return FrameStats{Frames: len(d), P50: pct(0.50), P99: pct(0.99), Max: d[len(d)-1]}
}

// WriteStats appends frame stats to a file when GOTEA_FRAME_LOG is set; the
// benchmark scripts use it.
func WriteStats(s FrameStats) {
	if p := os.Getenv("GOTEA_FRAME_LOG"); p != "" {
		if f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
			fmt.Fprintf(f, "%d %d %d %d\n", s.Frames, s.P50.Microseconds(), s.P99.Microseconds(), s.Max.Microseconds())
			f.Close()
		}
	}
}
