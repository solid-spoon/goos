package vm

import (
	"encoding/binary"
	"errors"
	"strings"
	"testing"
)

// runSteps executes up to maxSteps instructions and returns accumulated output.
func runSteps(c *CPU, maxSteps int) string {
	var out strings.Builder
	for i := 0; i < maxSteps && !c.Halted; i++ {
		s, err := c.Step()
		if err != nil {
			out.WriteString("[err: ")
			out.WriteString(err.Error())
			out.WriteString("]")
			return out.String()
		}
		out.WriteString(s)
	}
	return out.String()
}

// u32leb encodes a little-endian operand.
func u32leb(v uint32) []byte {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], v)
	return b[:]
}

// movImm — MOV reg, imm32.
func movImm(reg, imm uint32) []byte {
	return append([]byte{OpMOVImm}, append(u32leb(reg), u32leb(imm)...)...)
}

// regReg builds a register-register instruction.
func regReg(op byte, a, b uint32) []byte {
	return append([]byte{op}, append(u32leb(a), u32leb(b)...)...)
}

// addrIns builds a jump-like instruction with an address.
func addrIns(op byte, addr uint32) []byte {
	return append([]byte{op}, u32leb(addr)...)
}

// syscallIns — SYSCALL num.
func syscallIns(num uint32) []byte {
	return append([]byte{OpSYSCALL}, u32leb(num)...)
}

func TestMOVImmAndSyscallPrint(t *testing.T) {
	var code []byte
	code = append(code, movImm(0, 42)...)
	code = append(code, syscallIns(1)...)
	code = append(code, OpHLT)
	c, err := NewCPU(code)
	if err != nil {
		t.Fatalf("NewCPU: %v", err)
	}
	if out := runSteps(c, 10); out != "42\n" {
		t.Fatalf("want '42\\n', got %q", out)
	}
	if !c.Halted {
		t.Fatal("CPU should halt after running off the end (IP >= RAM)")
	}
}

func TestMOVRegADD(t *testing.T) {
	var code []byte
	code = append(code, movImm(0, 20)...)
	code = append(code, movImm(1, 22)...)
	code = append(code, regReg(OpADD, 0, 1)...) // R0 = 42
	code = append(code, syscallIns(1)...)
	code = append(code, OpHLT)
	c, err := NewCPU(code)
	if err != nil {
		t.Fatalf("NewCPU: %v", err)
	}
	if out := runSteps(c, 10); out != "42\n" {
		t.Fatalf("want '42\\n', got %q", out)
	}
}

func TestFlagsSetByCMP(t *testing.T) {
	var code []byte
	code = append(code, movImm(0, 7)...)
	code = append(code, movImm(1, 7)...)
	code = append(code, regReg(OpCMP, 0, 1)...) // equal, so ZF is set
	code = append(code, OpHLT)
	c, err := NewCPU(code)
	if err != nil {
		t.Fatalf("NewCPU: %v", err)
	}
	runSteps(c, 10)
	if c.Flags&FlagZF == 0 {
		t.Fatal("ZF should be set after equal CMP")
	}
	if c.Flags&FlagCF != 0 {
		t.Fatal("CF should be clear when a == b")
	}

	// a < b -> CF.
	var code2 []byte
	code2 = append(code2, movImm(0, 3)...)
	code2 = append(code2, movImm(1, 9)...)
	code2 = append(code2, regReg(OpCMP, 0, 1)...)
	code2 = append(code2, OpHLT)
	c2, err := NewCPU(code2)
	if err != nil {
		t.Fatalf("NewCPU: %v", err)
	}
	runSteps(c2, 10)
	if c2.Flags&FlagCF == 0 {
		t.Fatal("CF should be set when a < b")
	}
}

func TestJEJNEJMP(t *testing.T) {
	// Sum 1..5 = 15: loop with JE to exit when i==5, then JMP back.
	var code []byte
	code = append(code, movImm(0, 0)...) // R0 = sum
	code = append(code, movImm(1, 1)...) // R1 = i
	code = append(code, movImm(2, 5)...) // R2 = limit
	loopOff := uint32(len(code))
	code = append(code, regReg(OpADD, 0, 1)...) // sum += i
	code = append(code, regReg(OpCMP, 1, 2)...) // cmp i, 5
	jeOff := len(code)
	code = append(code, addrIns(OpJE, 0)...)        // JE done (patched below)
	code = append(code, movImm(3, 1)...)            // R3 = 1
	code = append(code, regReg(OpADD, 1, 3)...)     // i++
	code = append(code, addrIns(OpJMP, loopOff)...) // JMP loop
	doneOff := uint32(len(code))
	code = append(code, syscallIns(1)...)
	code = append(code, OpHLT)
	binary.LittleEndian.PutUint32(code[jeOff+1:], doneOff)

	c, err := NewCPU(code)
	if err != nil {
		t.Fatalf("NewCPU: %v", err)
	}
	if out := runSteps(c, 100); out != "15\n" {
		t.Fatalf("sum 1..5 want '15\\n', got %q", out)
	}
}

func TestJNEskipsWhenNotEqual(t *testing.T) {
	// R0 != R1, so JNE skips SYSCALL and output remains empty.
	var code []byte
	code = append(code, movImm(0, 1)...)
	code = append(code, movImm(1, 2)...)
	code = append(code, regReg(OpCMP, 0, 1)...)
	skip := len(code)
	code = append(code, addrIns(OpJNE, 0)...) // patched after HLT
	code = append(code, syscallIns(1)...)     // skipped
	endOff := uint32(len(code))
	code = append(code, OpHLT)
	binary.LittleEndian.PutUint32(code[skip+1:], endOff)

	c, err := NewCPU(code)
	if err != nil {
		t.Fatalf("NewCPU: %v", err)
	}
	if out := runSteps(c, 10); out != "" {
		t.Fatalf("JNE should skip syscall, got %q", out)
	}
}

func TestPUSHPOPStack(t *testing.T) {
	var code []byte
	code = append(code, movImm(0, 99)...)
	code = append(code, movImm(2, 7)...)
	code = append(code, append([]byte{OpPUSH}, u32leb(0)...)...) // push R0
	code = append(code, append([]byte{OpPUSH}, u32leb(2)...)...) // push R2
	code = append(code, append([]byte{OpPOP}, u32leb(1)...)...)  // pop -> R1 = 7
	code = append(code, regReg(OpMOVReg, 0, 1)...)               // R0 = R1 (SYSCALL prints R0)
	code = append(code, syscallIns(1)...)
	code = append(code, OpHLT)

	c, err := NewCPU(code)
	if err != nil {
		t.Fatalf("NewCPU: %v", err)
	}
	if out := runSteps(c, 20); out != "7\n" {
		t.Fatalf("POP should retrieve pushed value 7, got %q", out)
	}
}

func TestLOADSTORE(t *testing.T) {
	// LOAD/STORE address RAM directly; the second operand is an absolute address.
	var code []byte
	code = append(code, movImm(0, 0x12345678)...)
	code = append(code, regReg(OpSTORE, 0, 4096)...) // RAM[4096] = R0
	code = append(code, regReg(OpLOAD, 3, 4096)...)  // R3 = RAM[4096]
	code = append(code, regReg(OpMOVReg, 0, 3)...)   // R0 = R3 (SYSCALL prints R0)
	code = append(code, syscallIns(1)...)
	code = append(code, OpHLT)

	c, err := NewCPU(code)
	if err != nil {
		t.Fatalf("NewCPU: %v", err)
	}
	if out := runSteps(c, 20); out != "305419896\n" { // 0x12345678
		t.Fatalf("LOAD/STORE roundtrip want 305419896, got %q", out)
	}
}

func TestSYSCALL2Putc(t *testing.T) {
	var code []byte
	code = append(code, movImm(0, 65)...) // 'A'
	code = append(code, syscallIns(2)...)
	code = append(code, OpHLT)
	c, err := NewCPU(code)
	if err != nil {
		t.Fatalf("NewCPU: %v", err)
	}
	if out := runSteps(c, 10); out != "A" {
		t.Fatalf("putc want 'A', got %q", out)
	}
}

func TestTrapInvalidRegister(t *testing.T) {
	// MOV R8 (invalid register) traps instead of silently doing nothing.
	code := movImm(8, 5)
	c, err := NewCPU(code)
	if err != nil {
		t.Fatalf("NewCPU: %v", err)
	}
	_, err = c.Step()
	if err == nil || !strings.Contains(err.Error(), "invalid register") {
		t.Fatalf("want trap on invalid register, got %v", err)
	}
}

func TestTrapOutOfRAM(t *testing.T) {
	var code []byte
	code = append(code, movImm(0, 1)...)
	code = append(code, regReg(OpSTORE, 0, RAMSize+1024)...) // STORE outside RAM
	c, err := NewCPU(code)
	if err != nil {
		t.Fatalf("NewCPU: %v", err)
	}
	if _, err := c.Step(); err != nil { // MOV R0
		t.Fatalf("MOV: %v", err)
	}
	_, err = c.Step() // STORE -> trap
	if err == nil || !strings.Contains(err.Error(), "out of RAM bounds") {
		t.Fatalf("want RAM bounds trap, got %v", err)
	}
}

func TestTrapIllegalOpcode(t *testing.T) {
	c, err := NewCPU([]byte{0xFF}) // invalid opcode
	if err != nil {
		t.Fatalf("NewCPU: %v", err)
	}
	_, err = c.Step()
	if !errors.Is(err, ErrIllegalOpcode) {
		t.Fatalf("want ErrIllegalOpcode, got %v", err)
	}
}

func TestTrapUnknownSyscall(t *testing.T) {
	var code []byte
	code = append(code, syscallIns(9)...) // unknown syscall
	code = append(code, OpHLT)
	c, err := NewCPU(code)
	if err != nil {
		t.Fatalf("NewCPU: %v", err)
	}
	_, err = c.Step()
	if err == nil || !strings.Contains(err.Error(), "unknown syscall") {
		t.Fatalf("want unknown syscall trap, got %v", err)
	}
}

func TestBinaryTooLarge(t *testing.T) {
	if _, err := NewCPU(make([]byte, RAMSize)); err == nil {
		t.Fatal("NewCPU should reject code larger than RAM-256")
	}
}

func TestStepAfterHaltIsNoop(t *testing.T) {
	c, err := NewCPU([]byte{OpHLT})
	if err != nil {
		t.Fatalf("NewCPU: %v", err)
	}
	if _, err := c.Step(); err != nil {
		t.Fatalf("step: %v", err)
	}
	if !c.Halted {
		t.Fatal("CPU should be halted")
	}
	s, err := c.Step() // a repeated Step is a no-op
	if err != nil || s != "" {
		t.Fatalf("Step after halt must be no-op, got (%q, %v)", s, err)
	}
}

func TestStackOverflow(t *testing.T) {
	// Test the SP < 4 guard directly: the stack grows down, and a looping
	// PUSH overwrites code (zero-filled memory is HLT) before reaching zero.
	code := append([]byte{OpPUSH}, u32leb(0)...)
	c, err := NewCPU(code)
	if err != nil {
		t.Fatalf("NewCPU: %v", err)
	}
	c.SP = 2
	_, err = c.Step()
	if err == nil || !strings.Contains(err.Error(), "stack overflow") {
		t.Fatalf("want stack overflow trap, got %v", err)
	}
}

func TestStackUnderflow(t *testing.T) {
	// POP with SP=RAMSize (empty stack) traps.
	var code []byte
	code = append(code, append([]byte{OpPOP}, u32leb(0)...)...)
	c, err := NewCPU(code)
	if err != nil {
		t.Fatalf("NewCPU: %v", err)
	}
	out := runSteps(c, 5)
	if !strings.Contains(out, "stack underflow") {
		t.Fatalf("want stack underflow trap, got %q", out)
	}
}

func TestCALLRET(t *testing.T) {
	// R0 = 10; R1 = 5; CALL add -> R0 = 15; print; HLT; add: ADD R0, R1; RET
	var code []byte
	code = append(code, movImm(0, 10)...)
	code = append(code, movImm(1, 5)...)
	callOff := len(code)
	code = append(code, addrIns(OpCALL, 0)...)
	code = append(code, syscallIns(1)...)
	code = append(code, OpHLT)
	fnOff := uint32(len(code))
	code = append(code, regReg(OpADD, 0, 1)...)
	code = append(code, OpRET)
	binary.LittleEndian.PutUint32(code[callOff+1:], fnOff)

	c, err := NewCPU(code)
	if err != nil {
		t.Fatalf("NewCPU: %v", err)
	}
	if out := runSteps(c, 30); out != "15\n" {
		t.Fatalf("CALL/RET want '15\\n', got %q", out)
	}
	if c.SP != RAMSize {
		t.Fatalf("RET should restore SP, got %d", c.SP)
	}
}

func TestSYSCALLExitCode(t *testing.T) {
	var code []byte
	code = append(code, movImm(0, 7)...)
	code = append(code, syscallIns(3)...)
	code = append(code, syscallIns(1)...) // must not run after exit
	c, err := NewCPU(code)
	if err != nil {
		t.Fatalf("NewCPU: %v", err)
	}
	if out := runSteps(c, 10); out != "" {
		t.Fatalf("exit syscall should print nothing, got %q", out)
	}
	if !c.Halted || !c.HasExitCode || c.ExitCode != 7 {
		t.Fatalf("want halt with exit code 7, got halted=%v has=%v code=%d", c.Halted, c.HasExitCode, c.ExitCode)
	}
}

func TestSYSCALLPrintString(t *testing.T) {
	const strAddr = 15 // MOVImm(9) + SYSCALL(5) + HLT(1)
	var code []byte
	code = append(code, movImm(0, strAddr)...)
	code = append(code, syscallIns(4)...)
	code = append(code, OpHLT)
	code = append(code, []byte("Hi!\x00")...)
	c, err := NewCPU(code)
	if err != nil {
		t.Fatalf("NewCPU: %v", err)
	}
	if out := runSteps(c, 10); out != "Hi!" {
		t.Fatalf("print string want 'Hi!', got %q", out)
	}
}

func TestSYSCALLPrintStringBounds(t *testing.T) {
	var code []byte
	code = append(code, movImm(0, 0xFFFFFFFF)...) // negative address
	code = append(code, syscallIns(4)...)
	c, err := NewCPU(code)
	if err != nil {
		t.Fatalf("NewCPU: %v", err)
	}
	if _, err := c.Step(); err != nil {
		t.Fatalf("MOV: %v", err)
	}
	if _, err := c.Step(); err == nil || !strings.Contains(err.Error(), "string address") {
		t.Fatalf("want string address trap, got %v", err)
	}
}

func TestSYSCALLYield(t *testing.T) {
	var code []byte
	code = append(code, movImm(0, 1)...)
	code = append(code, syscallIns(5)...)
	code = append(code, OpHLT)
	c, err := NewCPU(code)
	if err != nil {
		t.Fatalf("NewCPU: %v", err)
	}
	if _, err := c.Step(); err != nil {
		t.Fatalf("MOV: %v", err)
	}
	if _, err := c.Step(); err != nil {
		t.Fatalf("SYSCALL yield: %v", err)
	}
	if !c.Yielded {
		t.Fatal("Yielded should be set after SYSCALL 5")
	}
	if c.Halted {
		t.Fatal("SYSCALL 5 must not halt the CPU")
	}
}
