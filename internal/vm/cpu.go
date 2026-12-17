// Package vm implements the GoOS virtual machine with 8 registers (R0..R7),
// 64 KiB of RAM per process, a stack, ZF/CF flags, 19 opcodes, and SYSCALL.
//
// The Step execution model lets the scheduler divide execution into quanta
// and emulate preemptive multitasking. SYSCALL 3 exits with R0 as code,
// SYSCALL 4 prints a NUL-terminated string at R0, and SYSCALL 5 yields the
// rest of the current quantum.
package vm

import (
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	// RAMSize is the amount of memory available to each process (64 KiB).
	RAMSize = 64 * 1024
	// NumRegs is the number of general-purpose registers.
	NumRegs = 8
)

// Processor flags.
const (
	FlagZF uint8 = 1 << 0 // Set when a comparison is equal
	FlagCF uint8 = 1 << 1 // Set when the first operand is less than the second
)

// Bytecode opcodes (one opcode byte followed by optional 32-bit operands).
const (
	OpHLT     byte = 0x00
	OpMOVReg  byte = 0x01 // reg, reg
	OpMOVImm  byte = 0x02 // reg, imm32
	OpLOAD    byte = 0x03 // reg, addr32
	OpSTORE   byte = 0x04 // reg, addr32
	OpADD     byte = 0x10 // reg, reg
	OpSUB     byte = 0x11 // reg, reg
	OpMUL     byte = 0x12 // reg, reg
	OpCMP     byte = 0x13 // reg, reg
	OpJMP     byte = 0x20 // addr32
	OpJE      byte = 0x21 // addr32
	OpJNE     byte = 0x22 // addr32
	OpCALL    byte = 0x23 // addr32
	OpRET     byte = 0x24
	OpPUSH    byte = 0x30 // reg
	OpPOP     byte = 0x31 // reg
	OpSYSCALL byte = 0x40 // imm32 (1=print R0 as int, 2=putc R0, 3=exit R0, 4=print string at R0, 5=yield)
)

// ErrIllegalOpcode indicates an invalid opcode.
var ErrIllegalOpcode = errors.New("illegal opcode")

// CPU is a GoOS virtual processor.
type CPU struct {
	R           [NumRegs]int32
	IP          uint32
	SP          uint32
	Flags       uint8
	Halted      bool
	Yielded     bool // set by SYSCALL 5 to end the current quantum early
	ExitCode    int  // valid when HasExitCode is true (SYSCALL 3)
	HasExitCode bool
	RAM         []byte
}

// NewCPU creates a CPU with the program loaded at the start of RAM.
func NewCPU(code []byte) (*CPU, error) {
	if len(code) > RAMSize-256 {
		return nil, fmt.Errorf("binary too large: %d bytes", len(code))
	}
	cpu := &CPU{
		SP:  RAMSize,
		RAM: make([]byte, RAMSize),
	}
	copy(cpu.RAM, code)
	return cpu, nil
}

func (c *CPU) readU32() (uint32, error) {
	if int(c.IP)+4 > len(c.RAM) {
		return 0, errors.New("unexpected end of code")
	}
	v := binary.LittleEndian.Uint32(c.RAM[c.IP : c.IP+4])
	c.IP += 4
	return v, nil
}

func (c *CPU) setZFCmp(a, b int32) {
	c.Flags = 0
	if a == b {
		c.Flags |= FlagZF
	}
	if a < b {
		c.Flags |= FlagCF
	}
}

// checkReg returns an error for an invalid register index.
func checkReg(reg uint32) error {
	if reg >= NumRegs {
		return fmt.Errorf("trap: invalid register R%d", reg)
	}
	return nil
}

// Step executes one instruction and returns any SYSCALL output or an error.
// Invalid registers and out-of-range RAM addresses cause a trap instead of being ignored.
func (c *CPU) Step() (string, error) {
	if c.Halted {
		return "", nil
	}
	if int(c.IP) >= len(c.RAM) {
		c.Halted = true
		return "", nil
	}
	op := c.RAM[c.IP]
	c.IP++

	switch op {
	case OpHLT:
		c.Halted = true
	case OpMOVReg:
		dst, err := c.readU32()
		if err != nil {
			return "", err
		}
		src, err := c.readU32()
		if err != nil {
			return "", err
		}
		if err := checkReg(dst); err != nil {
			return "", err
		}
		if err := checkReg(src); err != nil {
			return "", err
		}
		c.R[dst] = c.R[src]
	case OpMOVImm:
		dst, err := c.readU32()
		if err != nil {
			return "", err
		}
		imm, err := c.readU32()
		if err != nil {
			return "", err
		}
		if err := checkReg(dst); err != nil {
			return "", err
		}
		c.R[dst] = int32(imm)
	case OpLOAD:
		dst, err := c.readU32()
		if err != nil {
			return "", err
		}
		addr, err := c.readU32()
		if err != nil {
			return "", err
		}
		if err := checkReg(dst); err != nil {
			return "", err
		}
		if int(addr)+4 > len(c.RAM) {
			return "", fmt.Errorf("trap: LOAD out of RAM bounds (addr=%d)", addr)
		}
		c.R[dst] = int32(binary.LittleEndian.Uint32(c.RAM[addr : addr+4]))
	case OpSTORE:
		src, err := c.readU32()
		if err != nil {
			return "", err
		}
		addr, err := c.readU32()
		if err != nil {
			return "", err
		}
		if err := checkReg(src); err != nil {
			return "", err
		}
		if int(addr)+4 > len(c.RAM) {
			return "", fmt.Errorf("trap: STORE out of RAM bounds (addr=%d)", addr)
		}
		binary.LittleEndian.PutUint32(c.RAM[addr:addr+4], uint32(c.R[src]))
	case OpADD:
		a, err := c.readU32()
		if err != nil {
			return "", err
		}
		b, err := c.readU32()
		if err != nil {
			return "", err
		}
		if err := checkReg(a); err != nil {
			return "", err
		}
		if err := checkReg(b); err != nil {
			return "", err
		}
		c.R[a] += c.R[b]
		c.Flags = 0
		if c.R[a] == 0 {
			c.Flags |= FlagZF
		}
	case OpSUB:
		a, err := c.readU32()
		if err != nil {
			return "", err
		}
		b, err := c.readU32()
		if err != nil {
			return "", err
		}
		if err := checkReg(a); err != nil {
			return "", err
		}
		if err := checkReg(b); err != nil {
			return "", err
		}
		c.R[a] -= c.R[b]
		c.Flags = 0
		if c.R[a] == 0 {
			c.Flags |= FlagZF
		}
	case OpMUL:
		a, err := c.readU32()
		if err != nil {
			return "", err
		}
		b, err := c.readU32()
		if err != nil {
			return "", err
		}
		if err := checkReg(a); err != nil {
			return "", err
		}
		if err := checkReg(b); err != nil {
			return "", err
		}
		c.R[a] *= c.R[b]
	case OpCMP:
		a, err := c.readU32()
		if err != nil {
			return "", err
		}
		b, err := c.readU32()
		if err != nil {
			return "", err
		}
		if err := checkReg(a); err != nil {
			return "", err
		}
		if err := checkReg(b); err != nil {
			return "", err
		}
		c.setZFCmp(c.R[a], c.R[b])
	case OpJMP:
		addr, err := c.readU32()
		if err != nil {
			return "", err
		}
		c.IP = addr
	case OpJE:
		addr, err := c.readU32()
		if err != nil {
			return "", err
		}
		if c.Flags&FlagZF != 0 {
			c.IP = addr
		}
	case OpJNE:
		addr, err := c.readU32()
		if err != nil {
			return "", err
		}
		if c.Flags&FlagZF == 0 {
			c.IP = addr
		}
	case OpCALL:
		addr, err := c.readU32()
		if err != nil {
			return "", err
		}
		if c.SP < 4 {
			return "", errors.New("stack overflow")
		}
		c.SP -= 4
		binary.LittleEndian.PutUint32(c.RAM[c.SP:c.SP+4], c.IP)
		c.IP = addr
	case OpRET:
		if int(c.SP)+4 > len(c.RAM) {
			return "", errors.New("stack underflow")
		}
		ret := binary.LittleEndian.Uint32(c.RAM[c.SP : c.SP+4])
		c.SP += 4
		c.IP = ret
	case OpPUSH:
		reg, err := c.readU32()
		if err != nil {
			return "", err
		}
		if err := checkReg(reg); err != nil {
			return "", err
		}
		if c.SP < 4 {
			return "", errors.New("stack overflow")
		}
		c.SP -= 4
		binary.LittleEndian.PutUint32(c.RAM[c.SP:c.SP+4], uint32(c.R[reg]))
	case OpPOP:
		reg, err := c.readU32()
		if err != nil {
			return "", err
		}
		if err := checkReg(reg); err != nil {
			return "", err
		}
		if int(c.SP)+4 > len(c.RAM) {
			return "", errors.New("stack underflow")
		}
		c.R[reg] = int32(binary.LittleEndian.Uint32(c.RAM[c.SP : c.SP+4]))
		c.SP += 4
	case OpSYSCALL:
		sysNum, err := c.readU32()
		if err != nil {
			return "", err
		}
		switch sysNum {
		case 1:
			return fmt.Sprintf("%d\n", c.R[0]), nil
		case 2:
			return string(rune(c.R[0])), nil
		case 3:
			c.ExitCode = int(c.R[0])
			c.HasExitCode = true
			c.Halted = true
			return "", nil
		case 4:
			addr := c.R[0]
			if addr < 0 || int(addr) >= len(c.RAM) {
				return "", fmt.Errorf("trap: string address out of RAM bounds (addr=%d)", addr)
			}
			end := int(addr)
			for end < len(c.RAM) && c.RAM[end] != 0 {
				end++
			}
			return string(c.RAM[addr:end]), nil
		case 5:
			c.Yielded = true
			return "", nil
		default:
			return "", fmt.Errorf("unknown syscall %d", sysNum)
		}
	default:
		return "", fmt.Errorf("%w 0x%02x at IP=%d", ErrIllegalOpcode, op, c.IP-1)
	}
	return "", nil
}
