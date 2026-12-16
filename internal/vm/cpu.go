// Package vm реализует виртуальную машину GoOS: 8 регистров R0..R7,
// 64 КБ RAM на процесс, стек, флаги ZF/CF, набор из 17 опкодов и SYSCALL.
//
// Шаговая модель (Step) позволяет планировщику нарезать выполнение квантами
// и эмулировать вытесняющую многозадачность.
package vm

import (
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	// RAMSize — объём памяти процесса (64 КБ).
	RAMSize = 64 * 1024
	// NumRegs — количество регистров общего назначения.
	NumRegs = 8
)

// Флаги процессора.
const (
	FlagZF uint8 = 1 << 0 // результат сравнения равен
	FlagCF uint8 = 1 << 1 // первый операнд меньше второго
)

// Опкоды байт-кода (1 байт опкод + опциональные 32-битные операнды).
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
	OpPUSH    byte = 0x30 // reg
	OpPOP     byte = 0x31 // reg
	OpSYSCALL byte = 0x40 // imm32 (1=print R0 as int, 2=putc R0)
)

// ErrIllegalOpcode — невалидный опкод.
var ErrIllegalOpcode = errors.New("illegal opcode")

// CPU — виртуальный процессор GoOS.
type CPU struct {
	R      [NumRegs]int32
	IP     uint32
	SP     uint32
	Flags  uint8
	Halted bool
	RAM    []byte
}

// NewCPU создаёт CPU с программой, загруженной в начало RAM.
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

// checkReg возвращает ошибку для невалидного номера регистра.
func checkReg(reg uint32) error {
	if reg >= NumRegs {
		return fmt.Errorf("trap: invalid register R%d", reg)
	}
	return nil
}

// Step выполняет одну инструкцию и возвращает вывод SYSCALL (если был) или ошибку.
// Невалидные регистры и адреса вне RAM приводят к trap (ошибке), а не к молчаливому no-op.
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
		default:
			return "", fmt.Errorf("unknown syscall %d", sysNum)
		}
	default:
		return "", fmt.Errorf("%w 0x%02x at IP=%d", ErrIllegalOpcode, op, c.IP-1)
	}
	return "", nil
}
