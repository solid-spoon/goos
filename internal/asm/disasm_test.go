package asm

import (
	"strings"
	"testing"

	"github.com/solid-spoon/goos/internal/vm"
)

func TestDisassembleProgram(t *testing.T) {
	src := "MOV R0, 42\nMOV R1, R2\nADD R0, R1\nLOAD R3, 0x100\nJMP done\nCALL fn\ndone:\nSYSCALL 1\nHLT\nfn:\nPUSH R0\nPOP R1\nRET\n"
	raw, err := Assemble(src)
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	text := FormatDisasm(Disassemble(instrBytes(t, raw)))
	wants := []string{
		"0000:  MOV R0, 42",
		"MOV R1, R2",
		"ADD R0, R1",
		"LOAD R3, 0x0100",
		"JMP 0x",
		"CALL 0x",
		"SYSCALL 1",
		"HLT",
		"PUSH R0",
		"POP R1",
		"RET",
	}
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Errorf("disassembly missing %q:\n%s", want, text)
		}
	}
}

func TestDisassembleUnknownAndTruncated(t *testing.T) {
	lines := Disassemble([]byte{0xFF, vm.OpMOVImm, 0, 0})
	if len(lines) == 0 || lines[0].Text != ".byte 0xFF" || lines[0].Size != 1 {
		t.Fatalf("unknown opcode line wrong: %+v", lines)
	}
	if len(lines) < 2 || !strings.Contains(lines[1].Text, "truncated") || lines[1].Size != 1 {
		t.Fatalf("truncated operand line wrong: %+v", lines)
	}
	if got := DisassembleFrom(nil, 0, 4); len(got) != 0 {
		t.Fatalf("empty code should produce no lines, got %v", got)
	}
	from := DisassembleFrom([]byte{vm.OpHLT, vm.OpRET}, 1, 1)
	if len(from) != 1 || from[0].Addr != 1 || from[0].Text != "RET" {
		t.Fatalf("DisassembleFrom want RET at 1, got %+v", from)
	}
}
