package vm

import (
	"encoding/binary"
	"errors"
	"strings"
	"testing"
)

// runSteps выполняет до maxSteps инструкций и возвращает накопленный вывод.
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

// u32leb собирает little-endian операнд.
func u32leb(v uint32) []byte {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], v)
	return b[:]
}

// movImm — MOV reg, imm32.
func movImm(reg, imm uint32) []byte {
	return append([]byte{OpMOVImm}, append(u32leb(reg), u32leb(imm)...)...)
}

// regReg — reg,reg инструкция.
func regReg(op byte, a, b uint32) []byte {
	return append([]byte{op}, append(u32leb(a), u32leb(b)...)...)
}

// addrIns — jmp-подобная инструкция с адресом.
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
	code = append(code, regReg(OpCMP, 0, 1)...) // равны -> ZF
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
	// Сумма 1..5 = 15: цикл с JE (выход при i==5) и JMP назад.
	var code []byte
	code = append(code, movImm(0, 0)...) // R0 = sum
	code = append(code, movImm(1, 1)...) // R1 = i
	code = append(code, movImm(2, 5)...) // R2 = limit
	loopOff := uint32(len(code))
	code = append(code, regReg(OpADD, 0, 1)...)     // sum += i
	code = append(code, regReg(OpCMP, 1, 2)...)     // cmp i, 5
	jeOff := len(code)
	code = append(code, addrIns(OpJE, 0)...)        // JE done (патчим ниже)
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
	// R0 != R1 -> JNE срабатывает, SYSCALL пропускается, вывод пустой.
	var code []byte
	code = append(code, movImm(0, 1)...)
	code = append(code, movImm(1, 2)...)
	code = append(code, regReg(OpCMP, 0, 1)...)
	skip := len(code)
	code = append(code, addrIns(OpJNE, 0)...) // патчим после HLT
	code = append(code, syscallIns(1)...)    // пропускается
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
	code = append(code, regReg(OpMOVReg, 0, 1)...)               // R0 = R1 (SYSCALL печатает R0)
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
	// LOAD/STORE адресуют RAM напрямую: второй операнд — абсолютный адрес.
	var code []byte
	code = append(code, movImm(0, 0x12345678)...)
	code = append(code, regReg(OpSTORE, 0, 4096)...) // RAM[4096] = R0
	code = append(code, regReg(OpLOAD, 3, 4096)...)  // R3 = RAM[4096]
	code = append(code, regReg(OpMOVReg, 0, 3)...)   // R0 = R3 (SYSCALL печатает R0)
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
	// MOV R8 (невалидный регистр) — trap, а не silent no-op.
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
	code = append(code, regReg(OpSTORE, 0, RAMSize+1024)...) // STORE за пределами RAM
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
	c, err := NewCPU([]byte{0xFF}) // невалидный опкод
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
	code = append(code, syscallIns(9)...) // неизвестный syscall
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
	s, err := c.Step() // повторный Step — no-op
	if err != nil || s != "" {
		t.Fatalf("Step after halt must be no-op, got (%q, %v)", s, err)
	}
}

func TestStackOverflow(t *testing.T) {
	// Guard SP < 4 проверяем напрямую: стек растёт вниз и при циклических
	// PUSH раньше затирает код (нулевой экран = HLT), чем достигает 0.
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
	// POP при SP=RAMSize (пустой стек) -> trap.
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
