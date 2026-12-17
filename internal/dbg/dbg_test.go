package dbg

import (
	"strings"
	"testing"

	"github.com/solid-spoon/goos/internal/asm"
	"github.com/solid-spoon/goos/internal/vm"
)

func loadCode(t *testing.T, src string) []byte {
	t.Helper()
	raw, err := asm.Assemble(src)
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	code, err := asm.DecodeBinary(raw)
	if err != nil {
		t.Fatalf("DecodeBinary: %v", err)
	}
	return code
}

func TestSessionBreakStepAndExitCode(t *testing.T) {
	code := loadCode(t, "MOV R0, 42\nSYSCALL 1\nSYSCALL 3\nHLT\n")
	s, err := New("prog", code)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := s.SetBreak(9); err != nil {
		t.Fatalf("SetBreak: %v", err)
	}
	out, _ := s.Exec("continue")
	if !strings.Contains(out, "breakpoint at 0x0009") {
		t.Fatalf("continue: %q", out)
	}
	if s.CPU().IP != 9 || s.CPU().R[0] != 42 {
		t.Fatalf("cpu state ip=%d r0=%d", s.CPU().IP, s.CPU().R[0])
	}
	out, _ = s.Exec("regs")
	if !strings.Contains(out, "IP=0x0009") || !strings.Contains(out, "R0=42") {
		t.Fatalf("regs: %q", out)
	}
	out, _ = s.Exec("step")
	if !strings.Contains(out, "SYSCALL 1") || !strings.Contains(out, "out:") || !strings.Contains(out, "42") {
		t.Fatalf("step: %q", out)
	}
	out, _ = s.Exec("continue")
	if !strings.Contains(out, "halted (exit code 42)") {
		t.Fatalf("continue to halt: %q", out)
	}
	if !s.CPU().Halted || !s.CPU().HasExitCode || s.CPU().ExitCode != 42 {
		t.Fatalf("halt state wrong: %+v", s.CPU())
	}
	out, _ = s.Exec("step")
	if !strings.Contains(out, "halted") {
		t.Fatalf("step after halt: %q", out)
	}
}

func TestBreakpointResumeStepsOver(t *testing.T) {
	code := loadCode(t, "loop:\nMOV R0, 1\nJMP loop\n")
	s, err := New("loop", code)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := s.SetBreak(0); err != nil {
		t.Fatal(err)
	}
	res := s.Continue(10)
	if res.Reason != StopBreakpoint || s.CPU().IP != 0 {
		t.Fatalf("first continue want breakpoint at 0, got reason=%s ip=%d", res.Reason, s.CPU().IP)
	}
	res = s.Continue(2)
	if res.Reason != StopBreakpoint || res.Steps != 2 || s.CPU().IP != 0 {
		t.Fatalf("resume want 2 steps to loop breakpoint, got reason=%s steps=%d ip=%d",
			res.Reason, res.Steps, s.CPU().IP)
	}
}

func TestContinueStepLimitTraceMemDisasm(t *testing.T) {
	code := loadCode(t, "loop:\nJMP loop\n")
	s, err := New("spin", code)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	res := s.Continue(5)
	if res.Reason != StopStepLimit || res.Steps != 5 {
		t.Fatalf("want step limit after 5 steps, got reason=%s steps=%d", res.Reason, res.Steps)
	}
	out := s.Trace(3)
	if !strings.Contains(out, "JMP 0x0000") || !strings.Contains(out, "step limit 3 reached") {
		t.Fatalf("trace: %q", out)
	}
	dump, err := s.Mem(0, 4)
	if err != nil || !strings.Contains(dump, "0000: 20 00 00 00") {
		t.Fatalf("mem dump: %q err=%v", dump, err)
	}
	if _, err := s.Mem(vm.RAMSize, 4); err == nil {
		t.Fatal("mem dump outside RAM should error")
	}
	if _, err := s.Mem(0, MaxMemDump+1); err == nil {
		t.Fatal("oversized mem dump should error")
	}
	out, _ = s.Exec("disasm 0 2")
	if !strings.Contains(out, "0000:  JMP 0x0000") {
		t.Fatalf("disasm: %q", out)
	}
}

func TestTrapAndExecErrors(t *testing.T) {
	s, err := New("bad", []byte{0xFF})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	out, _ := s.Exec("continue")
	if !strings.Contains(out, "trap:") || !strings.Contains(out, "illegal opcode") {
		t.Fatalf("trap continue: %q", out)
	}
	if s.Trap() == nil {
		t.Fatal("Trap should be recorded")
	}
	out, _ = s.Exec("regs")
	if !strings.Contains(out, "trap:") {
		t.Fatalf("regs should show trap: %q", out)
	}
	out, _ = s.Exec("step")
	if !strings.Contains(out, "trapped") {
		t.Fatalf("step after trap: %q", out)
	}

	s2, err := New("hlt", loadCode(t, "HLT\n"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, cmd := range []string{"break", "break zz", "mem", "mem 0 zz", "step 0", "continue -1", "disasm 0 0"} {
		out, _ := s2.Exec(cmd)
		if !strings.Contains(out, "error:") {
			t.Errorf("%q should report error, got %q", cmd, out)
		}
	}
	if out, _ := s2.Exec("bogus"); !strings.Contains(out, "unknown debugger command") {
		t.Errorf("unknown command output: %q", out)
	}
	if out, _ := s2.Exec("help"); !strings.Contains(out, "step") {
		t.Errorf("help output: %q", out)
	}
	if out, quit := s2.Exec("quit"); !quit || out != "" {
		t.Errorf("quit: out=%q quit=%v", out, quit)
	}
	if err := s2.SetBreak(vm.RAMSize); err == nil {
		t.Fatal("breakpoint outside RAM should fail")
	}
	if out, _ := s2.Exec("break 0x10"); !strings.Contains(out, "breakpoint set at 0x0010") {
		t.Fatalf("break: %q", out)
	}
	if bps := s2.Breakpoints(); len(bps) != 1 || bps[0] != 0x10 {
		t.Fatalf("breakpoints want [0x10], got %v", bps)
	}
	if out, _ := s2.Exec("unbreak 0x10"); !strings.Contains(out, "breakpoint cleared") {
		t.Fatalf("unbreak: %q", out)
	}
	if bps := s2.Breakpoints(); len(bps) != 0 {
		t.Fatalf("breakpoints should be empty, got %v", bps)
	}
}
