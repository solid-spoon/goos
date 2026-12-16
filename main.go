//go:build linux || darwin || freebsd || openbsd || netbsd

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// ============================================================================
// 1. МИКРОЯДРО (kernel)
// ============================================================================

type MsgKind int

const (
	MsgCall MsgKind = iota
	MsgCast
	MsgEvent
)

type Message struct {
	Kind    MsgKind
	From    string
	Target  string
	Action  string
	Payload any
	Reply   chan Reply
}

type Reply struct {
	Data any
	Err  error
}

type Module interface {
	Name() string
	Run(ctx context.Context, k *Kernel, in <-chan Message) error
}

type subEntry struct {
	id int
	ch chan Message
}

type Kernel struct {
	mu      sync.RWMutex
	modules map[string]Module
	inboxes map[string]chan Message
	subs    map[string][]subEntry
	nextSub int
	wg      sync.WaitGroup
}

func NewKernel() *Kernel {
	return &Kernel{
		modules: make(map[string]Module),
		inboxes: make(map[string]chan Message),
		subs:    make(map[string][]subEntry),
	}
}

func (k *Kernel) Register(ctx context.Context, m Module) {
	name := m.Name()
	in := make(chan Message, 64)

	k.mu.Lock()
	k.modules[name] = m
	k.inboxes[name] = in
	k.mu.Unlock()

	k.wg.Add(1)
	go k.supervise(ctx, name, in)
}

func (k *Kernel) supervise(ctx context.Context, name string, in chan Message) {
	defer k.wg.Done()
	for {
		if ctx.Err() != nil {
			return
		}
		k.mu.RLock()
		m := k.modules[name]
		k.mu.RUnlock()
		if m == nil {
			return
		}

		panicErr := k.runModuleOnce(ctx, m, in)
		if ctx.Err() != nil {
			return
		}
		if panicErr != nil {
			k.Publish("kernel.panic", map[string]any{"module": name, "err": panicErr.Error()})
			select {
			case <-ctx.Done():
				return
			case <-time.After(150 * time.Millisecond):
			}
		} else {
			return
		}
	}
}

func (k *Kernel) runModuleOnce(ctx context.Context, m Module, in <-chan Message) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic in %s: %v", m.Name(), r)
		}
	}()
	return m.Run(ctx, k, in)
}

func (k *Kernel) Cast(from, target, action string, payload any) error {
	k.mu.RLock()
	in, ok := k.inboxes[target]
	k.mu.RUnlock()
	if !ok {
		return fmt.Errorf("service %q not found", target)
	}
	msg := Message{Kind: MsgCast, From: from, Target: target, Action: action, Payload: payload}
	select {
	case in <- msg:
		return nil
	default:
		return fmt.Errorf("service %q inbox full", target)
	}
}

func (k *Kernel) Call(ctx context.Context, from, target, action string, payload any) (any, error) {
	k.mu.RLock()
	in, ok := k.inboxes[target]
	k.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("service %q not found", target)
	}
	repCh := make(chan Reply, 1)
	msg := Message{Kind: MsgCall, From: from, Target: target, Action: action, Payload: payload, Reply: repCh}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case in <- msg:
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case rep := <-repCh:
		return rep.Data, rep.Err
	}
}

func (k *Kernel) Subscribe(topic string, buf int) (<-chan Message, func()) {
	if buf <= 0 {
		buf = 16
	}
	ch := make(chan Message, buf)
	k.mu.Lock()
	k.nextSub++
	id := k.nextSub
	k.subs[topic] = append(k.subs[topic], subEntry{id: id, ch: ch})
	k.mu.Unlock()

	unsub := func() {
		k.mu.Lock()
		list := k.subs[topic]
		for i, item := range list {
			if item.id == id {
				k.subs[topic] = append(list[:i], list[i+1:]...)
				close(item.ch)
				break
			}
		}
		k.mu.Unlock()
	}
	return ch, unsub
}

func (k *Kernel) Publish(topic string, payload any) {
	k.mu.RLock()
	list := append([]subEntry(nil), k.subs[topic]...)
	k.mu.RUnlock()

	msg := Message{Kind: MsgEvent, Action: topic, Payload: payload}
	for _, item := range list {
		select {
		case item.ch <- msg:
		default:
		}
	}
}

func (k *Kernel) Wait() {
	k.wg.Wait()
}

func replyOK(msg Message, data any) {
	if msg.Reply != nil {
		msg.Reply <- Reply{Data: data}
	}
}

func replyErr(msg Message, err error) {
	if msg.Reply != nil {
		msg.Reply <- Reply{Err: err}
	}
}

// ============================================================================
// 2. ВИРТУАЛЬНОЕ ЖЕЛЕЗО И МИНИ-АССЕМБЛЕР (vm)
// ============================================================================

const (
	RAMSize   = 64 * 1024 // 64 КБ на процесс
	NumRegs   = 8         // R0..R7
	FlagZF    = 1 << 0
	FlagCF    = 1 << 1
	MagicGoOS = "GOOSB001"
)

// Опкоды байт-кода (1 байт опкод + опциональные 32-битные операнды)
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

type CPU struct {
	R      [NumRegs]int32
	IP     uint32
	SP     uint32
	Flags  uint8
	Halted bool
	RAM    []byte
}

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

// Step выполняет одну инструкцию и возвращает вывод SYSCALL (если был) или ошибку.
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
		if dst < NumRegs && src < NumRegs {
			c.R[dst] = c.R[src]
		}
	case OpMOVImm:
		dst, err := c.readU32()
		if err != nil {
			return "", err
		}
		imm, err := c.readU32()
		if err != nil {
			return "", err
		}
		if dst < NumRegs {
			c.R[dst] = int32(imm)
		}
	case OpLOAD:
		dst, err := c.readU32()
		if err != nil {
			return "", err
		}
		addr, err := c.readU32()
		if err != nil {
			return "", err
		}
		if int(addr)+4 <= len(c.RAM) && dst < NumRegs {
			c.R[dst] = int32(binary.LittleEndian.Uint32(c.RAM[addr : addr+4]))
		}
	case OpSTORE:
		src, err := c.readU32()
		if err != nil {
			return "", err
		}
		addr, err := c.readU32()
		if err != nil {
			return "", err
		}
		if int(addr)+4 <= len(c.RAM) && src < NumRegs {
			binary.LittleEndian.PutUint32(c.RAM[addr:addr+4], uint32(c.R[src]))
		}
	case OpADD:
		a, err := c.readU32()
		if err != nil {
			return "", err
		}
		b, err := c.readU32()
		if err != nil {
			return "", err
		}
		if a < NumRegs && b < NumRegs {
			c.R[a] += c.R[b]
			c.Flags = 0
			if c.R[a] == 0 {
				c.Flags |= FlagZF
			}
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
		if a < NumRegs && b < NumRegs {
			c.R[a] -= c.R[b]
			c.Flags = 0
			if c.R[a] == 0 {
				c.Flags |= FlagZF
			}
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
		if a < NumRegs && b < NumRegs {
			c.R[a] *= c.R[b]
		}
	case OpCMP:
		a, err := c.readU32()
		if err != nil {
			return "", err
		}
		b, err := c.readU32()
		if err != nil {
			return "", err
		}
		if a < NumRegs && b < NumRegs {
			c.setZFCmp(c.R[a], c.R[b])
		}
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
		if c.SP < 4 || reg >= NumRegs {
			return "", errors.New("stack overflow")
		}
		c.SP -= 4
		binary.LittleEndian.PutUint32(c.RAM[c.SP:c.SP+4], uint32(c.R[reg]))
	case OpPOP:
		reg, err := c.readU32()
		if err != nil {
			return "", err
		}
		if int(c.SP)+4 > len(c.RAM) || reg >= NumRegs {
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
		return "", fmt.Errorf("illegal opcode 0x%02x at IP=%d", op, c.IP-1)
	}
	return "", nil
}

func parseReg(tok string) (uint32, bool) {
	tok = strings.ToUpper(strings.TrimSuffix(strings.TrimSpace(tok), ","))
	if len(tok) == 2 && tok[0] == 'R' && tok[1] >= '0' && tok[1] <= '7' {
		return uint32(tok[1] - '0'), true
	}
	return 0, false
}

// Assemble компилирует простой ассемблер с метками (`loop:`) в бинарник GoOS.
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
			labels[lbl] = offset
			continue
		}
		items = append(items, lineItem{raw: line})

		parts := strings.Fields(strings.ReplaceAll(line, ",", " "))
		mnem := strings.ToUpper(parts[0])
		switch mnem {
		case "HLT":
			offset += 1
		case "MOV":
			if len(parts) != 3 {
				return nil, fmt.Errorf("bad MOV: %s", line)
			}
			if _, ok := parseReg(parts[2]); ok {
				offset += 1 + 8
			} else {
				offset += 1 + 8
			}
		case "LOAD", "STORE", "ADD", "SUB", "MUL", "CMP":
			offset += 1 + 8
		case "JMP", "JE", "JNE":
			offset += 1 + 4
		case "PUSH", "POP", "SYSCALL":
			offset += 1 + 4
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
			code.WriteByte(OpHLT)
		case "MOV":
			r1, ok1 := parseReg(parts[1])
			if !ok1 {
				return nil, fmt.Errorf("expected register in %s", it.raw)
			}
			if r2, ok2 := parseReg(parts[2]); ok2 {
				code.WriteByte(OpMOVReg)
				_ = binary.Write(&code, binary.LittleEndian, r1)
				_ = binary.Write(&code, binary.LittleEndian, r2)
			} else {
				val, err := resolveVal(parts[2])
				if err != nil {
					return nil, fmt.Errorf("bad operand in %s: %w", it.raw, err)
				}
				code.WriteByte(OpMOVImm)
				_ = binary.Write(&code, binary.LittleEndian, r1)
				_ = binary.Write(&code, binary.LittleEndian, uint32(val))
			}
		case "LOAD", "STORE":
			r1, ok := parseReg(parts[1])
			if !ok {
				return nil, fmt.Errorf("expected register in %s", it.raw)
			}
			addr, err := resolveVal(parts[2])
			if err != nil {
				return nil, fmt.Errorf("bad address in %s: %w", it.raw, err)
			}
			if mnem == "LOAD" {
				code.WriteByte(OpLOAD)
			} else {
				code.WriteByte(OpSTORE)
			}
			_ = binary.Write(&code, binary.LittleEndian, r1)
			_ = binary.Write(&code, binary.LittleEndian, uint32(addr))
		case "ADD", "SUB", "MUL", "CMP":
			r1, ok1 := parseReg(parts[1])
			r2, ok2 := parseReg(parts[2])
			if !ok1 || !ok2 {
				return nil, fmt.Errorf("expected 2 registers in %s", it.raw)
			}
			switch mnem {
			case "ADD":
				code.WriteByte(OpADD)
			case "SUB":
				code.WriteByte(OpSUB)
			case "MUL":
				code.WriteByte(OpMUL)
			case "CMP":
				code.WriteByte(OpCMP)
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
				code.WriteByte(OpJMP)
			case "JE":
				code.WriteByte(OpJE)
			case "JNE":
				code.WriteByte(OpJNE)
			}
			_ = binary.Write(&code, binary.LittleEndian, uint32(addr))
		case "PUSH", "POP":
			r1, ok := parseReg(parts[1])
			if !ok {
				return nil, fmt.Errorf("expected register in %s", it.raw)
			}
			if mnem == "PUSH" {
				code.WriteByte(OpPUSH)
			} else {
				code.WriteByte(OpPOP)
			}
			_ = binary.Write(&code, binary.LittleEndian, r1)
		case "SYSCALL":
			num, err := resolveVal(parts[1])
			if err != nil {
				return nil, fmt.Errorf("bad syscall num in %s: %w", it.raw, err)
			}
			code.WriteByte(OpSYSCALL)
			_ = binary.Write(&code, binary.LittleEndian, uint32(num))
		}
	}

	var out bytes.Buffer
	out.WriteString(MagicGoOS)
	_ = binary.Write(&out, binary.LittleEndian, uint32(code.Len()))
	out.Write(code.Bytes())
	return out.Bytes(), nil
}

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

// ============================================================================
// 3. ВИРТУАЛЬНАЯ ФАЙЛОВАЯ СИСТЕМА (vfs)
// ============================================================================

type VNode struct {
	Name    string
	IsDir   bool
	Mode    string
	ModTime time.Time
	Data    []byte
	Children map[string]*VNode
}

type VFSService struct {
	mu      sync.RWMutex
	root    *VNode
	imgPath string
	procMod *ProcService
}

func NewVFSService(imgPath string) *VFSService {
	now := time.Now()
	root := &VNode{Name: "/", IsDir: true, Mode: "drwxr-xr-x", ModTime: now, Children: make(map[string]*VNode)}
	v := &VFSService{root: root, imgPath: imgPath}
	v.initTree(now)
	_ = v.loadImageLocked()
	return v
}

func (v *VFSService) SetProcService(ps *ProcService) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.procMod = ps
}

func (v *VFSService) initTree(now time.Time) {
	for _, d := range []string{"/bin", "/etc", "/home", "/home/user", "/tmp", "/proc"} {
		_ = v.mkdirLocked(d, "drwxr-xr-x", now)
	}
	_ = v.writeFileLocked("/etc/motd", []byte("Welcome to GoOS microkernel terminal!\nType 'help' or 'edit /home/user/demo.asm'.\n"), "-rw-r--r--", now)
	_ = v.writeFileLocked("/etc/hostname", []byte("goos-box\n"), "-rw-r--r--", now)

	sampleASM := `; Считаем сумму 1..10 и выводим через SYSCALL 1
MOV R0, 0      ; acc = 0
MOV R1, 1      ; i = 1
MOV R2, 11     ; limit = 11
loop:
CMP R1, R2
JE done
ADD R0, R1
MOV R3, 1
ADD R1, R3
JMP loop
done:
SYSCALL 1
HLT
`
	_ = v.writeFileLocked("/home/user/demo.asm", []byte(sampleASM), "-rw-r--r--", now)
	if bin, err := Assemble(sampleASM); err == nil {
		_ = v.writeFileLocked("/bin/sum10.bin", bin, "-rwxr-xr-x", now)
	}
}

func cleanVPath(p string) string {
	if p == "" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return path.Clean(p)
}

func (v *VFSService) walkLocked(p string) (*VNode, error) {
	p = cleanVPath(p)
	if p == "/" {
		return v.root, nil
	}
	cur := v.root
	for _, part := range strings.Split(strings.TrimPrefix(p, "/"), "/") {
		if !cur.IsDir {
			return nil, fmt.Errorf("not a directory: %s", p)
		}
		nxt, ok := cur.Children[part]
		if !ok {
			return nil, fmt.Errorf("no such file or directory: %s", p)
		}
		cur = nxt
	}
	return cur, nil
}

func (v *VFSService) mkdirLocked(p, mode string, now time.Time) error {
	p = cleanVPath(p)
	if p == "/" {
		return nil
	}
	parentPath, base := path.Split(p)
	parent, err := v.walkLocked(parentPath)
	if err != nil {
		return err
	}
	if !parent.IsDir {
		return fmt.Errorf("not a directory: %s", parentPath)
	}
	if _, exists := parent.Children[base]; exists {
		return nil
	}
	parent.Children[base] = &VNode{
		Name:     base,
		IsDir:    true,
		Mode:     mode,
		ModTime:  now,
		Children: make(map[string]*VNode),
	}
	return nil
}

func (v *VFSService) writeFileLocked(p string, data []byte, mode string, now time.Time) error {
	p = cleanVPath(p)
	if strings.HasPrefix(p, "/proc/") {
		return errors.New("/proc is read-only")
	}
	parentPath, base := path.Split(p)
	parent, err := v.walkLocked(parentPath)
	if err != nil {
		return err
	}
	if !parent.IsDir {
		return fmt.Errorf("not a directory: %s", parentPath)
	}
	cp := append([]byte(nil), data...)
	if existing, ok := parent.Children[base]; ok {
		if existing.IsDir {
			return fmt.Errorf("%s is a directory", p)
		}
		existing.Data = cp
		existing.ModTime = now
		return nil
	}
	parent.Children[base] = &VNode{
		Name:    base,
		IsDir:   false,
		Mode:    mode,
		ModTime: now,
		Data:    cp,
	}
	return nil
}

func (v *VFSService) readProcLocked(p string) ([]byte, bool) {
	switch p {
	case "/proc/uptime":
		up := time.Since(bootTime).Seconds()
		return []byte(fmt.Sprintf("%.2f\n", up)), true
	case "/proc/cpuinfo":
		return []byte("arch        : goos-virtual-8reg\nregisters   : R0..R7, IP, SP\nquantum     : 100 ticks\n"), true
	case "/proc/meminfo":
		var procs int
		if v.procMod != nil {
			procs = len(v.procMod.Snapshot())
		}
		usedKB := procs * (RAMSize / 1024)
		return []byte(fmt.Sprintf("ProcRAMUsed : %d kB (%d procs)\nMaxProcRAM  : %d kB\n", usedKB, procs, RAMSize/1024)), true
	default:
		return nil, false
	}
}

func (v *VFSService) ReadFile(p string) ([]byte, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	p = cleanVPath(p)
	if b, ok := v.readProcLocked(p); ok {
		return b, nil
	}
	n, err := v.walkLocked(p)
	if err != nil {
		return nil, err
	}
	if n.IsDir {
		return nil, fmt.Errorf("%s is a directory", p)
	}
	return append([]byte(nil), n.Data...), nil
}

func (v *VFSService) WriteFile(p string, data []byte, appendMode bool) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	p = cleanVPath(p)
	now := time.Now()
	if appendMode {
		if cur, err := v.walkLocked(p); err == nil && !cur.IsDir {
			merged := append(append([]byte(nil), cur.Data...), data...)
			return v.writeFileLocked(p, merged, cur.Mode, now)
		}
	}
	return v.writeFileLocked(p, data, "-rw-r--r--", now)
}

func (v *VFSService) Mkdir(p string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.mkdirLocked(p, "drwxr-xr-x", time.Now())
}

func (v *VFSService) Remove(p string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	p = cleanVPath(p)
	if p == "/" || strings.HasPrefix(p, "/proc") {
		return errors.New("cannot remove protected path")
	}
	parentPath, base := path.Split(p)
	parent, err := v.walkLocked(parentPath)
	if err != nil {
		return err
	}
	target, ok := parent.Children[base]
	if !ok {
		return fmt.Errorf("no such file or directory: %s", p)
	}
	if target.IsDir && len(target.Children) > 0 {
		return fmt.Errorf("directory not empty: %s", p)
	}
	delete(parent.Children, base)
	return nil
}

func (v *VFSService) ListDir(p string) ([]string, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	p = cleanVPath(p)
	if p == "/proc" {
		return []string{"cpuinfo", "meminfo", "uptime"}, nil
	}
	n, err := v.walkLocked(p)
	if err != nil {
		return nil, err
	}
	if !n.IsDir {
		return []string{fmt.Sprintf("%s %6d %s", n.Mode, len(n.Data), n.Name)}, nil
	}
	names := make([]string, 0, len(n.Children))
	for name := range n.Children {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]string, 0, len(names))
	for _, name := range names {
		ch := n.Children[name]
		sz := len(ch.Data)
		suffix := ""
		if ch.IsDir {
			suffix = "/"
		}
		out = append(out, fmt.Sprintf("%s %6d %s%s", ch.Mode, sz, ch.Name, suffix))
	}
	return out, nil
}

// Простой формат образа диска: магик + uint32 число записей, затем [pathLen u32][path][flags u8][modeLen u32][mode][dataLen u32][data].
const diskMagic = "GOOSIMG1"

type diskEntry struct {
	path  string
	isDir bool
	mode  string
	data  []byte
}

func (v *VFSService) collectEntriesLocked(n *VNode, curPath string, out *[]diskEntry) {
	if curPath != "/" && !strings.HasPrefix(curPath, "/proc") {
		*out = append(*out, diskEntry{
			path:  curPath,
			isDir: n.IsDir,
			mode:  n.Mode,
			data:  append([]byte(nil), n.Data...),
		})
	}
	if !n.IsDir {
		return
	}
	keys := make([]string, 0, len(n.Children))
	for k := range n.Children {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		childPath := path.Join(curPath, k)
		if curPath == "/" {
			childPath = "/" + k
		}
		v.collectEntriesLocked(n.Children[k], childPath, out)
	}
}

func (v *VFSService) SaveImage() error {
	v.mu.RLock()
	var entries []diskEntry
	v.collectEntriesLocked(v.root, "/", &entries)
	imgPath := v.imgPath
	v.mu.RUnlock()

	var buf bytes.Buffer
	buf.WriteString(diskMagic)
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(entries)))
	for _, e := range entries {
		_ = binary.Write(&buf, binary.LittleEndian, uint32(len(e.path)))
		buf.WriteString(e.path)
		var flag byte
		if e.isDir {
			flag = 1
		}
		buf.WriteByte(flag)
		_ = binary.Write(&buf, binary.LittleEndian, uint32(len(e.mode)))
		buf.WriteString(e.mode)
		_ = binary.Write(&buf, binary.LittleEndian, uint32(len(e.data)))
		buf.Write(e.data)
	}
	return os.WriteFile(imgPath, buf.Bytes(), 0o600)
}

func (v *VFSService) loadImageLocked() error {
	raw, err := os.ReadFile(v.imgPath)
	if err != nil {
		return err
	}
	if len(raw) < len(diskMagic)+4 || string(raw[:len(diskMagic)]) != diskMagic {
		return errors.New("corrupt disk image")
	}
	off := len(diskMagic)
	count := int(binary.LittleEndian.Uint32(raw[off : off+4]))
	off += 4
	now := time.Now()
	for i := 0; i < count; i++ {
		if off+4 > len(raw) {
			return io.ErrUnexpectedEOF
		}
		pLen := int(binary.LittleEndian.Uint32(raw[off : off+4]))
		off += 4
		if off+pLen+1 > len(raw) {
			return io.ErrUnexpectedEOF
		}
		p := string(raw[off : off+pLen])
		off += pLen
		isDir := raw[off] == 1
		off++

		if off+4 > len(raw) {
			return io.ErrUnexpectedEOF
		}
		mLen := int(binary.LittleEndian.Uint32(raw[off : off+4]))
		off += 4
		if off+mLen+4 > len(raw) {
			return io.ErrUnexpectedEOF
		}
		mode := string(raw[off : off+mLen])
		off += mLen

		dLen := int(binary.LittleEndian.Uint32(raw[off : off+4]))
		off += 4
		if off+dLen > len(raw) {
			return io.ErrUnexpectedEOF
		}
		data := raw[off : off+dLen]
		off += dLen

		if isDir {
			_ = v.mkdirLocked(p, mode, now)
		} else {
			_ = v.writeFileLocked(p, data, mode, now)
		}
	}
	return nil
}

func (v *VFSService) Name() string { return "vfs" }

func (v *VFSService) Run(ctx context.Context, _ *Kernel, in <-chan Message) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case msg := <-in:
			switch msg.Action {
			case "read":
				p, _ := msg.Payload.(string)
				b, err := v.ReadFile(p)
				if err != nil {
					replyErr(msg, err)
				} else {
					replyOK(msg, b)
				}
			case "write":
				req, _ := msg.Payload.(map[string]any)
				p, _ := req["path"].(string)
				data, _ := req["data"].([]byte)
				app, _ := req["append"].(bool)
				if err := v.WriteFile(p, data, app); err != nil {
					replyErr(msg, err)
				} else {
					replyOK(msg, true)
				}
			case "mkdir":
				p, _ := msg.Payload.(string)
				if err := v.Mkdir(p); err != nil {
					replyErr(msg, err)
				} else {
					replyOK(msg, true)
				}
			case "rm":
				p, _ := msg.Payload.(string)
				if err := v.Remove(p); err != nil {
					replyErr(msg, err)
				} else {
					replyOK(msg, true)
				}
			case "ls":
				p, _ := msg.Payload.(string)
				list, err := v.ListDir(p)
				if err != nil {
					replyErr(msg, err)
				} else {
					replyOK(msg, list)
				}
			case "sync":
				if err := v.SaveImage(); err != nil {
					replyErr(msg, err)
				} else {
					replyOK(msg, true)
				}
			default:
				replyErr(msg, fmt.Errorf("vfs: unknown action %q", msg.Action))
			}
		}
	}
}

// ============================================================================
// 4. МЕНЕДЖЕР ПРОЦЕССОВ И ПЛАНИРОВЩИК (proc)
// ============================================================================

type ProcState string

const (
	StateRunning  ProcState = "RUNNING"
	StateReady    ProcState = "READY"
	StateSleeping ProcState = "SLEEPING"
	StateZombie   ProcState = "ZOMBIE"
)

const QuantumTicks = 100

type PCB struct {
	PID     int
	PPID    int
	Name    string
	TTY     string
	State   ProcState
	CPUTime time.Duration
	Ticks   uint64
	cpu     *CPU
	outBuf  *strings.Builder
}

type ProcInfo struct {
	PID     int
	PPID    int
	Name    string
	TTY     string
	State   ProcState
	CPUTime time.Duration
	Ticks   uint64
	Output  string
}

type ProcService struct {
	mu      sync.Mutex
	nextPID int
	procs   map[int]*PCB
	kernel  *Kernel
}

func NewProcService() *ProcService {
	return &ProcService{
		nextPID: 1,
		procs:   make(map[int]*PCB),
	}
}

func (p *ProcService) Spawn(ppid int, name, ttyName string, code []byte) (int, error) {
	cpu, err := NewCPU(code)
	if err != nil {
		return 0, err
	}
	p.mu.Lock()
	pid := p.nextPID
	p.nextPID++
	pcb := &PCB{
		PID:    pid,
		PPID:   ppid,
		Name:   name,
		TTY:    ttyName,
		State:  StateReady,
		cpu:    cpu,
		outBuf: &strings.Builder{},
	}
	p.procs[pid] = pcb
	k := p.kernel
	p.mu.Unlock()

	if k != nil {
		k.Publish("proc.spawn", map[string]any{"pid": pid, "name": name})
	}
	return pid, nil
}

func (p *ProcService) Kill(pid int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	pcb, ok := p.procs[pid]
	if !ok {
		return fmt.Errorf("no such process: %d", pid)
	}
	pcb.State = StateZombie
	if pcb.cpu != nil {
		pcb.cpu.Halted = true
	}
	return nil
}

func (p *ProcService) Snapshot() []ProcInfo {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]ProcInfo, 0, len(p.procs))
	for _, pcb := range p.procs {
		out = append(out, ProcInfo{
			PID:     pcb.PID,
			PPID:    pcb.PPID,
			Name:    pcb.Name,
			TTY:     pcb.TTY,
			State:   pcb.State,
			CPUTime: pcb.CPUTime,
			Ticks:   pcb.Ticks,
			Output:  pcb.outBuf.String(),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PID < out[j].PID })
	return out
}

func (p *ProcService) GetOutput(pid int) (string, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pcb, ok := p.procs[pid]
	if !ok {
		return "", false, fmt.Errorf("no such process: %d", pid)
	}
	done := pcb.State == StateZombie || (pcb.cpu != nil && pcb.cpu.Halted)
	return pcb.outBuf.String(), done, nil
}

// scheduleQuantum выполняет один квант (до QuantumTicks инструкций) для следующего READY-процесса.
func (p *ProcService) scheduleQuantum() {
	p.mu.Lock()
	var chosen *PCB
	pids := make([]int, 0, len(p.procs))
	for pid := range p.procs {
		pids = append(pids, pid)
	}
	sort.Ints(pids)
	for _, pid := range pids {
		pcb := p.procs[pid]
		if pcb.State == StateReady {
			chosen = pcb
			break
		}
	}
	if chosen == nil {
		p.mu.Unlock()
		return
	}
	chosen.State = StateRunning
	cpu := chosen.cpu
	p.mu.Unlock()

	start := time.Now()
	var ticks uint64
	var syscalls strings.Builder
	var runErr error

	for ticks < QuantumTicks && !cpu.Halted {
		out, err := cpu.Step()
		ticks++
		if out != "" {
			syscalls.WriteString(out)
		}
		if err != nil {
			runErr = err
			cpu.Halted = true
			break
		}
	}
	elapsed := time.Since(start)

	p.mu.Lock()
	chosen.Ticks += ticks
	chosen.CPUTime += elapsed
	if syscalls.Len() > 0 {
		chosen.outBuf.WriteString(syscalls.String())
	}
	if runErr != nil {
		chosen.outBuf.WriteString(fmt.Sprintf("[trap: %v]\n", runErr))
	}
	if cpu.Halted {
		chosen.State = StateZombie
	} else {
		chosen.State = StateReady
	}
	p.mu.Unlock()
}

func (p *ProcService) Name() string { return "proc" }

func (p *ProcService) Run(ctx context.Context, k *Kernel, in <-chan Message) error {
	p.mu.Lock()
	p.kernel = k
	p.mu.Unlock()

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			p.scheduleQuantum()
		case msg := <-in:
			switch msg.Action {
			case "spawn":
				req, _ := msg.Payload.(map[string]any)
				ppid, _ := req["ppid"].(int)
				name, _ := req["name"].(string)
				ttyName, _ := req["tty"].(string)
				code, _ := req["code"].([]byte)
				pid, err := p.Spawn(ppid, name, ttyName, code)
				if err != nil {
					replyErr(msg, err)
				} else {
					replyOK(msg, pid)
				}
			case "kill":
				pid, _ := msg.Payload.(int)
				if err := p.Kill(pid); err != nil {
					replyErr(msg, err)
				} else {
					replyOK(msg, true)
				}
			case "ps":
				replyOK(msg, p.Snapshot())
			case "output":
				pid, _ := msg.Payload.(int)
				txt, done, err := p.GetOutput(pid)
				if err != nil {
					replyErr(msg, err)
				} else {
					replyOK(msg, map[string]any{"output": txt, "done": done})
				}
			default:
				replyErr(msg, fmt.Errorf("proc: unknown action %q", msg.Action))
			}
		}
	}
}

// ============================================================================
// 5. ДРАЙВЕР ТЕРМИНАЛА И ВИРТУАЛЬНЫЕ КОНСОЛИ (tty)
// ============================================================================

type rawTermios struct {
	Iflag  uint32
	Oflag  uint32
	Cflag  uint32
	Lflag  uint32
	Line   byte
	Cc     [32]byte
	Ispeed uint32
	Ospeed uint32
}

type RawSession struct {
	fd   uintptr
	orig rawTermios
	ok   bool
}

const (
	tcgets  uintptr = 0x5401
	tcsetsf uintptr = 0x5404
)

func enterRawMode() *RawSession {
	rs := &RawSession{fd: os.Stdin.Fd()}
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, rs.fd, tcgets, uintptr(unsafe.Pointer(&rs.orig))); errno != 0 {
		return rs
	}
	raw := rs.orig
	const (
		BRKINT = 0x0002
		ICRNL  = 0x0100
		INPCK  = 0x0010
		ISTRIP = 0x0020
		IXON   = 0x0400
		OPOST  = 0x0001
		CS8    = 0x0030
		ECHO   = 0x0008
		ICANON = 0x0002
		IEXTEN = 0x8000
		ISIG   = 0x0001
	)
	raw.Iflag &^= BRKINT | ICRNL | INPCK | ISTRIP | IXON
	raw.Oflag &^= OPOST
	raw.Cflag |= CS8
	raw.Lflag &^= ECHO | ICANON | IEXTEN | ISIG
	raw.Cc[syscall.VMIN] = 1
	raw.Cc[syscall.VTIME] = 0

	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, rs.fd, tcsetsf, uintptr(unsafe.Pointer(&raw))); errno == 0 {
		rs.ok = true
	}
	return rs
}

func (rs *RawSession) Restore() {
	if rs != nil && rs.ok {
		_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, rs.fd, tcsetsf, uintptr(unsafe.Pointer(&rs.orig)))
		rs.ok = false
	}
}

type VConsole struct {
	Name    string
	Buf     strings.Builder
	History []string
	Cwd     string
	Env     map[string]string
}

type TTYManager struct {
	mu       sync.Mutex
	active   int
	consoles [3]*VConsole
	out      io.Writer
}

func NewTTYManager(out io.Writer) *TTYManager {
	tm := &TTYManager{out: out}
	for i := 0; i < 3; i++ {
		tm.consoles[i] = &VConsole{
			Name: fmt.Sprintf("tty%d", i+1),
			Cwd:  "/home/user",
			Env: map[string]string{
				"USER": "user",
				"PATH": "/bin",
			},
		}
	}
	return tm
}

func (t *TTYManager) Switch(idx int) string {
	if idx < 0 || idx > 2 {
		return ""
	}
	t.mu.Lock()
	t.active = idx
	name := t.consoles[idx].Name
	buf := t.consoles[idx].Buf.String()
	t.mu.Unlock()
	t.renderToHost(name, buf)
	return name
}

func (t *TTYManager) ActiveIndex() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.active
}

func (t *TTYManager) ActiveConsole() *VConsole {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.consoles[t.active]
}

func (t *TTYManager) WriteConsole(idx int, s string) {
	if idx < 0 || idx > 2 {
		return
	}
	t.mu.Lock()
	c := t.consoles[idx]
	c.Buf.WriteString(s)
	isAct := idx == t.active
	name := c.Name
	full := c.Buf.String()
	t.mu.Unlock()

	if isAct {
		t.renderToHost(name, full)
	}
}

func (t *TTYManager) ClearConsole(idx int) {
	if idx < 0 || idx > 2 {
		return
	}
	t.mu.Lock()
	c := t.consoles[idx]
	c.Buf.Reset()
	isAct := idx == t.active
	name := c.Name
	t.mu.Unlock()

	if isAct {
		t.renderToHost(name, "")
	}
}

func (t *TTYManager) renderToHost(ttyName, content string) {
	if t.out == nil {
		return
	}
	// Нормализуем \n -> \r\n для raw-терминала
	norm := strings.ReplaceAll(content, "\n", "\r\n")
	fmt.Fprintf(t.out, "\x1b[2J\x1b[H[%s | Alt+1..3: switch tty]\r\n%s", ttyName, norm)
}

// ============================================================================
// 6. ПОЛЬЗОВАТЕЛЬСКОЕ ОКРУЖЕНИЕ (userland: sh, утилиты, edit)
// ============================================================================

type ShellEnv struct {
	Kernel *Kernel
	VFS    *VFSService
	Proc   *ProcService
	TTY    *TTYManager
	TTYIdx int
	Cancel context.CancelFunc
}

func expandVars(tok string, env map[string]string) string {
	if !strings.HasPrefix(tok, "$") || len(tok) == 1 {
		return tok
	}
	key := tok[1:]
	if v, ok := env[key]; ok {
		return v
	}
	return ""
}

func resolvePath(cwd, target string) string {
	if target == "" {
		return cwd
	}
	if strings.HasPrefix(target, "/") {
		return path.Clean(target)
	}
	return path.Clean(path.Join(cwd, target))
}

func splitPipeline(line string) []string {
	parts := strings.Split(line, "|")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func parseRedir(fields []string) (args []string, outFile string, appendMode bool) {
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		if f == ">>" && i+1 < len(fields) {
			outFile = fields[i+1]
			appendMode = true
			i++
		} else if f == ">" && i+1 < len(fields) {
			outFile = fields[i+1]
			appendMode = false
			i++
		} else if strings.HasPrefix(f, ">>") && len(f) > 2 {
			outFile = f[2:]
			appendMode = true
		} else if strings.HasPrefix(f, ">") && len(f) > 1 {
			outFile = f[1:]
			appendMode = false
		} else {
			args = append(args, f)
		}
	}
	return args, outFile, appendMode
}

func (s *ShellEnv) execStage(ctx context.Context, rawCmd string, stdinData string, vc *VConsole) (string, error) {
	rawFields := strings.Fields(rawCmd)
	if len(rawFields) == 0 {
		return stdinData, nil
	}
	args, redirPath, appendMode := parseRedir(rawFields)
	if len(args) == 0 {
		return "", nil
	}
	for i := range args {
		args[i] = expandVars(args[i], vc.Env)
	}

	cmd := args[0]
	var stdout strings.Builder

	switch cmd {
	case "help":
		stdout.WriteString("Commands: help ls cd pwd mkdir cat echo rm cp ps kill asm run top sync edit shutdown\n")
		stdout.WriteString("Features: pipes (|), redirect (> >>), background (&), Alt+1..3 virtual consoles\n")
	case "pwd":
		stdout.WriteString(vc.Cwd + "\n")
	case "cd":
		target := "/home/user"
		if len(args) > 1 {
			target = resolvePath(vc.Cwd, args[1])
		}
		if _, err := s.VFS.ListDir(target); err != nil {
			return "", err
		}
		vc.Cwd = target
	case "ls":
		target := vc.Cwd
		if len(args) > 1 {
			target = resolvePath(vc.Cwd, args[1])
		}
		items, err := s.VFS.ListDir(target)
		if err != nil {
			return "", err
		}
		for _, it := range items {
			stdout.WriteString(it + "\n")
		}
	case "mkdir":
		if len(args) < 2 {
			return "", errors.New("mkdir: missing operand")
		}
		if err := s.VFS.Mkdir(resolvePath(vc.Cwd, args[1])); err != nil {
			return "", err
		}
	case "cat":
		if len(args) < 2 {
			stdout.WriteString(stdinData)
			break
		}
		b, err := s.VFS.ReadFile(resolvePath(vc.Cwd, args[1]))
		if err != nil {
			return "", err
		}
		stdout.Write(b)
	case "echo":
		if len(args) > 1 {
			stdout.WriteString(strings.Join(args[1:], " ") + "\n")
		} else if stdinData != "" {
			stdout.WriteString(stdinData)
		} else {
			stdout.WriteString("\n")
		}
	case "rm":
		if len(args) < 2 {
			return "", errors.New("rm: missing operand")
		}
		if err := s.VFS.Remove(resolvePath(vc.Cwd, args[1])); err != nil {
			return "", err
		}
	case "cp":
		if len(args) < 3 {
			return "", errors.New("cp: usage cp <src> <dst>")
		}
		src := resolvePath(vc.Cwd, args[1])
		dst := resolvePath(vc.Cwd, args[2])
		data, err := s.VFS.ReadFile(src)
		if err != nil {
			return "", err
		}
		if err := s.VFS.WriteFile(dst, data, false); err != nil {
			return "", err
		}
	case "ps":
		snaps := s.Proc.Snapshot()
		stdout.WriteString("PID  PPID TTY   STATE    TICKS  CPU       NAME\n")
		for _, pr := range snaps {
			stdout.WriteString(fmt.Sprintf("%-4d %-4d %-5s %-8s %-6d %-9s %s\n",
				pr.PID, pr.PPID, pr.TTY, pr.State, pr.Ticks, pr.CPUTime.Round(time.Microsecond), pr.Name))
		}
	case "kill":
		if len(args) < 2 {
			return "", errors.New("kill: usage kill <pid>")
		}
		pid, err := strconv.Atoi(args[1])
		if err != nil {
			return "", err
		}
		if err := s.Proc.Kill(pid); err != nil {
			return "", err
		}
		stdout.WriteString(fmt.Sprintf("killed pid %d\n", pid))
	case "asm":
		if len(args) < 2 {
			return "", errors.New("asm: usage asm <file.asm> [out.bin]")
		}
		inPath := resolvePath(vc.Cwd, args[1])
		outPath := strings.TrimSuffix(inPath, ".asm") + ".bin"
		if len(args) > 2 {
			outPath = resolvePath(vc.Cwd, args[2])
		}
		srcBytes, err := s.VFS.ReadFile(inPath)
		if err != nil {
			return "", err
		}
		bin, err := Assemble(string(srcBytes))
		if err != nil {
			return "", err
		}
		if err := s.VFS.WriteFile(outPath, bin, false); err != nil {
			return "", err
		}
		stdout.WriteString(fmt.Sprintf("assembled %s -> %s (%d bytes)\n", inPath, outPath, len(bin)))
	case "run":
		if len(args) < 2 {
			return "", errors.New("run: usage run <prog.bin>")
		}
		binPath := resolvePath(vc.Cwd, args[1])
		rawBin, err := s.VFS.ReadFile(binPath)
		if err != nil {
			return "", err
		}
		code, err := DecodeBinary(rawBin)
		if err != nil {
			return "", err
		}
		pid, err := s.Proc.Spawn(1, path.Base(binPath), vc.Name, code)
		if err != nil {
			return "", err
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			outTxt, done, _ := s.Proc.GetOutput(pid)
			if done {
				stdout.WriteString(fmt.Sprintf("[pid %d exited]\n%s", pid, outTxt))
				break
			}
			select {
			case <-ctx.Done():
				return stdout.String(), ctx.Err()
			case <-time.After(15 * time.Millisecond):
			}
		}
	case "top":
		snaps := s.Proc.Snapshot()
		stdout.WriteString(fmt.Sprintf("=== GoOS TOP | procs=%d | goroutines=%d ===\n", len(snaps), 10+len(snaps)))
		for _, pr := range snaps {
			stdout.WriteString(fmt.Sprintf("PID=%d PPID=%d %s [%s] ticks=%d\n", pr.PID, pr.PPID, pr.Name, pr.State, pr.Ticks))
		}
	case "sync":
		if err := s.VFS.SaveImage(); err != nil {
			return "", err
		}
		stdout.WriteString("disk image synced\n")
	case "shutdown":
		_ = s.VFS.SaveImage()
		stdout.WriteString("shutting down GoOS...\n")
		if s.Cancel != nil {
			s.Cancel()
		}
	default:
		return "", fmt.Errorf("%s: command not found", cmd)
	}

	res := stdout.String()
	if redirPath != "" {
		fullRedir := resolvePath(vc.Cwd, redirPath)
		if err := s.VFS.WriteFile(fullRedir, []byte(res), appendMode); err != nil {
			return "", err
		}
		return "", nil
	}
	return res, nil
}

func (s *ShellEnv) EvalLine(ctx context.Context, line string) string {
	line = strings.TrimSpace(line)
	if line == "" {
		return ""
	}
	vc := s.TTY.consoles[s.TTYIdx]
	s.TTY.mu.Lock()
	vc.History = append(vc.History, line)
	s.TTY.mu.Unlock()

	bg := false
	if strings.HasSuffix(line, "&") {
		bg = true
		line = strings.TrimSpace(strings.TrimSuffix(line, "&"))
	}
	stages := splitPipeline(line)
	if len(stages) == 0 {
		return ""
	}

	// Фоновый запуск для `run <bin> &` или любой команды в фоне
	if bg {
		if fields := strings.Fields(stages[0]); len(fields) >= 2 && fields[0] == "run" {
			binPath := resolvePath(vc.Cwd, expandVars(fields[1], vc.Env))
			if rawBin, err := s.VFS.ReadFile(binPath); err == nil {
				if code, err := DecodeBinary(rawBin); err == nil {
					if pid, err := s.Proc.Spawn(1, path.Base(binPath)+"&", vc.Name, code); err == nil {
						return fmt.Sprintf("[bg] started pid %d\n", pid)
					}
				}
			}
		}
		go func(cmdLine string) {
			_, _ = s.EvalLineSync(ctx, cmdLine)
		}(line)
		return "[bg] started\n"
	}

	out, err := s.EvalLineSync(ctx, line)
	if err != nil {
		return fmt.Sprintf("error: %v\n", err)
	}
	return out
}

func (s *ShellEnv) EvalLineSync(ctx context.Context, line string) (string, error) {
	vc := s.TTY.consoles[s.TTYIdx]
	stages := splitPipeline(line)
	var pipeData string
	for _, st := range stages {
		var err error
		pipeData, err = s.execStage(ctx, st, pipeData, vc)
		if err != nil {
			return "", err
		}
	}
	return pipeData, nil
}

// runMiniEditor — простой полноэкранный текстовый редактор в VFS (строка за строкой, :w и :q).
func (s *ShellEnv) runMiniEditor(filePath string, reader *bufio.Reader) {
	vc := s.TTY.consoles[s.TTYIdx]
	fullPath := resolvePath(vc.Cwd, filePath)
	curBytes, _ := s.VFS.ReadFile(fullPath)
	lines := strings.Split(string(curBytes), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}

	s.TTY.ClearConsole(s.TTYIdx)
	s.TTY.WriteConsole(s.TTYIdx, fmt.Sprintf("--- EDIT %s (:w save, :q quit, :wq save&quit) ---\n", fullPath))
	for i, l := range lines {
		s.TTY.WriteConsole(s.TTYIdx, fmt.Sprintf("%2d| %s\n", i+1, l))
	}

	for {
		s.TTY.WriteConsole(s.TTYIdx, "edit> ")
		raw, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		cmdLine := strings.TrimRight(raw, "\r\n")
		switch cmdLine {
		case ":q":
			s.TTY.WriteConsole(s.TTYIdx, "exit editor\n")
			return
		case ":w":
			_ = s.VFS.WriteFile(fullPath, []byte(strings.Join(lines, "\n")+"\n"), false)
			s.TTY.WriteConsole(s.TTYIdx, "saved\n")
		case ":wq":
			_ = s.VFS.WriteFile(fullPath, []byte(strings.Join(lines, "\n")+"\n"), false)
			s.TTY.WriteConsole(s.TTYIdx, "saved & exit\n")
			return
		default:
			lines = append(lines, cmdLine)
			s.TTY.WriteConsole(s.TTYIdx, fmt.Sprintf("  +%d: %s\n", len(lines), cmdLine))
		}
	}
}

func runInteractiveLoop(ctx context.Context, sh *ShellEnv, reader *bufio.Reader) {
	for {
		if ctx.Err() != nil {
			return
		}
		idx := sh.TTY.ActiveIndex()
		vc := sh.TTY.consoles[idx]
		sh.TTYIdx = idx
		sh.TTY.WriteConsole(idx, fmt.Sprintf("%s@goos:%s$ ", vc.Env["USER"], vc.Cwd))

		b, err := reader.ReadByte()
		if err != nil {
			return
		}
		// Поддержка Alt+1 / Alt+2 / Alt+3 (ESC + '1'/'2'/'3')
		if b == 0x1b {
			nxt, err2 := reader.ReadByte()
			if err2 == nil && nxt >= '1' && nxt <= '3' {
				newIdx := int(nxt - '1')
				sh.TTY.Switch(newIdx)
				continue
			}
		}

		var lineBuf strings.Builder
		if b != '\r' && b != '\n' {
			lineBuf.WriteByte(b)
			if b >= 32 && b < 127 {
				sh.TTY.WriteConsole(idx, string(b))
			}
		}
		for b != '\r' && b != '\n' {
			ch, err := reader.ReadByte()
			if err != nil {
				return
			}
			if ch == '\r' || ch == '\n' {
				sh.TTY.WriteConsole(idx, "\n")
				break
			}
			if ch == 0x7f || ch == 0x08 { // Backspace
				if lineBuf.Len() > 0 {
					sStr := lineBuf.String()
					lineBuf.Reset()
					lineBuf.WriteString(sStr[:len(sStr)-1])
					sh.TTY.WriteConsole(idx, "\b \b")
				}
				continue
			}
			if ch >= 32 && ch < 127 {
				lineBuf.WriteByte(ch)
				sh.TTY.WriteConsole(idx, string(ch))
			}
		}

		cmd := strings.TrimSpace(lineBuf.String())
		if cmd == "" {
			continue
		}
		if strings.HasPrefix(cmd, "edit ") {
			target := strings.TrimSpace(strings.TrimPrefix(cmd, "edit "))
			sh.runMiniEditor(target, reader)
			continue
		}
		out := sh.EvalLine(ctx, cmd)
		if out != "" {
			sh.TTY.WriteConsole(sh.TTY.ActiveIndex(), out)
		}
	}
}

var bootTime = time.Now()

func main() {
	bootTime = time.Now()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	raw := enterRawMode()
	defer raw.Restore()

	k := NewKernel()
	vfs := NewVFSService("disk.img")
	proc := NewProcService()
	vfs.SetProcService(proc)
	tty := NewTTYManager(os.Stdout)

	k.Register(ctx, vfs)
	k.Register(ctx, proc)

	// Стартовый фоновый демон-счётчик
	if bin, err := Assemble("MOV R0, 42\nSYSCALL 1\nHLT\n"); err == nil {
		if dec, err := DecodeBinary(bin); err == nil {
			_, _ = proc.Spawn(0, "initd", "tty1", dec)
		}
	}

	sh := &ShellEnv{
		Kernel: k,
		VFS:    vfs,
		Proc:   proc,
		TTY:    tty,
		Cancel: stop,
	}

	tty.Switch(0)
	if motd, err := vfs.ReadFile("/etc/motd"); err == nil {
		tty.WriteConsole(0, string(motd))
	}

	runInteractiveLoop(ctx, sh, bufio.NewReader(os.Stdin))
	_ = vfs.SaveImage()
	raw.Restore()
	k.Wait()
}