// Package proc — менеджер процессов и планировщик GoOS: таблица PCB,
// квантовая Round-Robin планировка, reap завершённых процессов, коды возврата.
package proc

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"goos/internal/kernel"
	"goos/internal/vm"
)

// ProcState — состояние процесса.
type ProcState string

const (
	StateRunning ProcState = "RUNNING"
	StateReady   ProcState = "READY"
	StateZombie  ProcState = "ZOMBIE"
)

// QuantumTicks — длина кванта планировщика в инструкциях VM.
const QuantumTicks = 100

// MaxProcs — лимит записей в таблице процессов (включая зомби).
const MaxProcs = 256

// ZombieGrace — как долго зомби хранится после выхода (чтобы родитель успел
// прочитать вывод и код), прежде чем демон GC его reap'ит.
const ZombieGrace = 2 * time.Second

// Коды возврата процессов.
const (
	ExitOK   = 0
	ExitTrap = 1
	ExitKill = 2
)

// PCB — блок управления процессом.
type PCB struct {
	PID      int
	PPID     int
	Name     string
	TTY      string
	State    ProcState
	CPUTime  time.Duration
	Ticks    uint64
	Exit     int       // код возврата; -1 — ещё не завершён
	ExitedAt time.Time // момент перехода в ZOMBIE (для grace-reap)
	cpu      *vm.CPU
	outBuf   *strings.Builder
}

// ProcInfo — снимок процесса для ps/top.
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

// ProcService — таблица процессов + планировщик.
type ProcService struct {
	mu      sync.Mutex
	nextPID int
	procs   map[int]*PCB
	kernel  *kernel.Kernel
}

// NewProcService создаёт пустой менеджер процессов.
func NewProcService() *ProcService {
	return &ProcService{
		nextPID: 1,
		procs:   make(map[int]*PCB),
	}
}

// ProcCount — число процессов в таблице (для /proc/meminfo).
func (p *ProcService) ProcCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.procs)
}

// Spawn создаёт процесс из машинного кода.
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

// Kill завершает процесс (KILL): код ExitKill, переход в ZOMBIE (reap позже).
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
	if pcb.cpu != nil {
		pcb.cpu.Halted = true
	}
	return nil
}

// Snapshot — копия таблицы процессов, отсортированная по PID.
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
			Exit:    pcb.Exit,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PID < out[j].PID })
	return out
}

// GetOutput возвращает вывод процесса и признак завершения (ZOMBIE).
func (p *ProcService) GetOutput(pid int) (string, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pcb, ok := p.procs[pid]
	if !ok {
		return "", false, fmt.Errorf("no such process: %d", pid)
	}
	return pcb.outBuf.String(), pcb.State == StateZombie, nil
}

// ExitCode возвращает код завершения (-1, если процесс ещё работает).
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

// Reap удаляет завершённый (ZOMBIE) процесс из таблицы (аналог wait),
// возвращает код возврата процесса.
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

// ReapAll немедленно удаляет все зомби (команда `reap`, тесты).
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

// ReapStale удаляет зомби, пролежавшие дольше grace (GC-демон).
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

// scheduleQuantum выполняет один квант (до QuantumTicks инструкций)
// для следующего READY-процесса (Round-Robin по возрастанию PID).
// Завершённые процессы (HLT/trap) переходят в ZOMBIE с кодом возврата.
func (p *ProcService) scheduleQuantum() {
	p.mu.Lock()
	var chosen *PCB
	pids := make([]int, 0, len(p.procs))
	for pid := range p.procs {
		pids = append(pids, pid)
	}
	sort.Ints(pids)
	for _, pid := range pids {
		if pcb := p.procs[pid]; pcb.State == StateReady {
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
	if cpu.Halted {
		if runErr != nil {
			chosen.outBuf.WriteString(fmt.Sprintf("[trap: %v]\n", runErr))
			chosen.Exit = ExitTrap
		} else {
			chosen.Exit = ExitOK
		}
		chosen.State = StateZombie
		chosen.ExitedAt = time.Now()
	} else {
		chosen.State = StateReady
	}
	p.mu.Unlock()

	if cpu.Halted && p.kernel != nil {
		p.kernel.Publish(kernel.TopicProcExit, map[string]any{
			"pid": chosen.PID, "name": chosen.Name, "exit": chosen.Exit,
		})
	}
}

// Name реализует kernel.Module.
func (p *ProcService) Name() string { return "proc" }

// SetKernel подключает ядро для публикации событий (вызывается при Register).
func (p *ProcService) SetKernel(k *kernel.Kernel) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.kernel = k
}

// Run — цикл обработки сообщений модуля proc: тик планировщика 10 мс +
// действия spawn/kill/ps/output/exit/reap. Блокирующих wait-действий нет
// намеренно: ожидание реализовано polling'ом на стороне вызывающего,
// чтобы не останавливать цикл модуля и планировщик.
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
