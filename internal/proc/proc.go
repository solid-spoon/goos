// Package proc manages GoOS processes and scheduling: the PCB table,
// round-robin scheduling, process reaping, and exit codes.
package proc

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/solid-spoon/goos/internal/kernel"
	"github.com/solid-spoon/goos/internal/vm"
)

// ProcState is a process state.
type ProcState string

const (
	StateRunning ProcState = "RUNNING"
	StateReady   ProcState = "READY"
	StateZombie  ProcState = "ZOMBIE"
)

// QuantumTicks is the scheduler quantum in VM instructions.
const QuantumTicks = 100

// MaxProcs is the process table limit, including zombies.
const MaxProcs = 256

// MaxOutputBytes caps the per-process output buffer so a runaway program
// cannot exhaust host memory.
const MaxOutputBytes = 64 * 1024

// outputTruncatedNotice is appended once when a process exceeds MaxOutputBytes.
const outputTruncatedNotice = "\n[output truncated]\n"

// ZombieGrace is how long an exited process remains available for its parent to
// collect its output and exit code before the cleanup worker reaps it.
const ZombieGrace = 2 * time.Second

// Process exit codes.
const (
	ExitOK   = 0
	ExitTrap = 1
	ExitKill = 2
)

// PCB is a process control block.
type PCB struct {
	PID          int
	PPID         int
	Name         string
	TTY          string
	State        ProcState
	CPUTime      time.Duration
	Ticks        uint64
	Exit         int       // exit code; -1 while the process is running
	ExitedAt     time.Time // time the process entered the ZOMBIE state
	cpu          *vm.CPU
	outBuf       *strings.Builder
	outTruncated bool
}

// ProcInfo is a process snapshot for ps and top.
type ProcInfo struct {
	PID     int
	PPID    int
	Name    string
	TTY     string
	State   ProcState
	CPUTime time.Duration
	Ticks   uint64
	Output  string
	Exit    int
}

// ProcService contains the process table and scheduler.
type ProcService struct {
	mu             sync.Mutex
	nextPID        int
	scheduleCursor int // last PID scheduled; next READY PID above it runs next
	procs          map[int]*PCB
	kernel         *kernel.Kernel
}

// appendOutput appends to the bounded output buffer. The caller must hold p.mu.
func (pcb *PCB) appendOutput(s string) {
	if s == "" || pcb.outTruncated {
		return
	}
	room := MaxOutputBytes - pcb.outBuf.Len()
	if room <= 0 {
		pcb.outTruncated = true
		return
	}
	if len(s) > room {
		s = s[:room]
		pcb.outTruncated = true
	}
	pcb.outBuf.WriteString(s)
}

// outputString returns the buffered output plus a notice when it was capped.
// The caller must hold p.mu.
func (pcb *PCB) outputString() string {
	s := pcb.outBuf.String()
	if pcb.outTruncated {
		s += outputTruncatedNotice
	}
	return s
}

// NewProcService creates an empty process manager.
func NewProcService() *ProcService {
	return &ProcService{
		nextPID: 1,
		procs:   make(map[int]*PCB),
	}
}

// ProcCount returns the number of entries in the process table for /proc/meminfo.
func (p *ProcService) ProcCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.procs)
}

// Spawn creates a process from machine code.
func (p *ProcService) Spawn(ppid int, name, ttyName string, code []byte) (int, error) {
	cpu, err := vm.NewCPU(code)
	if err != nil {
		return 0, err
	}
	p.mu.Lock()
	if len(p.procs) >= MaxProcs {
		p.mu.Unlock()
		return 0, fmt.Errorf("proc table full (%d)", MaxProcs)
	}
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
		Exit:   -1,
	}
	p.procs[pid] = pcb
	p.mu.Unlock()

	if p.kernel != nil {
		p.kernel.Publish(kernel.TopicProcSpawn, map[string]any{"pid": pid, "name": name})
	}
	return pid, nil
}

// Kill terminates a process with ExitKill and moves it to ZOMBIE until it is reaped.
// It does not touch the PCB's CPU: the scheduler checks the zombie state after a
// quantum and discards its results, so killing never races with VM execution.
func (p *ProcService) Kill(pid int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	pcb, ok := p.procs[pid]
	if !ok {
		return fmt.Errorf("no such process: %d", pid)
	}
	if pcb.State == StateZombie {
		return fmt.Errorf("process %d already exited", pid)
	}
	pcb.State = StateZombie
	pcb.Exit = ExitKill
	pcb.ExitedAt = time.Now()
	return nil
}

// Snapshot returns a copy of the process table sorted by PID.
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
			Output:  pcb.outputString(),
			Exit:    pcb.Exit,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PID < out[j].PID })
	return out
}

// GetOutput returns process output and whether the process has exited.
func (p *ProcService) GetOutput(pid int) (string, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pcb, ok := p.procs[pid]
	if !ok {
		return "", false, fmt.Errorf("no such process: %d", pid)
	}
	return pcb.outputString(), pcb.State == StateZombie, nil
}

// ExitCode returns the exit code, or -1 while the process is running.
func (p *ProcService) ExitCode(pid int) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pcb, ok := p.procs[pid]
	if !ok {
		return -1, fmt.Errorf("no such process: %d", pid)
	}
	if pcb.State != StateZombie {
		return -1, nil
	}
	return pcb.Exit, nil
}

// Reap removes an exited (ZOMBIE) process from the table, like wait,
// and returns its exit code.
func (p *ProcService) Reap(pid int) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pcb, ok := p.procs[pid]
	if !ok {
		return -1, fmt.Errorf("no such process: %d", pid)
	}
	if pcb.State != StateZombie {
		return -1, fmt.Errorf("process %d not exited yet", pid)
	}
	code := pcb.Exit
	delete(p.procs, pid)
	return code, nil
}

// ReapAll immediately removes all zombies; used by the `reap` command and tests.
func (p *ProcService) ReapAll() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for pid, pcb := range p.procs {
		if pcb.State == StateZombie {
			delete(p.procs, pid)
			n++
		}
	}
	return n
}

// ReapStale removes zombies that have exceeded the grace period.
func (p *ProcService) ReapStale(grace time.Duration) int {
	cutoff := time.Now().Add(-grace)
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for pid, pcb := range p.procs {
		if pcb.State == StateZombie && !pcb.ExitedAt.After(cutoff) {
			delete(p.procs, pid)
			n++
		}
	}
	return n
}

// pickNextReadyLocked returns the next READY process in round-robin PID order
// starting after scheduleCursor, wrapping around to the lowest READY PID.
// The caller must hold p.mu.
func (p *ProcService) pickNextReadyLocked() *PCB {
	pids := make([]int, 0, len(p.procs))
	for pid := range p.procs {
		pids = append(pids, pid)
	}
	sort.Ints(pids)
	var first *PCB
	for _, pid := range pids {
		pcb := p.procs[pid]
		if pcb.State != StateReady {
			continue
		}
		if first == nil {
			first = pcb
		}
		if pid > p.scheduleCursor {
			p.scheduleCursor = pid
			return pcb
		}
	}
	if first != nil {
		p.scheduleCursor = first.PID
	}
	return first
}

// scheduleQuantum executes one quantum (up to QuantumTicks instructions)
// for the next READY process, rotating round-robin by PID.
// Processes that halt or trap become ZOMBIEs with an exit code.
func (p *ProcService) scheduleQuantum() {
	p.mu.Lock()
	chosen := p.pickNextReadyLocked()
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

	cpu.Yielded = false
	for ticks < QuantumTicks && !cpu.Halted && !cpu.Yielded {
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
	if chosen.State == StateZombie {
		// Killed while the quantum was running; keep Kill's state and discard output.
		p.mu.Unlock()
		return
	}
	chosen.Ticks += ticks
	chosen.CPUTime += elapsed
	if syscalls.Len() > 0 {
		chosen.appendOutput(syscalls.String())
	}
	if cpu.Halted {
		switch {
		case runErr != nil:
			chosen.appendOutput(fmt.Sprintf("[trap: %v]\n", runErr))
			chosen.Exit = ExitTrap
		case cpu.HasExitCode:
			chosen.Exit = cpu.ExitCode
		default:
			chosen.Exit = ExitOK
		}
		chosen.State = StateZombie
		chosen.ExitedAt = time.Now()
	} else {
		chosen.State = StateReady
	}
	exited := cpu.Halted
	exitCode := chosen.Exit
	p.mu.Unlock()

	if exited && p.kernel != nil {
		p.kernel.Publish(kernel.TopicProcExit, map[string]any{
			"pid": chosen.PID, "name": chosen.Name, "exit": exitCode,
		})
	}
}

// Name implements kernel.Module.
func (p *ProcService) Name() string { return "proc" }

// SetKernel attaches the kernel for event publishing; called by Register.
func (p *ProcService) SetKernel(k *kernel.Kernel) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.kernel = k
}

// Run processes proc-module messages alongside a 10 ms scheduler tick.
// It handles spawn/kill/ps/output/exit/reap actions and deliberately has no
// blocking wait actions; callers poll for completion instead,
// so the module loop and scheduler continue to make progress.
func (p *ProcService) Run(ctx context.Context, k *kernel.Kernel, in <-chan kernel.Message) error {
	p.SetKernel(k)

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
					kernel.ReplyErr(msg, err)
				} else {
					kernel.ReplyOK(msg, pid)
				}
			case "kill":
				pid, _ := msg.Payload.(int)
				if err := p.Kill(pid); err != nil {
					kernel.ReplyErr(msg, err)
				} else {
					kernel.ReplyOK(msg, true)
				}
			case "ps":
				kernel.ReplyOK(msg, p.Snapshot())
			case "output":
				pid, _ := msg.Payload.(int)
				txt, done, err := p.GetOutput(pid)
				if err != nil {
					kernel.ReplyErr(msg, err)
				} else {
					kernel.ReplyOK(msg, map[string]any{"output": txt, "done": done})
				}
			case "exit":
				pid, _ := msg.Payload.(int)
				code, err := p.ExitCode(pid)
				if err != nil {
					kernel.ReplyErr(msg, err)
				} else {
					kernel.ReplyOK(msg, code)
				}
			case "reap":
				pid, _ := msg.Payload.(int)
				code, err := p.Reap(pid)
				if err != nil {
					kernel.ReplyErr(msg, err)
				} else {
					kernel.ReplyOK(msg, code)
				}
			case "reapall":
				kernel.ReplyOK(msg, p.ReapAll())
			default:
				kernel.ReplyErr(msg, fmt.Errorf("proc: unknown action %q", msg.Action))
			}
		}
	}
}
