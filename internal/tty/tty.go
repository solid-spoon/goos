package tty

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
)

// ErrNotTerminal indicates that stdin is not a terminal, so raw mode is unavailable.
var ErrNotTerminal = errors.New("stdin is not a terminal")

// EnterRawMode switches stdin to raw mode on Linux and BSD-family systems.
// It returns a session whose Restore method restores the original settings.
// If stdin is not a terminal, it returns an inactive session without panicking.
func EnterRawMode() *RawSession {
	rs, err := enterRawTermios(os.Stdin.Fd())
	if err != nil {
		return &RawSession{}
	}
	return rs
}

// Restore returns the terminal to its original state and is safe for inactive sessions.
func (rs *RawSession) Restore() {
	rs.restoreTermios()
}

// VConsole is a virtual console with a screen buffer containing visible output,
// including the prompt, input, and program output, plus command history, cwd, and env.
type VConsole struct {
	Name    string
	Buf     strings.Builder
	History []string
	Cwd     string
	Env     map[string]string
}

// TTYManager manages the virtual consoles tty1 through tty3.
//
// Rendering uses an append-only model:
//   - WriteConsole(s) commits data to the console buffer and prints it
//     to the host when the console is active. Prompts, input echo, and program output
//     share one stream, so Buf always mirrors the screen.
//   - Switching consoles and ClearConsole trigger a full redraw
//     (clear the screen and render the entire buffer).
//   - Interactive line editing (backspace and arrow keys) redraws only
//     the current line using "\r\x1b[K" and leaves Buf untouched:
//     the line is committed to Buf once, when Enter is pressed.
type TTYManager struct {
	mu       sync.Mutex
	active   int
	consoles [3]*VConsole
	out      io.Writer
	outMu    sync.Mutex // serializes host output across REPL and background jobs
}

// NewTTYManager creates a manager with three consoles.
func NewTTYManager(out io.Writer) *TTYManager {
	tm := &TTYManager{out: out}
	for i := 0; i < 3; i++ {
		tm.consoles[i] = &VConsole{
			Name: fmt.Sprintf("tty%d", i+1),
			Cwd:  "/home/user",
			Env: map[string]string{
				"USER": "user",
				"PATH": "/bin",
			},
		}
	}
	return tm
}

// Switch changes the active console and redraws the screen.
func (t *TTYManager) Switch(idx int) string {
	if idx < 0 || idx > 2 {
		return ""
	}
	t.mu.Lock()
	t.active = idx
	name := t.consoles[idx].Name
	buf := t.consoles[idx].Buf.String()
	t.mu.Unlock()
	t.renderToHost(name, buf)
	return name
}

// ActiveIndex returns the active console index.
func (t *TTYManager) ActiveIndex() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.active
}

// ActiveConsole returns the active console.
func (t *TTYManager) ActiveConsole() *VConsole {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.consoles[t.active]
}

// Console returns the console at the given index.
func (t *TTYManager) Console(idx int) *VConsole {
	if idx < 0 || idx > 2 {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.consoles[idx]
}

// WriteConsole commits data to the console buffer and prints it to the host
// when active, providing one output stream for prompts, input echo, and programs.
func (t *TTYManager) WriteConsole(idx int, s string) {
	if idx < 0 || idx > 2 || s == "" {
		return
	}
	t.mu.Lock()
	c := t.consoles[idx]
	c.Buf.WriteString(s)
	isAct := idx == t.active
	t.mu.Unlock()
	if isAct {
		t.writeHost(s)
	}
}

// CommitConsoleBuffer appends data to a console buffer without echoing it to the host.
func (t *TTYManager) CommitConsoleBuffer(idx int, s string) {
	if idx < 0 || idx > 2 || s == "" {
		return
	}
	t.mu.Lock()
	t.consoles[idx].Buf.WriteString(s)
	t.mu.Unlock()
}

// WriteHost writes directly to the host terminal without saving to the console buffer.
// It is used for interactive line editing, such as echo, redraws, and cursor movement.
// The caller commits the line to Buf once, when Enter is pressed.
func (t *TTYManager) WriteHost(s string) {
	if t.out == nil {
		return
	}
	t.outMu.Lock()
	defer t.outMu.Unlock()
	fmt.Fprint(t.out, normalizeNewlines(s))
}

// ClearConsole clears the console buffer and screen.
func (t *TTYManager) ClearConsole(idx int) {
	if idx < 0 || idx > 2 {
		return
	}
	t.mu.Lock()
	c := t.consoles[idx]
	c.Buf.Reset()
	isAct := idx == t.active
	name := c.Name
	t.mu.Unlock()
	if isAct {
		t.renderToHost(name, "")
	}
}

// writeHost writes to the host and normalizes newlines from \n to \r\n.
func (t *TTYManager) writeHost(s string) {
	if t.out == nil {
		return
	}
	t.outMu.Lock()
	defer t.outMu.Unlock()
	fmt.Fprint(t.out, normalizeNewlines(s))
}

// renderToHost draws the full console contents on the host terminal.
func (t *TTYManager) renderToHost(ttyName, content string) {
	if t.out == nil {
		return
	}
	t.outMu.Lock()
	defer t.outMu.Unlock()
	fmt.Fprintf(t.out, "\x1b[2J\x1b[H[%s | Alt+1..3: switch tty]\r\n%s", ttyName, normalizeNewlines(content))
}

func normalizeNewlines(s string) string {
	return strings.ReplaceAll(s, "\n", "\r\n")
}
