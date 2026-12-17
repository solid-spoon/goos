package proc

import (
	"encoding/binary"
	"strings"
	"testing"
	"time"

	"github.com/solid-spoon/goos/internal/vm"
)

// hltCode returns a minimal VM program that exits immediately with HLT.
var hltCode = []byte{vm.OpHLT}

// loopCode returns an infinite JMP 0 loop for kill tests.
var loopCode = append([]byte{vm.OpJMP}, 0, 0, 0, 0)

func TestSpawnSnapshotStates(t *testing.T) {
	p := NewProcService()
	pid, err := p.Spawn(0, "hlt", "tty1", hltCode)
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if pid != 1 {
		t.Fatalf("first PID should be 1, got %d", pid)
	}
	snaps := p.Snapshot()
	if len(snaps) != 1 {
		t.Fatalf("want 1 proc, got %d", len(snaps))
	}
	if snaps[0].PID != 1 || snaps[0].State != StateReady || snaps[0].Exit != -1 {
		t.Fatalf("bad snapshot: %+v", snaps[0])
	}
	if p.ProcCount() != 1 {
		t.Fatalf("ProcCount want 1, got %d", p.ProcCount())
	}
}

func TestSpawnBadCodeRejected(t *testing.T) {
	p := NewProcService()
	if _, err := p.Spawn(0, "big", "tty1", make([]byte, vm.RAMSize)); err == nil {
		t.Fatal("Spawn with oversized code should fail")
	}
	if p.ProcCount() != 0 {
		t.Fatalf("table should stay empty, got %d", p.ProcCount())
	}
}

func TestKillSetsZombieExitKill(t *testing.T) {
	p := NewProcService()
	pid, _ := p.Spawn(0, "loop", "tty1", loopCode)

	if err := p.Kill(pid); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	code, err := p.ExitCode(pid)
	if err != nil || code != ExitKill {
		t.Fatalf("ExitCode after kill want %d, got %d err=%v", ExitKill, code, err)
	}
	// Read process output and completion state through GetOutput.
	_, done, err := p.GetOutput(pid)
	if err != nil || !done {
		t.Fatalf("GetOutput done want true, got %v err=%v", done, err)
	}
	// Killing an already-exited process returns an error.
	if err := p.Kill(pid); err == nil {
		t.Fatal("second Kill should fail")
	}
}

func TestReapReturnsExitCodeAndRemoves(t *testing.T) {
	p := NewProcService()
	pid, _ := p.Spawn(0, "loop", "tty1", loopCode)
	_ = p.Kill(pid)

	code, err := p.Reap(pid)
	if err != nil || code != ExitKill {
		t.Fatalf("Reap want exit=%d, got %d err=%v", ExitKill, code, err)
	}
	if p.ProcCount() != 0 {
		t.Fatalf("table should be empty after reap, got %d", p.ProcCount())
	}
	if _, err := p.Reap(pid); err == nil {
		t.Fatal("reap unknown PID should error")
	}
}

func TestReapNonExitedErrors(t *testing.T) {
	p := NewProcService()
	pid, _ := p.Spawn(0, "loop", "tty1", loopCode)
	if _, err := p.Reap(pid); err == nil {
		t.Fatal("Reap of running process should error")
	}
}

func TestExitCodeRunningIsMinusOne(t *testing.T) {
	p := NewProcService()
	pid, _ := p.Spawn(0, "loop", "tty1", loopCode)
	code, err := p.ExitCode(pid)
	if err != nil || code != -1 {
		t.Fatalf("ExitCode of running process want -1, got %d err=%v", code, err)
	}
}

func TestMaxProcsBound(t *testing.T) {
	p := NewProcService()
	for i := 0; i < MaxProcs; i++ {
		if _, err := p.Spawn(0, "hlt", "tty1", hltCode); err != nil {
			t.Fatalf("spawn %d: %v", i, err)
		}
	}
	if _, err := p.Spawn(0, "extra", "tty1", hltCode); err == nil {
		t.Fatalf("spawn #%d should fail (table full)", MaxProcs+1)
	}
}

func TestReapAll(t *testing.T) {
	p := NewProcService()
	for i := 0; i < 5; i++ {
		pid, _ := p.Spawn(0, "loop", "tty1", loopCode)
		_ = p.Kill(pid)
	}
	n := p.ReapAll()
	if n != 5 {
		t.Fatalf("ReapAll want 5, got %d", n)
	}
	if p.ProcCount() != 0 {
		t.Fatalf("table should be empty, got %d", p.ProcCount())
	}
}

func TestReapStaleGraceZero(t *testing.T) {
	p := NewProcService()
	pid, _ := p.Spawn(0, "loop", "tty1", loopCode)
	_ = p.Kill(pid)
	// The zombie just exited; with zero grace, it is immediately eligible for reaping.
	n := p.ReapStale(0)
	if n != 1 {
		t.Fatalf("ReapStale(0) want 1, got %d", n)
	}
	if p.ProcCount() != 0 {
		t.Fatalf("table should be empty, got %d", p.ProcCount())
	}
}

func TestSchedulerRoundRobin(t *testing.T) {
	p := NewProcService()
	pid1, _ := p.Spawn(0, "loop1", "tty1", loopCode)
	pid2, _ := p.Spawn(0, "loop2", "tty1", loopCode)

	p.scheduleQuantum()
	p.scheduleQuantum()
	p.scheduleQuantum()

	ticks := map[int]uint64{}
	for _, s := range p.Snapshot() {
		ticks[s.PID] = s.Ticks
	}
	if ticks[pid1] != 2*QuantumTicks || ticks[pid2] != QuantumTicks {
		t.Fatalf("round-robin ticks want pid1=%d pid2=%d, got %v",
			2*QuantumTicks, QuantumTicks, ticks)
	}
}

func TestOutputBufferIsBounded(t *testing.T) {
	p := NewProcService()
	// loop: MOV R0, 65; SYSCALL 2 (putc); JMP loop
	var code []byte
	code = append(code, vm.OpMOVImm)
	code = binary.LittleEndian.AppendUint32(code, 0)
	code = binary.LittleEndian.AppendUint32(code, 65)
	code = append(code, vm.OpSYSCALL)
	code = binary.LittleEndian.AppendUint32(code, 2)
	code = append(code, vm.OpJMP)
	code = binary.LittleEndian.AppendUint32(code, 9)

	pid, err := p.Spawn(0, "spammer", "tty1", code)
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	// Each iteration emits one byte every two instructions; enough quanta to exceed the cap.
	for i := 0; i < 1500; i++ {
		p.scheduleQuantum()
	}
	out, done, err := p.GetOutput(pid)
	if err != nil {
		t.Fatalf("GetOutput: %v", err)
	}
	if done {
		t.Fatal("spammer loop should still be running")
	}
	if !strings.HasSuffix(out, outputTruncatedNotice) {
		t.Fatalf("output should end with truncation notice, got suffix %q", out[len(out)-32:])
	}
	body := strings.TrimSuffix(out, outputTruncatedNotice)
	if len(body) != MaxOutputBytes {
		t.Fatalf("bounded output want %d bytes, got %d", MaxOutputBytes, len(body))
	}
	if strings.Trim(body, "A") != "" {
		t.Fatal("bounded output should contain only emitted bytes")
	}
}

func TestProcessExitCodeSyscall(t *testing.T) {
	p := NewProcService()
	var code []byte
	code = append(code, vm.OpMOVImm)
	code = binary.LittleEndian.AppendUint32(code, 0)
	code = binary.LittleEndian.AppendUint32(code, 7)
	code = append(code, vm.OpSYSCALL)
	code = binary.LittleEndian.AppendUint32(code, 3)
	code = append(code, vm.OpHLT)

	pid, err := p.Spawn(0, "exiter", "tty1", code)
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	p.scheduleQuantum()
	got, err := p.ExitCode(pid)
	if err != nil || got != 7 {
		t.Fatalf("exit code want 7, got %d err=%v", got, err)
	}
	if _, done, err := p.GetOutput(pid); err != nil || !done {
		t.Fatalf("process should be done, done=%v err=%v", done, err)
	}
}

func TestYieldEndsQuantumAndRotates(t *testing.T) {
	p := NewProcService()
	var yielder []byte
	yielder = append(yielder, vm.OpMOVImm)
	yielder = binary.LittleEndian.AppendUint32(yielder, 0)
	yielder = binary.LittleEndian.AppendUint32(yielder, 1)
	yielder = append(yielder, vm.OpSYSCALL)
	yielder = binary.LittleEndian.AppendUint32(yielder, 5)
	yielder = append(yielder, vm.OpJMP)
	yielder = binary.LittleEndian.AppendUint32(yielder, 0)

	pid1, _ := p.Spawn(0, "yielder", "tty1", yielder)
	pid2, _ := p.Spawn(0, "looper", "tty1", loopCode)

	p.scheduleQuantum()
	ticks := map[int]uint64{}
	for _, s := range p.Snapshot() {
		ticks[s.PID] = s.Ticks
	}
	if ticks[pid1] != 2 {
		t.Fatalf("yield should end the quantum after 2 ticks, got %d", ticks[pid1])
	}

	p.scheduleQuantum()
	ticks = map[int]uint64{}
	for _, s := range p.Snapshot() {
		ticks[s.PID] = s.Ticks
	}
	if ticks[pid2] != QuantumTicks {
		t.Fatalf("next quantum should go to pid2, got ticks=%d", ticks[pid2])
	}
}

func TestReapStaleKeepsFreshZombie(t *testing.T) {
	p := NewProcService()
	pid, _ := p.Spawn(0, "loop", "tty1", loopCode)
	_ = p.Kill(pid)
	// A long grace period keeps a recent zombie in the table.
	if n := p.ReapStale(time.Hour); n != 0 {
		t.Fatalf("ReapStale(1h) want 0, got %d", n)
	}
	if p.ProcCount() != 1 {
		t.Fatalf("zombie should remain, got %d", p.ProcCount())
	}
}
