// Package asm implements a small GoOS assembler. It compiles a text assembly
// language with labels, forward references, CALL/RET, and data directives
// (.byte, .word, .ascii, .asciz, .space) using two passes into the GoOS binary
// format: magic "GOOSB001", uint32 code length, and code bytes.
package asm

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/solid-spoon/goos/internal/vm"
)

// MagicGoOS is the signature of a GoOS executable.
const MagicGoOS = "GOOSB001"

// maxCodeSize matches the VM loader limit (RAMSize - 256 bytes of stack).
const maxCodeSize = vm.RAMSize - 256

// Instruction size constants include the opcode and operands, in bytes.
const (
	sizeHLT    = 1
	sizeRegReg = 1 + 8 // MOV reg,reg/imm, LOAD, STORE, ADD, SUB, MUL, CMP
	sizeAddr   = 1 + 4 // JMP, JE, JNE, CALL
	sizeReg    = 1 + 4 // PUSH, POP
	sizeSys    = 1 + 4 // SYSCALL
)

// parseReg parses a register token (R0..R7).
func parseReg(tok string) (uint32, bool) {
	tok = strings.ToUpper(strings.TrimSpace(tok))
	if len(tok) == 2 && tok[0] == 'R' && tok[1] >= '0' && tok[1] <= '7' {
		return uint32(tok[1] - '0'), true
	}
	return 0, false
}

// stmt is one parsed source line.
type stmt struct {
	line  int
	op    string   // uppercase mnemonic or directive
	args  []string // operands for instructions and numeric directives
	data  []byte   // payload for .ascii / .asciz
	space int      // byte count for .space
}

// stripComment removes an unquoted ';' or '#' comment.
func stripComment(line string) string {
	inQuote := false
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if inQuote {
			if escaped {
				escaped = false
				continue
			}
			switch c {
			case '\\':
				escaped = true
			case '"':
				inQuote = false
			}
			continue
		}
		switch c {
		case '"':
			inQuote = true
		case ';', '#':
			return line[:i]
		}
	}
	return line
}

// splitOp splits a line into its first token and the remaining text.
func splitOp(line string) (string, string) {
	if i := strings.IndexAny(line, " \t"); i >= 0 {
		return line[:i], strings.TrimSpace(line[i:])
	}
	return line, ""
}

// splitOperands splits comma/whitespace separated operands.
func splitOperands(s string) []string {
	return strings.Fields(strings.ReplaceAll(s, ",", " "))
}

// instrSize validates an instruction and returns its encoded size.
func instrSize(op string, args []string) (uint32, error) {
	switch op {
	case "HLT", "RET":
		if len(args) != 0 {
			return 0, fmt.Errorf("%s takes no operands", op)
		}
		return sizeHLT, nil
	case "MOV":
		if len(args) != 2 {
			return 0, fmt.Errorf("MOV expects 2 operands")
		}
		if _, ok := parseReg(args[0]); !ok {
			return 0, fmt.Errorf("expected register, got %q", args[0])
		}
		if args[1] == "" {
			return 0, fmt.Errorf("MOV expects a source operand")
		}
		return sizeRegReg, nil
	case "LOAD", "STORE":
		if len(args) != 2 {
			return 0, fmt.Errorf("%s expects 2 operands", op)
		}
		if _, ok := parseReg(args[0]); !ok {
			return 0, fmt.Errorf("expected register, got %q", args[0])
		}
		if args[1] == "" {
			return 0, fmt.Errorf("%s expects an address", op)
		}
		return sizeRegReg, nil
	case "ADD", "SUB", "MUL", "CMP":
		if len(args) != 2 {
			return 0, fmt.Errorf("%s expects 2 registers", op)
		}
		for _, a := range args {
			if _, ok := parseReg(a); !ok {
				return 0, fmt.Errorf("expected register, got %q", a)
			}
		}
		return sizeRegReg, nil
	case "JMP", "JE", "JNE", "CALL":
		if len(args) != 1 || args[0] == "" {
			return 0, fmt.Errorf("%s expects 1 address", op)
		}
		return sizeAddr, nil
	case "PUSH", "POP":
		if len(args) != 1 {
			return 0, fmt.Errorf("%s expects 1 register", op)
		}
		if _, ok := parseReg(args[0]); !ok {
			return 0, fmt.Errorf("expected register, got %q", args[0])
		}
		return sizeReg, nil
	case "SYSCALL":
		if len(args) != 1 || args[0] == "" {
			return 0, fmt.Errorf("SYSCALL expects 1 number")
		}
		return sizeSys, nil
	default:
		return 0, fmt.Errorf("unknown instruction: %s", op)
	}
}

// Assemble compiles GoOS assembly with labels, CALL/RET, and data directives.
// Syntax errors report the source line number.
func Assemble(src string) ([]byte, error) {
	var stmts []stmt
	labels := make(map[string]uint32)
	labelLines := make(map[string]int)
	var offset uint32

	for idx, rawLine := range strings.Split(src, "\n") {
		lineNo := idx + 1
		line := strings.TrimSpace(stripComment(rawLine))
		if line == "" {
			continue
		}
		if strings.HasSuffix(line, ":") {
			lbl := strings.TrimSpace(strings.TrimSuffix(line, ":"))
			if lbl == "" {
				return nil, fmt.Errorf("line %d: empty label", lineNo)
			}
			if strings.ContainsAny(lbl, " \t") {
				return nil, fmt.Errorf("line %d: invalid label %q", lineNo, lbl)
			}
			if prev, dup := labelLines[lbl]; dup {
				return nil, fmt.Errorf("line %d: duplicate label %q (first defined on line %d)", lineNo, lbl, prev)
			}
			labels[lbl] = offset
			labelLines[lbl] = lineNo
			continue
		}

		tok, rest := splitOp(line)
		up := strings.ToUpper(tok)
		st := stmt{line: lineNo, op: up}
		var size uint32
		if strings.HasPrefix(up, ".") {
			switch up {
			case ".BYTE", ".WORD":
				st.args = splitOperands(rest)
				if len(st.args) == 0 {
					return nil, fmt.Errorf("line %d: %s requires at least one value", lineNo, up)
				}
				width := uint32(1)
				if up == ".WORD" {
					width = 4
				}
				size = uint32(len(st.args)) * width
			case ".ASCII", ".ASCIZ":
				s, err := strconv.Unquote(strings.TrimSpace(rest))
				if err != nil {
					return nil, fmt.Errorf("line %d: %s expects a quoted string: %w", lineNo, up, err)
				}
				data := []byte(s)
				if up == ".ASCIZ" {
					data = append(data, 0)
				}
				st.data = data
				size = uint32(len(data))
			case ".SPACE":
				args := splitOperands(rest)
				if len(args) != 1 {
					return nil, fmt.Errorf("line %d: .SPACE expects one byte count", lineNo)
				}
				n, err := strconv.ParseInt(args[0], 0, 64)
				if err != nil || n < 0 {
					return nil, fmt.Errorf("line %d: invalid .SPACE count %q", lineNo, args[0])
				}
				if n > maxCodeSize {
					return nil, fmt.Errorf("line %d: .SPACE %d exceeds max code size %d", lineNo, n, maxCodeSize)
				}
				st.space = int(n)
				size = uint32(n)
			default:
				return nil, fmt.Errorf("line %d: unknown directive: %s", lineNo, up)
			}
		} else {
			st.args = splitOperands(rest)
			var err error
			size, err = instrSize(up, st.args)
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", lineNo, err)
			}
		}

		if uint64(offset)+uint64(size) > uint64(maxCodeSize) {
			return nil, fmt.Errorf("line %d: program too large (max %d bytes)", lineNo, maxCodeSize)
		}
		offset += size
		stmts = append(stmts, st)
	}

	writeU32 := func(buf *bytes.Buffer, v uint32) {
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], v)
		buf.Write(b[:])
	}
	resolveVal := func(tok string) (int64, error) {
		tok = strings.TrimSpace(tok)
		if addr, ok := labels[tok]; ok {
			return int64(addr), nil
		}
		v, err := strconv.ParseInt(tok, 0, 64)
		if err != nil {
			return 0, fmt.Errorf("unresolved label or invalid number %q", tok)
		}
		return v, nil
	}

	var code bytes.Buffer
	for _, st := range stmts {
		switch st.op {
		case "HLT":
			code.WriteByte(vm.OpHLT)
		case "RET":
			code.WriteByte(vm.OpRET)
		case "MOV":
			r1, _ := parseReg(st.args[0])
			if r2, ok := parseReg(st.args[1]); ok {
				code.WriteByte(vm.OpMOVReg)
				writeU32(&code, r1)
				writeU32(&code, r2)
			} else {
				val, err := resolveVal(st.args[1])
				if err != nil {
					return nil, fmt.Errorf("line %d: %w", st.line, err)
				}
				code.WriteByte(vm.OpMOVImm)
				writeU32(&code, r1)
				writeU32(&code, uint32(val))
			}
		case "LOAD", "STORE":
			r1, _ := parseReg(st.args[0])
			addr, err := resolveVal(st.args[1])
			if err != nil {
				return nil, fmt.Errorf("line %d: bad address: %w", st.line, err)
			}
			if st.op == "LOAD" {
				code.WriteByte(vm.OpLOAD)
			} else {
				code.WriteByte(vm.OpSTORE)
			}
			writeU32(&code, r1)
			writeU32(&code, uint32(addr))
		case "ADD", "SUB", "MUL", "CMP":
			r1, _ := parseReg(st.args[0])
			r2, _ := parseReg(st.args[1])
			var op byte
			switch st.op {
			case "ADD":
				op = vm.OpADD
			case "SUB":
				op = vm.OpSUB
			case "MUL":
				op = vm.OpMUL
			case "CMP":
				op = vm.OpCMP
			}
			code.WriteByte(op)
			writeU32(&code, r1)
			writeU32(&code, r2)
		case "JMP", "JE", "JNE", "CALL":
			addr, err := resolveVal(st.args[0])
			if err != nil {
				return nil, fmt.Errorf("line %d: bad jump target: %w", st.line, err)
			}
			var op byte
			switch st.op {
			case "JMP":
				op = vm.OpJMP
			case "JE":
				op = vm.OpJE
			case "JNE":
				op = vm.OpJNE
			case "CALL":
				op = vm.OpCALL
			}
			code.WriteByte(op)
			writeU32(&code, uint32(addr))
		case "PUSH", "POP":
			r1, _ := parseReg(st.args[0])
			if st.op == "PUSH" {
				code.WriteByte(vm.OpPUSH)
			} else {
				code.WriteByte(vm.OpPOP)
			}
			writeU32(&code, r1)
		case "SYSCALL":
			num, err := resolveVal(st.args[0])
			if err != nil {
				return nil, fmt.Errorf("line %d: bad syscall number: %w", st.line, err)
			}
			code.WriteByte(vm.OpSYSCALL)
			writeU32(&code, uint32(num))
		case ".BYTE":
			for _, arg := range st.args {
				v, err := resolveVal(arg)
				if err != nil {
					return nil, fmt.Errorf("line %d: bad .BYTE value: %w", st.line, err)
				}
				if v < 0 || v > 0xFF {
					return nil, fmt.Errorf("line %d: .BYTE value %d out of range 0..255", st.line, v)
				}
				code.WriteByte(byte(v))
			}
		case ".WORD":
			for _, arg := range st.args {
				v, err := resolveVal(arg)
				if err != nil {
					return nil, fmt.Errorf("line %d: bad .WORD value: %w", st.line, err)
				}
				writeU32(&code, uint32(v))
			}
		case ".ASCII", ".ASCIZ":
			code.Write(st.data)
		case ".SPACE":
			code.Write(make([]byte, st.space))
		}
	}

	var out bytes.Buffer
	out.WriteString(MagicGoOS)
	writeU32(&out, uint32(code.Len()))
	out.Write(code.Bytes())
	return out.Bytes(), nil
}

// DecodeBinary extracts code from a GoOS executable container.
func DecodeBinary(raw []byte) ([]byte, error) {
	if len(raw) < len(MagicGoOS)+4 || string(raw[:len(MagicGoOS)]) != MagicGoOS {
		return nil, errors.New("invalid GoOS binary header")
	}
	sz := binary.LittleEndian.Uint32(raw[len(MagicGoOS) : len(MagicGoOS)+4])
	start := len(MagicGoOS) + 4
	if int(sz) > len(raw)-start {
		return nil, errors.New("truncated GoOS binary")
	}
	return raw[start : start+int(sz)], nil
}
