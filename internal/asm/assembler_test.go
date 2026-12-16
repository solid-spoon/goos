package asm

import (
	"encoding/binary"
	"strings"
	"testing"

	"goos/internal/vm"
)

// instrBytes декодирует бинарник GoOS и возвращает тело программы.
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
	// Форвардная ссылка: JMP ссылается на метку, определённую ниже.
	src := "MOV R0, 7\nJMP done\nMOV R0, 99\ndone:\nSYSCALL 1\nHLT\n"
	raw, err := Assemble(src)
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	code := instrBytes(t, raw)
	// MOVImm=9 байт, JMP=5 байт; done: расположена на 9+5+9=23.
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
	// loop: = 0; JMP — после MOV (offset 9), цель 0.
	if addr := u32(t, code, 10); addr != 0 {
		t.Fatalf("backward JMP want 0, got %d", addr)
	}
}

func TestAssembleCommentsAndCase(t *testing.T) {
	src := "; это комментарий\n# и это тоже\n  mov r0, 5 \nHLT ; конец\n"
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
		"MOV R8, 5",       // невалидный регистр назначения
		"MOV R0, R9",      // невалидный регистр-источник
		"ADD R0, XYZ",     // невалидный регистр
		"BOGUS R0",        // неизвестная инструкция
		"MOV R0",          // мало операндов
		"SYSCALL",         // нет номера
		"PUSH R9",         // невалидный регистр
		"MOV R0, nosuch",  // неразрешённая метка/число
		"JMP unknown_lbl", // неразрешённая метка
	}
	for _, src := range cases {
		if _, err := Assemble(src); err == nil {
			t.Errorf("Assemble(%q) should fail", src)
		}
	}
}

func TestAssembleEmptyIsValid(t *testing.T) {
	// Пустая программа (только комментарии) — валидна, код пуст.
	raw, err := Assemble("; nothing here\n")
	if err != nil {
		t.Fatalf("comments-only source should assemble: %v", err)
	}
	code := instrBytes(t, raw)
	if len(code) != 0 {
		t.Fatalf("want empty code, got %d bytes", len(code))
	}
}

func TestDecodeBinaryHeaderErrors(t *testing.T) {
	if _, err := DecodeBinary([]byte("NOPE")); err == nil {
		t.Fatal("DecodeBinary should reject bad magic")
	}
	if _, err := DecodeBinary([]byte(MagicGoOS)); err == nil {
		t.Fatal("DecodeBinary should reject truncated header (no size)")
	}
	// Размер больше фактического тела -> truncated.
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
