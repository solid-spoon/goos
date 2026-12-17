package asm

import (
	"encoding/binary"
	"fmt"
	"strings"

	"github.com/solid-spoon/goos/internal/vm"
)

// DisasmLine is one decoded instruction or data byte in a disassembly listing.
type DisasmLine struct {
	Addr uint32
	Size int
	Text string
}

// Disassemble decodes code bytes as GoOS instructions starting at address 0.
// Unknown or truncated bytes are rendered as .byte lines.
func Disassemble(code []byte) []DisasmLine {
	var out []DisasmLine
	for off := 0; off < len(code); {
		line := decodeAt(code, off)
		out = append(out, line)
		off += line.Size
	}
	return out
}

// DisassembleFrom decodes up to count instructions starting at addr.
func DisassembleFrom(code []byte, addr uint32, count int) []DisasmLine {
	if count <= 0 || uint64(addr) >= uint64(len(code)) {
		return nil
	}
	lines := Disassemble(code[addr:])
	if len(lines) > count {
		lines = lines[:count]
	}
	for i := range lines {
		lines[i].Addr += addr
	}
	return lines
}

// FormatDisasm renders disassembly lines with hex addresses.
func FormatDisasm(lines []DisasmLine) string {
	var b strings.Builder
	for _, line := range lines {
		fmt.Fprintf(&b, "%04X:  %s\n", line.Addr, line.Text)
	}
	return b.String()
}

func decodeAt(code []byte, off int) DisasmLine {
	addr := uint32(off)
	op := code[off]
	line := func(size int, text string) DisasmLine {
		return DisasmLine{Addr: addr, Size: size, Text: text}
	}
	operands := func(n int) ([]byte, bool) {
		if off+1+n > len(code) {
			return nil, false
		}
		return code[off+1 : off+1+n], true
	}
	u32 := func(b []byte) uint32 { return binary.LittleEndian.Uint32(b) }
	truncated := line(1, fmt.Sprintf(".byte 0x%02X ; truncated instruction", op))

	switch op {
	case vm.OpHLT:
		return line(sizeHLT, "HLT")
	case vm.OpRET:
		return line(sizeHLT, "RET")
	case vm.OpMOVReg:
		b, ok := operands(8)
		if !ok {
			return truncated
		}
		return line(sizeRegReg, fmt.Sprintf("MOV R%d, R%d", u32(b), u32(b[4:])))
	case vm.OpMOVImm:
		b, ok := operands(8)
		if !ok {
			return truncated
		}
		return line(sizeRegReg, fmt.Sprintf("MOV R%d, %d", u32(b), int32(u32(b[4:]))))
	case vm.OpLOAD, vm.OpSTORE:
		b, ok := operands(8)
		if !ok {
			return truncated
		}
		mnem := "LOAD"
		if op == vm.OpSTORE {
			mnem = "STORE"
		}
		return line(sizeRegReg, fmt.Sprintf("%s R%d, 0x%04X", mnem, u32(b), u32(b[4:])))
	case vm.OpADD, vm.OpSUB, vm.OpMUL, vm.OpCMP:
		b, ok := operands(8)
		if !ok {
			return truncated
		}
		mnem := "ADD"
		switch op {
		case vm.OpSUB:
			mnem = "SUB"
		case vm.OpMUL:
			mnem = "MUL"
		case vm.OpCMP:
			mnem = "CMP"
		}
		return line(sizeRegReg, fmt.Sprintf("%s R%d, R%d", mnem, u32(b), u32(b[4:])))
	case vm.OpJMP, vm.OpJE, vm.OpJNE, vm.OpCALL:
		b, ok := operands(4)
		if !ok {
			return truncated
		}
		mnem := "JMP"
		switch op {
		case vm.OpJE:
			mnem = "JE"
		case vm.OpJNE:
			mnem = "JNE"
		case vm.OpCALL:
			mnem = "CALL"
		}
		return line(sizeAddr, fmt.Sprintf("%s 0x%04X", mnem, u32(b)))
	case vm.OpPUSH, vm.OpPOP:
		b, ok := operands(4)
		if !ok {
			return truncated
		}
		mnem := "PUSH"
		if op == vm.OpPOP {
			mnem = "POP"
		}
		return line(sizeReg, fmt.Sprintf("%s R%d", mnem, u32(b)))
	case vm.OpSYSCALL:
		b, ok := operands(4)
		if !ok {
			return truncated
		}
		return line(sizeSys, fmt.Sprintf("SYSCALL %d", u32(b)))
	default:
		return line(1, fmt.Sprintf(".byte 0x%02X", op))
	}
}
