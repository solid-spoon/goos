package asm

import (
	"encoding/binary"
	"strings"
	"testing"

	"github.com/solid-spoon/goos/internal/vm"
)

// instrBytes decodes a GoOS binary and returns the program body.
func instrBytes(t *testing.T, raw []byte) []byte {
	t.Helper()
	code, err := DecodeBinary(raw)
	if err != nil {
		t.Fatalf("DecodeBinary: %v", err)
	}
	return code
}

func u32(t *testing.T, b []byte, off int) uint32 {
	t.Helper()
	if off+4 > len(b) {
		t.Fatalf("read past end: off=%d len=%d", off, len(b))
	}
	return binary.LittleEndian.Uint32(b[off : off+4])
}

func TestAssembleHLTOnly(t *testing.T) {
	raw, err := Assemble("HLT\n")
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	code := instrBytes(t, raw)
	if len(code) != 1 || code[0] != vm.OpHLT {
		t.Fatalf("want single HLT opcode, got %v", code)
	}
}

func TestAssembleMOVImm(t *testing.T) {
	raw, err := Assemble("MOV R0, 42\nHLT\n")
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	code := instrBytes(t, raw)
	if len(code) != 1+8+1 {
		t.Fatalf("want MOV+HLT = 10 bytes, got %d", len(code))
	}
	if code[0] != vm.OpMOVImm {
		t.Fatalf("want OpMOVImm, got 0x%02x", code[0])
	}
	if r := u32(t, code, 1); r != 0 {
		t.Fatalf("dst reg want 0, got %d", r)
	}
	if imm := u32(t, code, 5); imm != 42 {
		t.Fatalf("imm want 42, got %d", imm)
	}
}

func TestAssembleMOVReg(t *testing.T) {
	raw, err := Assemble("MOV R1, R2\nHLT\n")
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	code := instrBytes(t, raw)
	if code[0] != vm.OpMOVReg {
		t.Fatalf("want OpMOVReg, got 0x%02x", code[0])
	}
	if r := u32(t, code, 1); r != 1 {
		t.Fatalf("dst want R1, got %d", r)
	}
	if r := u32(t, code, 5); r != 2 {
		t.Fatalf("src want R2, got %d", r)
	}
}

func TestAssembleArithmetic(t *testing.T) {
	cases := []struct {
		line string
		op   byte
	}{
		{"ADD R0, R1", vm.OpADD},
		{"SUB R0, R1", vm.OpSUB},
		{"MUL R0, R1", vm.OpMUL},
		{"CMP R0, R1", vm.OpCMP},
		{"LOAD R0, 100", vm.OpLOAD},
		{"STORE R0, 100", vm.OpSTORE},
	}
	for _, tc := range cases {
		raw, err := Assemble(tc.line + "\nHLT\n")
		if err != nil {
			t.Fatalf("Assemble(%q): %v", tc.line, err)
		}
		code := instrBytes(t, raw)
		if code[0] != tc.op {
			t.Fatalf("%s: want opcode 0x%02x, got 0x%02x", tc.line, tc.op, code[0])
		}
	}
}

func TestAssembleLabelForwardReference(t *testing.T) {
	// Forward reference: JMP targets a label defined later.
	src := "MOV R0, 7\nJMP done\nMOV R0, 99\ndone:\nSYSCALL 1\nHLT\n"
	raw, err := Assemble(src)
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	code := instrBytes(t, raw)
	// MOVImm is 9 bytes and JMP is 5; done is at offset 9+5+9=23.
	wantAddr := uint32(9 + 5 + 9)
	if op := code[9]; op != vm.OpJMP {
		t.Fatalf("want OpJMP at offset 9, got 0x%02x", op)
	}
	if addr := u32(t, code, 10); addr != wantAddr {
		t.Fatalf("JMP target want %d, got %d", wantAddr, addr)
	}
}

func TestAssembleBackwardLabel(t *testing.T) {
	src := "loop:\nMOV R0, 1\nJMP loop\nHLT\n"
	raw, err := Assemble(src)
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	code := instrBytes(t, raw)
	// loop is at offset 0; JMP follows MOV at offset 9 and targets 0.
	if addr := u32(t, code, 10); addr != 0 {
		t.Fatalf("backward JMP want 0, got %d", addr)
	}
}

func TestAssembleCommentsAndCase(t *testing.T) {
	src := "; this is a comment\n# this is also a comment\n  mov r0, 5 \nHLT ; end\n"
	raw, err := Assemble(src)
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	code := instrBytes(t, raw)
	if code[0] != vm.OpMOVImm {
		t.Fatalf("want lowercase mov to assemble to OpMOVImm, got 0x%02x", code[0])
	}
	if imm := u32(t, code, 5); imm != 5 {
		t.Fatalf("imm want 5, got %d", imm)
	}
}

func TestAssembleHexAndLabelOperands(t *testing.T) {
	src := "MOV R0, 0x10\nLOAD R1, mem\nHLT\nmem:\n"
	raw, err := Assemble(src)
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	code := instrBytes(t, raw)
	if imm := u32(t, code, 5); imm != 0x10 {
		t.Fatalf("hex imm want 16, got %d", imm)
	}
	// Layout: MOV(0..8) LOAD(9..17) HLT(18); label mem: = 19.
	if code[9] != vm.OpLOAD {
		t.Fatalf("want OpLOAD at offset 9, got 0x%02x", code[9])
	}
	if addr := u32(t, code, 14); addr != 19 { // LOAD operand: opcode+reg
		t.Fatalf("LOAD mem want addr 19, got %d", addr)
	}
}

func TestAssembleErrors(t *testing.T) {
	cases := []string{
		"MOV R8, 5",       // invalid destination register
		"MOV R0, R9",      // invalid source register
		"ADD R0, XYZ",     // invalid register
		"BOGUS R0",        // unknown instruction
		"MOV R0",          // too few operands
		"SYSCALL",         // missing number
		"PUSH R9",         // invalid register
		"MOV R0, nosuch",  // unresolved label or number
		"JMP unknown_lbl", // unresolved label
	}
	for _, src := range cases {
		if _, err := Assemble(src); err == nil {
			t.Errorf("Assemble(%q) should fail", src)
		}
	}
}

func TestAssembleEmptyIsValid(t *testing.T) {
	// An empty program containing only comments is valid and produces no code.
	raw, err := Assemble("; nothing here\n")
	if err != nil {
		t.Fatalf("comments-only source should assemble: %v", err)
	}
	code := instrBytes(t, raw)
	if len(code) != 0 {
		t.Fatalf("want empty code, got %d bytes", len(code))
	}
}

// runAssembled decodes raw, runs it on a VM CPU and collects syscall output.
func runAssembled(t *testing.T, raw []byte, maxSteps int) string {
	t.Helper()
	code := instrBytes(t, raw)
	c, err := vm.NewCPU(code)
	if err != nil {
		t.Fatalf("NewCPU: %v", err)
	}
	var out strings.Builder
	for i := 0; i < maxSteps && !c.Halted; i++ {
		s, err := c.Step()
		if err != nil {
			t.Fatalf("Step: %v", err)
		}
		out.WriteString(s)
	}
	return out.String()
}

func TestAssembleDataDirectives(t *testing.T) {
	src := "MOV R0, msg\nSYSCALL 4\nHLT\nmsg:\n.asciz \"Hi\\n\"\n.word 0x11223344\n.byte 1, 2, 0xFF\n.space 2\n"
	raw, err := Assemble(src)
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	code := instrBytes(t, raw)
	if len(code) != 28 {
		t.Fatalf("want 28 bytes, got %d", len(code))
	}
	if addr := u32(t, code, 5); addr != 15 {
		t.Fatalf("LOAD msg want address 15, got %d", addr)
	}
	if got := string(code[15:19]); got != "Hi\n\x00" {
		t.Fatalf(".asciz payload want %q, got %q", "Hi\n\x00", got)
	}
	if got := u32(t, code, 19); got != 0x11223344 {
		t.Fatalf(".word want 0x11223344, got 0x%X", got)
	}
	wantBytes := []byte{1, 2, 0xFF, 0, 0}
	if got := string(code[23:28]); got != string(wantBytes) {
		t.Fatalf(".byte/.space want %v, got %v", wantBytes, []byte(got))
	}
	if out := runAssembled(t, raw, 10); out != "Hi\n" {
		t.Fatalf("program output want %q, got %q", "Hi\n", out)
	}
}

func TestAssembleCALLRET(t *testing.T) {
	src := "MOV R0, 2\nCALL double\nSYSCALL 1\nHLT\ndouble:\nMUL R0, R0\nRET\n"
	raw, err := Assemble(src)
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	code := instrBytes(t, raw)
	// MOV(9) CALL(5) SYSCALL(5) HLT(1) MUL(9) RET(1) = 30 bytes.
	if len(code) != 30 {
		t.Fatalf("want 30 bytes, got %d", len(code))
	}
	if code[9] != vm.OpCALL {
		t.Fatalf("want OpCALL at 9, got 0x%02x", code[9])
	}
	if addr := u32(t, code, 10); addr != 20 {
		t.Fatalf("CALL double want target 20, got %d", addr)
	}
	if code[20] != vm.OpMUL || code[29] != vm.OpRET {
		t.Fatalf("double body wrong: mul=0x%02x ret=0x%02x", code[20], code[29])
	}
	if out := runAssembled(t, raw, 20); out != "4\n" {
		t.Fatalf("CALL/RET program output want '4\\n', got %q", out)
	}
}

func TestAssembleErrorLineNumbers(t *testing.T) {
	cases := []struct {
		src  string
		want string
	}{
		{"HLT\nMOV R0, R9\n", "line 2"},
		{"MOV R0, 1\nMOV R0, 2\nloop:\nloop:\n", "line 4"},
		{"HLT\n.byte 300\n", "line 2"},
		{".ascii \"unterminated\n", "quoted string"},
		{"RET R0\n", "no operands"},
		{".space 999999\n", "exceeds"},
		{"JMP missing\n", "line 1"},
		{".bogus 1\n", "unknown directive"},
	}
	for _, tc := range cases {
		_, err := Assemble(tc.src)
		if err == nil {
			t.Errorf("Assemble(%q) should fail", tc.src)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Assemble(%q) error want %q, got %v", tc.src, tc.want, err)
		}
	}
}

func TestDecodeBinaryHeaderErrors(t *testing.T) {
	if _, err := DecodeBinary([]byte("NOPE")); err == nil {
		t.Fatal("DecodeBinary should reject bad magic")
	}
	if _, err := DecodeBinary([]byte(MagicGoOS)); err == nil {
		t.Fatal("DecodeBinary should reject truncated header (no size)")
	}
	// A declared size larger than the available body is truncated.
	bad := []byte(MagicGoOS)
	var sz [4]byte
	binary.LittleEndian.PutUint32(sz[:], 999)
	bad = append(bad, sz[:]...)
	bad = append(bad, 0x00)
	if _, err := DecodeBinary(bad); err == nil {
		t.Fatal("DecodeBinary should reject truncated body")
	}
}

func TestDecodeBinaryRoundTrip(t *testing.T) {
	raw, err := Assemble("MOV R0, 5\nHLT\n")
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	code, err := DecodeBinary(raw)
	if err != nil {
		t.Fatalf("DecodeBinary: %v", err)
	}
	if !strings.HasPrefix(string(raw), MagicGoOS) {
		t.Fatalf("raw should start with magic %q", MagicGoOS)
	}
	if len(code) != 10 {
		t.Fatalf("want 10 code bytes (MOV 9 + HLT 1), got %d", len(code))
	}
}
