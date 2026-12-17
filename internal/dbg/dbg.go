// Package dbg implements a deterministic, step-driven debugger for GoOS VM
// binaries. It can be embedded in a host REPL and driven by textual commands.
package dbg

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/solid-spoon/goos/internal/asm"
	"github.com/solid-spoon/goos/internal/vm"
)

// DefaultStepLimit bounds a single continue command so an infinite loop cannot
// hang the debugger.
const DefaultStepLimit = 10000

// MaxMemDump is the maximum number of bytes returned by one memory dump.
const MaxMemDump = 256

// MaxTraceSteps caps the number of instructions rendered by Trace.
const MaxTraceSteps = 2000

// StopReason describes why Continue stopped.
type StopReason string

const (
	StopHalted     StopReason = "halted"
	StopTrapped    StopReason = "trapped"
	StopBreakpoint StopReason = "breakpoint"
	StopStepLimit  StopReason = "step limit"
)

// Result is the outcome of Continue.
type Result struct {
	Output string
	Steps  int
	Reason StopReason
	Err    error
}

// Session is a single debugged VM instance.
type Session struct {
	name        string
	code        []byte
	cpu         *vm.CPU
	breakpoints map[uint32]bool
	trap        error
	atBreak     bool // stopped on a breakpoint at the current IP
}

// New creates a session by loading code into a fresh VM CPU.
func New(name string, code []byte) (*Session, error) {
	cpu, err := vm.NewCPU(code)
	if err != nil {
		return nil, err
	}
	return &Session{
		name:        name,
		code:        append([]byte(nil), code...),
		cpu:         cpu,
		breakpoints: make(map[uint32]bool),
	}, nil
}

// Name returns the program name.
func (s *Session) Name() string { return s.name }

// CPU exposes the underlying processor for inspection.
func (s *Session) CPU() *vm.CPU { return s.cpu }

// Trap returns the trap error after a fault, or nil.
func (s *Session) Trap() error { return s.trap }

// Stopped reports whether execution has halted or trapped.
func (s *Session) Stopped() bool { return s.cpu.Halted || s.trap != nil }

// Step executes one instruction and returns any syscall output.
func (s *Session) Step() (string, error) {
	if s.trap != nil {
		return "", s.trap
	}
	if s.cpu.Halted {
		return "", nil
	}
	s.atBreak = false
	out, err := s.cpu.Step()
	if err != nil {
		s.trap = err
		return "", err
	}
	return out, nil
}

// SetBreak sets a breakpoint at addr.
func (s *Session) SetBreak(addr uint32) error {
	if uint64(addr) >= uint64(vm.RAMSize) {
		return fmt.Errorf("address 0x%X is outside RAM", addr)
	}
	s.breakpoints[addr] = true
	return nil
}

// ClearBreak removes a breakpoint.
func (s *Session) ClearBreak(addr uint32) { delete(s.breakpoints, addr) }

// Breakpoints returns the sorted breakpoint addresses.
func (s *Session) Breakpoints() []uint32 {
	out := make([]uint32, 0, len(s.breakpoints))
	for addr := range s.breakpoints {
		out = append(out, addr)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// InstructionAt decodes the instruction at addr, or reports that addr is
// outside loaded code.
func (s *Session) InstructionAt(addr uint32) string {
	lines := asm.DisassembleFrom(s.code, addr, 1)
	if len(lines) == 0 {
		return "<outside loaded code>"
	}
	return lines[0].Text
}

// Continue runs until halt, trap, breakpoint, or limit executed instructions.
// A breakpoint at the current IP is stepped over when resuming from it.
func (s *Session) Continue(limit int) Result {
	if limit <= 0 {
		limit = DefaultStepLimit
	}
	var out strings.Builder
	res := Result{}
	skipBreak := s.atBreak
	for {
		if s.trap != nil {
			res.Reason = StopTrapped
			res.Err = s.trap
			res.Output = out.String()
			return res
		}
		if s.cpu.Halted {
			res.Reason = StopHalted
			res.Output = out.String()
			return res
		}
		if !skipBreak && s.breakpoints[s.cpu.IP] {
			s.atBreak = true
			res.Reason = StopBreakpoint
			res.Output = out.String()
			return res
		}
		if res.Steps >= limit {
			res.Reason = StopStepLimit
			res.Output = out.String()
			return res
		}
		skipBreak = false
		got, err := s.Step()
		res.Steps++
		out.WriteString(got)
		if err != nil {
			res.Reason = StopTrapped
			res.Err = err
			res.Output = out.String()
			return res
		}
	}
}

// Trace executes from the current state and returns a per-instruction trace.
func (s *Session) Trace(limit int) string {
	if limit <= 0 {
		limit = 200
	}
	if limit > MaxTraceSteps {
		limit = MaxTraceSteps
	}
	var b strings.Builder
	executed := 0
	for executed < limit {
		if s.trap != nil {
			fmt.Fprintf(&b, "trap: %v\n", s.trap)
			break
		}
		if s.cpu.Halted {
			break
		}
		addr := s.cpu.IP
		text := s.InstructionAt(addr)
		out, err := s.Step()
		executed++
		fmt.Fprintf(&b, "%04X: %s", addr, text)
		if out != "" {
			fmt.Fprintf(&b, "   ; out: %q", out)
		}
		b.WriteByte('\n')
		if err != nil {
			fmt.Fprintf(&b, "trap: %v\n", err)
			break
		}
	}
	if s.trap == nil && s.cpu.Halted {
		fmt.Fprintf(&b, "halted (%s)\n", s.haltDetail())
	} else if s.trap == nil {
		fmt.Fprintf(&b, "step limit %d reached at 0x%04X\n", executed, s.cpu.IP)
	}
	return b.String()
}

// Regs returns a formatted register and flag dump.
func (s *Session) Regs() string {
	c := s.cpu
	var b strings.Builder
	fmt.Fprintf(&b, "IP=0x%04X SP=0x%04X ZF=%t CF=%t halted=%t\n",
		c.IP, c.SP, c.Flags&vm.FlagZF != 0, c.Flags&vm.FlagCF != 0, c.Halted)
	for i, r := range c.R {
		if i > 0 {
			b.WriteByte(' ')
		}
		fmt.Fprintf(&b, "R%d=%d", i, r)
	}
	b.WriteByte('\n')
	if c.HasExitCode {
		fmt.Fprintf(&b, "exit code: %d\n", c.ExitCode)
	}
	if s.trap != nil {
		fmt.Fprintf(&b, "trap: %v\n", s.trap)
	}
	return b.String()
}

// Mem returns a hex dump of RAM at [addr, addr+length).
func (s *Session) Mem(addr, length uint32) (string, error) {
	if length == 0 {
		length = 64
	}
	if length > MaxMemDump {
		return "", fmt.Errorf("length %d exceeds max %d", length, MaxMemDump)
	}
	end := uint64(addr) + uint64(length)
	if end > uint64(len(s.cpu.RAM)) {
		return "", fmt.Errorf("range 0x%X..0x%X is outside RAM (%d bytes)", addr, end, len(s.cpu.RAM))
	}
	var b strings.Builder
	for off := uint64(addr); off < end; {
		lineEnd := off + 16
		if lineEnd > end {
			lineEnd = end
		}
		fmt.Fprintf(&b, "%04X:", off)
		for i := off; i < lineEnd; i++ {
			fmt.Fprintf(&b, " %02X", s.cpu.RAM[i])
		}
		b.WriteByte('\n')
		off = lineEnd
	}
	return b.String(), nil
}

// Disasm returns a disassembly listing starting at addr.
func (s *Session) Disasm(addr uint32, count int) string {
	if count <= 0 {
		count = 8
	}
	if count > 128 {
		count = 128
	}
	lines := asm.DisassembleFrom(s.code, addr, count)
	if len(lines) == 0 {
		return fmt.Sprintf("(no code at 0x%04X)\n", addr)
	}
	return asm.FormatDisasm(lines)
}

const helpText = `Debugger commands:
  step [n], s [n]      Execute n instructions (default 1)
  continue [limit], c  Run until halt, trap, breakpoint, or limit (default 10000)
  break <addr>, b      Set a breakpoint
  unbreak <addr>, d    Clear a breakpoint
  regs, r              Show registers and flags
  mem <addr> [len], x  Hex dump RAM (default 64, max 256)
  disasm [addr] [cnt]  Disassemble from addr (default IP) for cnt lines (default 8)
  quit, q              Leave the debugger
`

// Exec runs one debugger command and returns its output. quit is true for
// quit/exit/q.
func (s *Session) Exec(line string) (out string, quit bool) {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return "", false
	}
	cmd := strings.ToLower(fields[0])
	args := fields[1:]
	switch cmd {
	case "help", "h", "?":
		return helpText, false
	case "step", "s":
		n := 1
		if len(args) > 0 {
			v, err := strconv.Atoi(args[0])
			if err != nil || v <= 0 {
				return "error: step expects a positive instruction count\n", false
			}
			n = v
		}
		return s.stepN(n), false
	case "continue", "c":
		limit := DefaultStepLimit
		if len(args) > 0 {
			v, err := strconv.Atoi(args[0])
			if err != nil || v <= 0 {
				return "error: continue expects a positive step limit\n", false
			}
			limit = v
		}
		return s.continueOutput(limit), false
	case "break", "b":
		if len(args) != 1 {
			return "error: usage: break <addr>\n", false
		}
		addr, err := parseAddr(args[0])
		if err != nil {
			return fmt.Sprintf("error: %v\n", err), false
		}
		if err := s.SetBreak(addr); err != nil {
			return fmt.Sprintf("error: %v\n", err), false
		}
		return fmt.Sprintf("breakpoint set at 0x%04X\n", addr), false
	case "unbreak", "delete", "d":
		if len(args) != 1 {
			return "error: usage: unbreak <addr>\n", false
		}
		addr, err := parseAddr(args[0])
		if err != nil {
			return fmt.Sprintf("error: %v\n", err), false
		}
		s.ClearBreak(addr)
		return fmt.Sprintf("breakpoint cleared at 0x%04X\n", addr), false
	case "regs", "r":
		return s.Regs(), false
	case "mem", "x":
		if len(args) < 1 || len(args) > 2 {
			return "error: usage: mem <addr> [len]\n", false
		}
		addr, err := parseAddr(args[0])
		if err != nil {
			return fmt.Sprintf("error: %v\n", err), false
		}
		var length uint32
		if len(args) == 2 {
			v, err := strconv.ParseUint(args[1], 0, 32)
			if err != nil {
				return "error: invalid length\n", false
			}
			length = uint32(v)
		}
		dump, err := s.Mem(addr, length)
		if err != nil {
			return fmt.Sprintf("error: %v\n", err), false
		}
		return dump, false
	case "disasm", "dis", "u":
		if len(args) > 2 {
			return "error: usage: disasm [addr] [count]\n", false
		}
		addr := s.cpu.IP
		count := 8
		if len(args) >= 1 {
			v, err := parseAddr(args[0])
			if err != nil {
				return fmt.Sprintf("error: %v\n", err), false
			}
			addr = v
		}
		if len(args) >= 2 {
			v, err := strconv.Atoi(args[1])
			if err != nil || v <= 0 {
				return "error: invalid instruction count\n", false
			}
			count = v
		}
		return s.Disasm(addr, count), false
	case "quit", "q", "exit":
		return "", true
	default:
		return fmt.Sprintf("unknown debugger command %q; type 'help'\n", fields[0]), false
	}
}

func (s *Session) stepN(n int) string {
	var b strings.Builder
	if s.Stopped() {
		if s.trap != nil {
			return fmt.Sprintf("cpu is trapped: %v\n", s.trap)
		}
		return "cpu is halted\n"
	}
	for i := 0; i < n && !s.Stopped(); i++ {
		addr := s.cpu.IP
		text := s.InstructionAt(addr)
		out, err := s.Step()
		fmt.Fprintf(&b, "%04X: %s", addr, text)
		if out != "" {
			fmt.Fprintf(&b, "   ; out: %q", out)
		}
		b.WriteByte('\n')
		if err != nil {
			fmt.Fprintf(&b, "trap: %v\n", err)
			return b.String()
		}
	}
	if s.cpu.Halted {
		fmt.Fprintf(&b, "halted (%s)\n", s.haltDetail())
	} else if s.trap == nil {
		fmt.Fprintf(&b, "next: %04X: %s\n", s.cpu.IP, s.InstructionAt(s.cpu.IP))
	}
	return b.String()
}

func (s *Session) continueOutput(limit int) string {
	res := s.Continue(limit)
	var b strings.Builder
	b.WriteString(res.Output)
	switch res.Reason {
	case StopHalted:
		fmt.Fprintf(&b, "halted (%s)\n", s.haltDetail())
	case StopTrapped:
		fmt.Fprintf(&b, "trap: %v\n", res.Err)
	case StopBreakpoint:
		fmt.Fprintf(&b, "breakpoint at 0x%04X: %s\n", s.cpu.IP, s.InstructionAt(s.cpu.IP))
	case StopStepLimit:
		fmt.Fprintf(&b, "step limit %d reached; stopped at 0x%04X: %s\n",
			res.Steps, s.cpu.IP, s.InstructionAt(s.cpu.IP))
	default:
		fmt.Fprintf(&b, "stopped (%s)\n", res.Reason)
	}
	return b.String()
}

func (s *Session) haltDetail() string {
	if s.cpu.HasExitCode {
		return fmt.Sprintf("exit code %d", s.cpu.ExitCode)
	}
	return "exit code 0"
}

func parseAddr(tok string) (uint32, error) {
	v, err := strconv.ParseUint(tok, 0, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid address %q", tok)
	}
	return uint32(v), nil
}
