// Package asm — мини-ассемблер GoOS: компилирует простой текстовый ассемблер
// с метками (двухпроходная сборка, поддерживаются форвард-ссылки) в бинарный
// формат GoOS: магик "GOOSB001" + uint32 len(code) + code.
package asm

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"goos/internal/vm"
)

// MagicGoOS — сигнатура исполняемого файла GoOS.
const MagicGoOS = "GOOSB001"

// instruction — размер опкод+операнды в байтах.
const (
	sizeHLT    = 1
	sizeRegReg = 1 + 8 // MOV reg,reg / LOAD / STORE / ADD / SUB / MUL / CMP
	sizeAddr   = 1 + 4 // JMP / JE / JNE
	sizeReg    = 1 + 4 // PUSH / POP
	sizeSys    = 1 + 4 // SYSCALL
)

// parseReg разбирает токен регистра (R0..R7).
func parseReg(tok string) (uint32, bool) {
	tok = strings.ToUpper(strings.TrimSuffix(strings.TrimSpace(tok), ","))
	if len(tok) == 2 && tok[0] == 'R' && tok[1] >= '0' && tok[1] <= '7' {
		return uint32(tok[1] - '0'), true
	}
	return 0, false
}

// Assemble компилирует ассемблер с метками (`loop:`) в бинарник GoOS.
// Невалидные регистры и неизвестные инструкции — ошибка на этапе сборки.
func Assemble(src string) ([]byte, error) {
	type lineItem struct {
		raw string
	}
	var items []lineItem
	labels := make(map[string]uint32)
	var offset uint32

	for _, rawLine := range strings.Split(src, "\n") {
		if idx := strings.IndexAny(rawLine, ";#"); idx >= 0 {
			rawLine = rawLine[:idx]
		}
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if strings.HasSuffix(line, ":") {
			lbl := strings.TrimSpace(strings.TrimSuffix(line, ":"))
			if lbl == "" {
				return nil, errors.New("empty label")
			}
			labels[lbl] = offset
			continue
		}
		items = append(items, lineItem{raw: line})

		parts := strings.Fields(strings.ReplaceAll(line, ",", " "))
		mnem := strings.ToUpper(parts[0])
		switch mnem {
		case "HLT":
			offset += sizeHLT
		case "MOV":
			if len(parts) != 3 {
				return nil, fmt.Errorf("bad MOV: %s", line)
			}
			if _, ok := parseReg(parts[1]); !ok {
				return nil, fmt.Errorf("expected register in %s", line)
			}
			offset += sizeRegReg
		case "LOAD", "STORE":
			if len(parts) != 3 {
				return nil, fmt.Errorf("bad %s: %s", mnem, line)
			}
			if _, ok := parseReg(parts[1]); !ok {
				return nil, fmt.Errorf("expected register in %s", line)
			}
			offset += sizeRegReg
		case "ADD", "SUB", "MUL", "CMP":
			if len(parts) != 3 {
				return nil, fmt.Errorf("bad %s: %s", mnem, line)
			}
			if _, ok := parseReg(parts[1]); !ok {
				return nil, fmt.Errorf("expected register in %s", line)
			}
			if _, ok := parseReg(parts[2]); !ok {
				return nil, fmt.Errorf("expected register in %s", line)
			}
			offset += sizeRegReg
		case "JMP", "JE", "JNE":
			if len(parts) != 2 {
				return nil, fmt.Errorf("bad %s: %s", mnem, line)
			}
			offset += sizeAddr
		case "PUSH", "POP":
			if len(parts) != 2 {
				return nil, fmt.Errorf("bad %s: %s", mnem, line)
			}
			if _, ok := parseReg(parts[1]); !ok {
				return nil, fmt.Errorf("expected register in %s", line)
			}
			offset += sizeReg
		case "SYSCALL":
			if len(parts) != 2 {
				return nil, fmt.Errorf("bad SYSCALL: %s", line)
			}
			offset += sizeSys
		default:
			return nil, fmt.Errorf("unknown instruction: %s", mnem)
		}
	}

	var code bytes.Buffer
	resolveVal := func(tok string) (int64, error) {
		tok = strings.TrimSpace(tok)
		if addr, ok := labels[tok]; ok {
			return int64(addr), nil
		}
		return strconv.ParseInt(tok, 0, 64)
	}

	for _, it := range items {
		parts := strings.Fields(strings.ReplaceAll(it.raw, ",", " "))
		mnem := strings.ToUpper(parts[0])
		switch mnem {
		case "HLT":
			code.WriteByte(vm.OpHLT)
		case "MOV":
			r1, _ := parseReg(parts[1])
			if r2, ok := parseReg(parts[2]); ok {
				code.WriteByte(vm.OpMOVReg)
				_ = binary.Write(&code, binary.LittleEndian, r1)
				_ = binary.Write(&code, binary.LittleEndian, r2)
			} else {
				val, err := resolveVal(parts[2])
				if err != nil {
					return nil, fmt.Errorf("bad operand in %s: %w", it.raw, err)
				}
				code.WriteByte(vm.OpMOVImm)
				_ = binary.Write(&code, binary.LittleEndian, r1)
				_ = binary.Write(&code, binary.LittleEndian, uint32(val))
			}
		case "LOAD", "STORE":
			r1, _ := parseReg(parts[1])
			addr, err := resolveVal(parts[2])
			if err != nil {
				return nil, fmt.Errorf("bad address in %s: %w", it.raw, err)
			}
			if mnem == "LOAD" {
				code.WriteByte(vm.OpLOAD)
			} else {
				code.WriteByte(vm.OpSTORE)
			}
			_ = binary.Write(&code, binary.LittleEndian, r1)
			_ = binary.Write(&code, binary.LittleEndian, uint32(addr))
		case "ADD", "SUB", "MUL", "CMP":
			r1, _ := parseReg(parts[1])
			r2, _ := parseReg(parts[2])
			switch mnem {
			case "ADD":
				code.WriteByte(vm.OpADD)
			case "SUB":
				code.WriteByte(vm.OpSUB)
			case "MUL":
				code.WriteByte(vm.OpMUL)
			case "CMP":
				code.WriteByte(vm.OpCMP)
			}
			_ = binary.Write(&code, binary.LittleEndian, r1)
			_ = binary.Write(&code, binary.LittleEndian, r2)
		case "JMP", "JE", "JNE":
			addr, err := resolveVal(parts[1])
			if err != nil {
				return nil, fmt.Errorf("bad label/addr in %s: %w", it.raw, err)
			}
			switch mnem {
			case "JMP":
				code.WriteByte(vm.OpJMP)
			case "JE":
				code.WriteByte(vm.OpJE)
			case "JNE":
				code.WriteByte(vm.OpJNE)
			}
			_ = binary.Write(&code, binary.LittleEndian, uint32(addr))
		case "PUSH", "POP":
			r1, _ := parseReg(parts[1])
			if mnem == "PUSH" {
				code.WriteByte(vm.OpPUSH)
			} else {
				code.WriteByte(vm.OpPOP)
			}
			_ = binary.Write(&code, binary.LittleEndian, r1)
		case "SYSCALL":
			num, err := resolveVal(parts[1])
			if err != nil {
				return nil, fmt.Errorf("bad syscall num in %s: %w", it.raw, err)
			}
			code.WriteByte(vm.OpSYSCALL)
			_ = binary.Write(&code, binary.LittleEndian, uint32(num))
		}
	}

	var out bytes.Buffer
	out.WriteString(MagicGoOS)
	_ = binary.Write(&out, binary.LittleEndian, uint32(code.Len()))
	out.Write(code.Bytes())
	return out.Bytes(), nil
}

// DecodeBinary извлекает код из контейнера GoOS (магик + размер + код).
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
