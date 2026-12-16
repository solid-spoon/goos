package tty

import (
	"bytes"
	"strings"
	"testing"
)

func TestWriteConsoleAppendsAndHosts(t *testing.T) {
	var host bytes.Buffer
	tm := NewTTYManager(&host)

	tm.WriteConsole(0, "hello")
	tm.WriteConsole(0, " world")

	if got := tm.consoles[0].Buf.String(); got != "hello world" {
		t.Fatalf("Buf want 'hello world', got %q", got)
	}
	// The active console (tty1, index 0) is mirrored to the host.
	if !strings.Contains(host.String(), "hello world") {
		t.Fatalf("host should receive console output, got %q", host.String())
	}
}

func TestWriteConsoleInactiveNotHosted(t *testing.T) {
	var host bytes.Buffer
	tm := NewTTYManager(&host)

	tm.Switch(1) // tty2 is active.
	tm.WriteConsole(0, "hidden")
	if strings.Contains(host.String(), "hidden") {
		t.Fatalf("inactive console must not print to host, got %q", host.String())
	}
	if got := tm.consoles[0].Buf.String(); got != "hidden" {
		t.Fatalf("Buf should still record data, got %q", got)
	}
}

func TestWriteHostDoesNotTouchBuffer(t *testing.T) {
	var host bytes.Buffer
	tm := NewTTYManager(&host)

	tm.WriteHost("lineedit")
	if tm.consoles[0].Buf.Len() != 0 {
		t.Fatalf("WriteHost must not touch screen buffer, got %q", tm.consoles[0].Buf.String())
	}
	if !strings.Contains(host.String(), "lineedit") {
		t.Fatalf("WriteHost should print to host, got %q", host.String())
	}
}

func TestCommitConsoleBufferDoesNotEchoToHost(t *testing.T) {
	var host bytes.Buffer
	tm := NewTTYManager(&host)

	tm.CommitConsoleBuffer(0, "prompt> command\n")

	if got := tm.Console(0).Buf.String(); got != "prompt> command\n" {
		t.Fatalf("buffer want committed input, got %q", got)
	}
	if host.Len() != 0 {
		t.Fatalf("buffer commit must not echo to host, got %q", host.String())
	}
}

func TestSwitchRepaints(t *testing.T) {
	var host bytes.Buffer
	tm := NewTTYManager(&host)
	tm.WriteConsole(1, "tty2-content")

	host.Reset()
	tm.Switch(1)
	// Full redraw: clear the screen, then render the console name and entire buffer.
	if !strings.Contains(host.String(), "tty2-content") {
		t.Fatalf("Switch should repaint console buffer to host, got %q", host.String())
	}
	if tm.ActiveIndex() != 1 {
		t.Fatalf("ActiveIndex want 1, got %d", tm.ActiveIndex())
	}
	if got := tm.Switch(1); got != "tty2" {
		t.Fatalf("Switch should return console name, got %q", got)
	}
}

func TestSwitchInvalidIndex(t *testing.T) {
	tm := NewTTYManager(nil)
	if got := tm.Switch(5); got != "" {
		t.Fatalf("Switch invalid want \"\", got %q", got)
	}
	if tm.Switch(-1) != "" {
		t.Fatal("Switch(-1) should be ignored")
	}
}

func TestClearConsole(t *testing.T) {
	var host bytes.Buffer
	tm := NewTTYManager(&host)
	tm.WriteConsole(2, "junk")
	tm.ClearConsole(2)
	if tm.consoles[2].Buf.Len() != 0 {
		t.Fatalf("ClearConsole should empty the buffer")
	}
	// Redrawing an inactive empty console must not write to the host (active=0, console 2 is inactive).

	if host.Len() != 0 {
		t.Fatalf("clear of inactive console should not repaint host, got %q", host.String())
	}
}

func TestNewlinesNormalized(t *testing.T) {
	var host bytes.Buffer
	tm := NewTTYManager(&host)
	tm.WriteConsole(0, "line1\nline2")
	if !strings.Contains(host.String(), "line1\r\nline2") {
		t.Fatalf("newlines should be normalized to CRLF on host, got %q", host.String())
	}
}

func TestNilWriterSafe(t *testing.T) {
	tm := NewTTYManager(nil)
	tm.WriteConsole(0, "x") // does not panic
	tm.WriteHost("y")       // does not panic
}

func TestInitialState(t *testing.T) {
	tm := NewTTYManager(nil)
	if tm.ActiveIndex() != 0 {
		t.Fatalf("initial active console should be 0, got %d", tm.ActiveIndex())
	}
	if tm.ActiveConsole().Name != "tty1" {
		t.Fatalf("initial console name want tty1, got %q", tm.ActiveConsole().Name)
	}
	if tm.Console(0).Cwd != "/home/user" {
		t.Fatalf("initial cwd want /home/user, got %q", tm.Console(0).Cwd)
	}
	if tm.Console(5) != nil {
		t.Fatal("Console(5) should be nil")
	}
	// Verify default environment values.
	if tm.Console(0).Env["USER"] != "user" || tm.Console(0).Env["PATH"] != "/bin" {
		t.Fatalf("default env wrong: %v", tm.Console(0).Env)
	}
}
