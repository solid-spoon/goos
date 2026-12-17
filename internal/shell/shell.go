package shell

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/solid-spoon/goos/internal/asm"
	"github.com/solid-spoon/goos/internal/dbg"
	"github.com/solid-spoon/goos/internal/kernel"
	"github.com/solid-spoon/goos/internal/proc"
	"github.com/solid-spoon/goos/internal/tty"
	"github.com/solid-spoon/goos/internal/vfs"
)

// RunTimeout is the maximum time to wait for `run <bin>` to finish.
const RunTimeout = 2 * time.Second

// ReapGrace is how long an exited process remains available for `run` or `fg` to
// collect its output before the kernel cleanup worker removes it.
const ReapGrace = 2 * time.Second

// ErrRunTimeout indicates that `run` exceeded RunTimeout.
var ErrRunTimeout = errors.New("run: timeout (process did not exit within 2s)")

// ErrNoVFS indicates that the shell is not connected to a kernel for filesystem operations.
var ErrNoVFS = errors.New("shell: vfs service unavailable")

// Env contains the shell environment: kernel bus, terminals, and cancellation. Filesystem and
// process operations are performed exclusively through the bus (Call/Cast).
type Env struct {
	Kernel *kernel.Kernel
	VFS    *vfs.VFSService // bootstrap-only (main): sample content and sync; the shell uses the bus
	TTY    *tty.TTYManager
	Cancel context.CancelFunc
}

// ShellEnv contains shell state and the active TTY index.
type ShellEnv struct {
	Env
	TTYIdx int

	jobMu     sync.Mutex
	nextJobID int
	jobs      map[int]*bgJob
	bgWG      sync.WaitGroup
}

// bgJob tracks a background shell pipeline started with `&`.
type bgJob struct {
	ID      int
	Command string
	Done    bool
}

// startJob registers a background pipeline and returns its job ID.
func (s *ShellEnv) startJob(command string) int {
	s.jobMu.Lock()
	defer s.jobMu.Unlock()
	if s.jobs == nil {
		s.jobs = make(map[int]*bgJob)
	}
	s.nextJobID++
	id := s.nextJobID
	s.jobs[id] = &bgJob{ID: id, Command: command}
	return id
}

// finishJob marks a background pipeline as completed.
func (s *ShellEnv) finishJob(id int) {
	s.jobMu.Lock()
	defer s.jobMu.Unlock()
	if j, ok := s.jobs[id]; ok {
		j.Done = true
	}
}

// jobSnapshot returns the background job table sorted by job ID.
func (s *ShellEnv) jobSnapshot() []bgJob {
	s.jobMu.Lock()
	defer s.jobMu.Unlock()
	out := make([]bgJob, 0, len(s.jobs))
	for _, j := range s.jobs {
		out = append(out, *j)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Wait blocks until all background shell pipelines have completed.
func (s *ShellEnv) Wait() {
	s.bgWG.Wait()
}

// NewEnv creates a shell environment.
func NewEnv(k *kernel.Kernel, v *vfs.VFSService, t *tty.TTYManager, cancel context.CancelFunc) *Env {
	return &Env{Kernel: k, VFS: v, TTY: t, Cancel: cancel}
}

// ---------------------------------------------------------------------------
// Command execution.
// ---------------------------------------------------------------------------

// EvalLine parses and executes a command line with pipelines,
// redirection, and background execution, then returns the output.
func (s *ShellEnv) EvalLine(ctx context.Context, line string) (string, error) {
	pl, err := ParsePipeline(line)
	if err != nil {
		return "", err
	}
	if pl.Bg {
		return s.evalBackground(ctx, pl)
	}
	return s.evalPipeline(ctx, pl)
}

// evalPipeline runs a pipeline synchronously, passing each stage output to the next as stdin.
func (s *ShellEnv) evalPipeline(ctx context.Context, pl Pipeline) (string, error) {
	return s.evalPipelineOn(ctx, pl, s.activeConsole())
}

// evalPipelineOn runs a pipeline against the given console state.
func (s *ShellEnv) evalPipelineOn(ctx context.Context, pl Pipeline, vc *tty.VConsole) (string, error) {
	var stdin string
	for i, cmd := range pl.Stages {
		out, err := s.execStage(ctx, cmd, stdin, vc)
		if err != nil {
			return out, err
		}
		// Redirection is supported only on the final stage.
		if i == len(pl.Stages)-1 {
			return out, nil
		}
		stdin = out
	}
	return stdin, nil
}

// cloneConsole snapshots console state for a background subshell so it cannot
// race with the foreground on Cwd/Env/History.
func cloneConsole(vc *tty.VConsole) *tty.VConsole {
	env := make(map[string]string, len(vc.Env))
	for k, val := range vc.Env {
		env[k] = val
	}
	return &tty.VConsole{
		Name:    vc.Name,
		History: append([]string(nil), vc.History...),
		Cwd:     vc.Cwd,
		Env:     env,
	}
}

// pipelineString renders a pipeline for the jobs table.
func pipelineString(pl Pipeline) string {
	parts := make([]string, 0, len(pl.Stages))
	for _, st := range pl.Stages {
		parts = append(parts, strings.Join(append([]string{st.Name}, st.Args...), " "))
	}
	return strings.Join(parts, " | ") + " &"
}

// evalBackground runs a pipeline in a background goroutine.
// `run <bin> &` starts a VM process in the background.
func (s *ShellEnv) evalBackground(ctx context.Context, pl Pipeline) (string, error) {
	vc := s.activeConsole()
	if len(pl.Stages) == 1 && pl.Stages[0].Name == "run" && len(pl.Stages[0].Args) >= 1 {
		binPath := resolvePath(vc.Cwd, expandVars(pl.Stages[0].Args[0], vc.Env))
		rawBin, err := s.vfsRead(ctx, binPath)
		if err != nil {
			return "", err
		}
		code, err := asm.DecodeBinary(rawBin)
		if err != nil {
			return "", err
		}
		pid, err := s.procSpawn(ctx, 1, path.Base(binPath)+"&", vc.Name, code)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("[bg] started pid %d\n", pid), nil
	}
	jobVC := cloneConsole(vc)
	consoleIdx := s.TTY.ActiveIndex()
	jobID := s.startJob(pipelineString(pl))
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		defer s.finishJob(jobID)
		out, err := s.evalPipelineOn(ctx, pl, jobVC)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return
			}
			out = fmt.Sprintf("error: %v\n", err)
		}
		if out != "" {
			s.TTY.WriteConsole(consoleIdx, out)
		}
	}()
	return "[bg] started\n", nil
}

// execStage executes one command (one pipeline stage).
// Filesystem operations use the kernel bus (Call); process operations use Cast/Call.
func (s *ShellEnv) execStage(ctx context.Context, cmd Command, stdin string, vc *tty.VConsole) (string, error) {
	// Expand $VAR in arguments, including forms such as $PATH/x.
	for i := range cmd.Args {
		cmd.Args[i] = expandVars(cmd.Args[i], vc.Env)
	}

	var stdout strings.Builder
	switch cmd.Name {
	case "help":
		stdout.WriteString("Commands: help clear ls cd pwd mkdir cat echo rm cp ps kill jobs asm disasm trace debug run top sync edit shutdown\n")
		stdout.WriteString("Features: pipes (|), redirect (> >>), background (&), Alt+1..3 virtual consoles\n")
		stdout.WriteString("Extras: grep [-v] pat, wc [-l|-w|-c], history, fg <pid>, reap, uptime\n")
	case "clear":
		s.TTY.ClearConsole(s.TTY.ActiveIndex())
	case "pwd":
		stdout.WriteString(vc.Cwd + "\n")
	case "cd":
		target := "/home/user"
		if len(cmd.Args) >= 1 {
			target = cmd.Args[0]
		}
		if target == "-" {
			if prev, ok := vc.Env["OLDPWD"]; ok && prev != "" {
				target = prev
			} else {
				target = "/home/user"
			}
		}
		target = resolvePath(vc.Cwd, target)
		rep, err := s.callVFS(ctx, "isdir", target)
		if err != nil {
			return "", err
		}
		if isDir, _ := rep.(bool); !isDir {
			return "", fmt.Errorf("cd: not a directory: %s", target)
		}
		vc.Env["OLDPWD"] = vc.Cwd
		vc.Cwd = target
	case "ls":
		target := vc.Cwd
		if len(cmd.Args) >= 1 {
			target = resolvePath(vc.Cwd, cmd.Args[0])
		}
		items, err := s.callVFS(ctx, "ls", target)
		if err != nil {
			return "", err
		}
		for _, it := range items.([]string) {
			stdout.WriteString(it)
			stdout.WriteByte('\n')
		}
	case "mkdir":
		if len(cmd.Args) < 1 {
			return "", errors.New("mkdir: missing operand")
		}
		if err := s.callVFSVoid(ctx, "mkdir", resolvePath(vc.Cwd, cmd.Args[0])); err != nil {
			return "", err
		}
	case "cat":
		if len(cmd.Args) < 1 {
			stdout.WriteString(stdin)
			break
		}
		for _, a := range cmd.Args {
			b, err := s.vfsRead(ctx, resolvePath(vc.Cwd, a))
			if err != nil {
				return "", err
			}
			stdout.Write(b)
		}
	case "echo":
		if len(cmd.Args) > 0 {
			stdout.WriteString(strings.Join(cmd.Args, " ") + "\n")
		} else if stdin != "" {
			stdout.WriteString(stdin)
		} else {
			stdout.WriteString("\n")
		}
	case "grep":
		out, err := runGrep(cmd.Args, stdin)
		if err != nil {
			return "", err
		}
		stdout.WriteString(out)
	case "wc":
		out, err := runWC(cmd.Args, stdin)
		if err != nil {
			return "", err
		}
		stdout.WriteString(out)
	case "history":
		for i, h := range vc.History {
			stdout.WriteString(fmt.Sprintf("%4d  %s\n", i+1, h))
		}
	case "jobs":
		for _, j := range s.jobSnapshot() {
			state := "RUNNING"
			if j.Done {
				state = "DONE"
			}
			stdout.WriteString(fmt.Sprintf("[%d] %-7s %s\n", j.ID, state, j.Command))
		}
	case "rm":
		if len(cmd.Args) < 1 {
			return "", errors.New("rm: missing operand")
		}
		if err := s.callVFSVoid(ctx, "rm", resolvePath(vc.Cwd, cmd.Args[0])); err != nil {
			return "", err
		}
	case "cp":
		if len(cmd.Args) < 2 {
			return "", errors.New("cp: usage cp <src> <dst>")
		}
		src := resolvePath(vc.Cwd, cmd.Args[0])
		dst := resolvePath(vc.Cwd, cmd.Args[1])
		data, err := s.vfsRead(ctx, src)
		if err != nil {
			return "", err
		}
		if err := s.callVFSWrite(ctx, dst, data, false); err != nil {
			return "", err
		}
	case "ps":
		rep, err := s.callProc(ctx, "ps", nil)
		if err != nil {
			return "", err
		}
		snaps, _ := rep.([]proc.ProcInfo)
		stdout.WriteString("PID  PPID TTY   STATE    TICKS  CPU       EXIT NAME\n")
		for _, pr := range snaps {
			exit := "-"
			if pr.State == proc.StateZombie {
				exit = strconv.Itoa(pr.Exit)
			}
			stdout.WriteString(fmt.Sprintf("%-4d %-4d %-5s %-8s %-6d %-9s %-4s %s\n",
				pr.PID, pr.PPID, pr.TTY, pr.State, pr.Ticks, pr.CPUTime.Round(time.Microsecond), exit, pr.Name))
		}
	case "kill":
		if len(cmd.Args) < 1 {
			return "", errors.New("kill: usage kill <pid>")
		}
		pid, err := strconv.Atoi(cmd.Args[0])
		if err != nil {
			return "", err
		}
		if err := s.procCastKill(ctx, pid); err != nil {
			return "", err
		}
		stdout.WriteString(fmt.Sprintf("killed pid %d\n", pid))
	case "fg":
		if len(cmd.Args) < 1 {
			return "", errors.New("fg: usage fg <pid>")
		}
		pid, err := strconv.Atoi(cmd.Args[0])
		if err != nil {
			return "", err
		}
		out, err := s.waitProcess(ctx, pid)
		if err != nil {
			return out, err
		}
		stdout.WriteString(out)
	case "reap":
		rep, err := s.callProc(ctx, "reapall", nil)
		if err != nil {
			return "", err
		}
		n, _ := rep.(int)
		stdout.WriteString(fmt.Sprintf("reaped %d zombie(s)\n", n))
	case "asm":
		if len(cmd.Args) < 1 {
			return "", errors.New("asm: usage asm <file.asm> [out.bin]")
		}
		inPath := resolvePath(vc.Cwd, cmd.Args[0])
		outPath := strings.TrimSuffix(inPath, ".asm") + ".bin"
		if len(cmd.Args) > 1 {
			outPath = resolvePath(vc.Cwd, cmd.Args[1])
		}
		srcBytes, err := s.vfsRead(ctx, inPath)
		if err != nil {
			return "", err
		}
		bin, err := asm.Assemble(string(srcBytes))
		if err != nil {
			return "", err
		}
		if err := s.callVFSWrite(ctx, outPath, bin, false); err != nil {
			return "", err
		}
		stdout.WriteString(fmt.Sprintf("assembled %s -> %s (%d bytes)\n", inPath, outPath, len(bin)))
	case "disasm":
		if len(cmd.Args) < 1 {
			return "", errors.New("disasm: usage disasm <file.bin>")
		}
		binPath := resolvePath(vc.Cwd, cmd.Args[0])
		rawBin, err := s.vfsRead(ctx, binPath)
		if err != nil {
			return "", err
		}
		code, err := asm.DecodeBinary(rawBin)
		if err != nil {
			return "", err
		}
		stdout.WriteString(asm.FormatDisasm(asm.Disassemble(code)))
	case "trace":
		if len(cmd.Args) < 1 {
			return "", errors.New("trace: usage trace <file.bin> [max_steps]")
		}
		limit := 200
		if len(cmd.Args) > 1 {
			n, err := strconv.Atoi(cmd.Args[1])
			if err != nil || n <= 0 {
				return "", errors.New("trace: max_steps must be a positive integer")
			}
			limit = n
		}
		binPath := resolvePath(vc.Cwd, cmd.Args[0])
		rawBin, err := s.vfsRead(ctx, binPath)
		if err != nil {
			return "", err
		}
		code, err := asm.DecodeBinary(rawBin)
		if err != nil {
			return "", err
		}
		sess, err := dbg.New(path.Base(binPath), code)
		if err != nil {
			return "", err
		}
		stdout.WriteString(sess.Trace(limit))
	case "debug":
		return "", errors.New("debug: available only in the interactive shell")
	case "run":
		if len(cmd.Args) < 1 {
			return "", errors.New("run: usage run <prog.bin>")
		}
		binPath := resolvePath(vc.Cwd, cmd.Args[0])
		rawBin, err := s.vfsRead(ctx, binPath)
		if err != nil {
			return "", err
		}
		code, err := asm.DecodeBinary(rawBin)
		if err != nil {
			return "", err
		}
		pid, err := s.procSpawn(ctx, 1, path.Base(binPath), vc.Name, code)
		if err != nil {
			return "", err
		}
		out, err := s.waitProcess(ctx, pid)
		if err != nil {
			return out, err
		}
		stdout.WriteString(out)
	case "top":
		rep, err := s.callProc(ctx, "ps", nil)
		if err != nil {
			return "", err
		}
		snaps, _ := rep.([]proc.ProcInfo)
		stdout.WriteString(fmt.Sprintf("=== GoOS TOP | procs=%d ===\n", len(snaps)))
		for _, pr := range snaps {
			stdout.WriteString(fmt.Sprintf("PID=%d PPID=%d %s [%s] ticks=%d exit=%d\n",
				pr.PID, pr.PPID, pr.Name, pr.State, pr.Ticks, pr.Exit))
		}
	case "uptime":
		if b, err := s.vfsRead(ctx, "/proc/uptime"); err == nil {
			stdout.Write(b)
		}
	case "sync":
		if err := s.callVFSVoid(ctx, "sync", nil); err != nil {
			return "", err
		}
		stdout.WriteString("disk image synced\n")
	case "shutdown":
		_ = s.callVFSVoid(ctx, "sync", nil)
		stdout.WriteString("shutting down GoOS...\n")
		if s.Cancel != nil {
			s.Cancel()
		}
	default:
		return "", fmt.Errorf("%s: command not found", cmd.Name)
	}

	res := stdout.String()
	if cmd.Out != "" {
		fullRedir := resolvePath(vc.Cwd, cmd.Out)
		if err := s.callVFSWrite(ctx, fullRedir, []byte(res), cmd.Mode == RedirAppend); err != nil {
			return "", err
		}
		return "", nil
	}
	return res, nil
}

// waitProcess waits for a VM process to exit (polling — the proc module's
// loop must never block, or the scheduler stalls), collects output and exit
// code, then reaps the zombie via the bus so the table stays bounded.
func (s *ShellEnv) waitProcess(ctx context.Context, pid int) (string, error) {
	deadline := time.Now().Add(RunTimeout)
	for {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		// Via the bus: action "output" returns {output, done}.
		rep, err := s.callProc(ctx, "output", pid)
		if err != nil {
			return "", err
		}
		m, _ := rep.(map[string]any)
		txt, _ := m["output"].(string)
		done, _ := m["done"].(bool)
		if done {
			exitRep, _ := s.callProc(ctx, "exit", pid)
			exitCode, _ := exitRep.(int)
			_, _ = s.callProc(ctx, "reap", pid) // parent reaps immediately
			suffix := fmt.Sprintf("[pid %d exited]\n", pid)
			if exitCode != proc.ExitOK {
				suffix = fmt.Sprintf("[pid %d exit=%d]\n", pid, exitCode)
			}
			return fmt.Sprintf("%s%s", suffix, txt), nil
		}
		if !time.Now().Before(deadline) {
			// Timeout: kill and reap so the process stops eating quanta.
			_ = s.procCastKill(ctx, pid)
			_, _ = s.callProc(ctx, "reap", pid)
			return "", ErrRunTimeout
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(15 * time.Millisecond):
		}
	}
}

// ---------------------------------------------------------------------------
// High-level module calls through the kernel bus (Call/Cast).
// ---------------------------------------------------------------------------

func (s *ShellEnv) callVFS(ctx context.Context, action string, payload any) (any, error) {
	return s.Kernel.Call(ctx, "shell", "vfs", action, payload)
}

func (s *ShellEnv) callVFSVoid(ctx context.Context, action string, payload any) error {
	_, err := s.callVFS(ctx, action, payload)
	return err
}

func (s *ShellEnv) callVFSWrite(ctx context.Context, p string, data []byte, appendMode bool) error {
	_, err := s.Kernel.Call(ctx, "shell", "vfs", "write", map[string]any{
		"path":   p,
		"data":   data,
		"append": appendMode,
	})
	return err
}

func (s *ShellEnv) vfsRead(ctx context.Context, p string) ([]byte, error) {
	rep, err := s.Kernel.Call(ctx, "shell", "vfs", "read", p)
	if err != nil {
		return nil, err
	}
	b, _ := rep.([]byte)
	return b, nil
}

func (s *ShellEnv) callProc(ctx context.Context, action string, payload any) (any, error) {
	return s.Kernel.Call(ctx, "shell", "proc", action, payload)
}

// procSpawn spawns a VM process synchronously via Call; proc module replies
// with the assigned PID (no table-diffing race, no lost PID under GC reap).
func (s *ShellEnv) procSpawn(ctx context.Context, ppid int, name, ttyName string, code []byte) (int, error) {
	rep, err := s.callProc(ctx, "spawn", map[string]any{
		"ppid": ppid, "name": name, "tty": ttyName, "code": code,
	})
	if err != nil {
		return 0, err
	}
	pid, _ := rep.(int)
	if pid == 0 {
		return 0, fmt.Errorf("proc: spawn returned no pid for %s", name)
	}
	return pid, nil
}

func (s *ShellEnv) procCastKill(ctx context.Context, pid int) error {
	return s.Kernel.Cast("shell", "proc", "kill", pid)
}

func (s *ShellEnv) activeConsole() *tty.VConsole {
	return s.TTY.ActiveConsole()
}

// EvalAndPrint wraps EvalLine and updates history; used by the REPL.
func (s *ShellEnv) EvalAndPrint(ctx context.Context, line string) string {
	line = strings.TrimSpace(line)
	if line == "" {
		return ""
	}
	vc := s.activeConsole()
	vc.History = append(vc.History, line)
	out, err := s.EvalLine(ctx, line)
	if err != nil {
		return fmt.Sprintf("error: %v\n", err)
	}
	return out
}

// RunREPL starts the interactive shell loop using reader.
// It handles Alt+1..3 (ESC plus a digit), arrow keys for history and cursor movement,
// Ctrl+C to cancel the current line, Ctrl+D to shut down, and Backspace.
func RunREPL(ctx context.Context, sh *ShellEnv, reader *bufio.Reader) {
	for {
		if ctx.Err() != nil {
			return
		}
		idx := sh.TTY.ActiveIndex()
		vc := sh.TTY.Console(idx)
		sh.TTYIdx = idx
		sh.TTY.WriteConsole(idx, fmt.Sprintf("%s@goos:%s$ ", vc.Env["USER"], vc.Cwd))

		line, err := readEditedLine(reader, sh, idx, vc)
		if err != nil {
			if errors.Is(err, io.EOF) {
				// Ctrl+D on an empty line triggers a graceful shutdown.
				_ = sh.callVFSVoid(ctx, "sync", nil)
				sh.TTY.WriteConsole(idx, "\nbye\n")
				if sh.Cancel != nil {
					sh.Cancel()
				}
			}
			return
		}
		// Alt+1..3 switches consoles from inside the line editor. Do not commit
		// that abandoned line or emit a newline on the newly active console.
		if sh.TTY.ActiveIndex() != idx {
			continue
		}
		// The editor already drew the input on the host. Commit it to the console
		// buffer and print only the line ending, avoiding a second echo.
		sh.TTY.CommitConsoleBuffer(idx, line+"\n")
		sh.TTY.WriteHost("\n")
		if strings.HasPrefix(line, "edit ") {
			target := strings.TrimSpace(strings.TrimPrefix(line, "edit "))
			runMiniEditor(ctx, sh, target, reader)
			continue
		}
		if line == "debug" || strings.HasPrefix(line, "debug ") {
			target := strings.TrimSpace(strings.TrimPrefix(line, "debug"))
			if target == "" {
				sh.TTY.WriteConsole(sh.TTY.ActiveIndex(), "debug: usage debug <file.bin>\n")
			} else {
				runDebugger(ctx, sh, target, reader)
			}
			continue
		}
		outText := sh.EvalAndPrint(ctx, line)
		if outText != "" {
			sh.TTY.WriteConsole(sh.TTY.ActiveIndex(), outText)
		}
	}
}

// readEditedLine reads one interactive shell input line.
// The screen buffer is NOT touched while editing: the prompt is already
// committed in Buf by the REPL loop, echo/redraw go host-only via WriteHost,
// and the line text is committed to Buf (with "\n") by the caller on Enter.
func readEditedLine(reader *bufio.Reader, sh *ShellEnv, idx int, vc *tty.VConsole) (string, error) {
	prompt := fmt.Sprintf("%s@goos:%s$ ", vc.Env["USER"], vc.Cwd)
	return readEditedLinePrompt(reader, sh, idx, vc, prompt)
}

// readEditedLinePrompt reads one input line with history recall and cursor keys
// using the supplied prompt.
func readEditedLinePrompt(reader *bufio.Reader, sh *ShellEnv, idx int, vc *tty.VConsole, prompt string) (string, error) {
	var buf []byte
	pos := 0 // cursor position within buf
	histIdx := -1
	var stash string // text being typed, stashed before first Up

	// redraw repaints the editing line on the host only: CR, clear line,
	// prompt + buffer, then move the cursor back to position pos.
	redraw := func() {
		n := len(buf) - pos
		sh.TTY.WriteHost("\r\x1b[K" + prompt + string(buf))
		if n > 0 {
			sh.TTY.WriteHost(fmt.Sprintf("\x1b[%dD", n))
		}
	}

	for {
		b, err := reader.ReadByte()
		if err != nil {
			return "", err
		}
		switch {
		case b == 0x03: // Ctrl+C — abort the current line
			return "", nil
		case b == 0x04: // Ctrl+D — EOF
			if len(buf) == 0 {
				return "", io.EOF
			}
			continue
		case b == 0x1b: // ESC: Alt+1..3 console switch or arrow keys
			nxt, err2 := reader.ReadByte()
			if err2 != nil {
				continue
			}
			if nxt >= '1' && nxt <= '3' {
				newIdx := int(nxt - '1')
				sh.TTY.Switch(newIdx)
				return "", nil
			}
			if nxt == '[' {
				arrow, err3 := reader.ReadByte()
				if err3 != nil {
					continue
				}
				switch arrow {
				case 'A': // Up — previous command from history
					if len(vc.History) == 0 {
						continue
					}
					if histIdx == -1 {
						stash = string(buf)
						histIdx = len(vc.History) - 1
					} else if histIdx > 0 {
						histIdx--
					}
					buf = []byte(vc.History[histIdx])
					pos = len(buf)
					redraw()
				case 'B': // Down — next command / back to stashed draft
					if histIdx == -1 {
						continue
					}
					histIdx++
					if histIdx >= len(vc.History) {
						histIdx = -1
						buf = []byte(stash)
					} else {
						buf = []byte(vc.History[histIdx])
					}
					pos = len(buf)
					redraw()
				case 'C': // Right
					if pos < len(buf) {
						pos++
						sh.TTY.WriteHost("\x1b[C")
					}
				case 'D': // Left
					if pos > 0 {
						pos--
						sh.TTY.WriteHost("\x1b[D")
					}
				}
			}
			continue
		case b == '\r' || b == '\n':
			return string(buf), nil
		case b == 0x7f || b == 0x08: // Backspace
			if pos > 0 {
				buf = append(buf[:pos-1], buf[pos:]...)
				pos--
				redraw()
			}
			continue
		case b == 0x15: // Ctrl+U — clear the line
			buf = nil
			pos = 0
			redraw()
			continue
		default:
			if b >= 32 && b < 127 {
				buf = append(buf[:pos], append([]byte{b}, buf[pos:]...)...)
				pos++
				redraw()
			}
		}
	}
}

// runMiniEditor is a simple line editor for the VFS (:w, :q, :wq).
// Reads and writes use the kernel bus (Call), like other shell operations.
func runMiniEditor(ctx context.Context, sh *ShellEnv, filePath string, reader *bufio.Reader) {
	idx := sh.TTY.ActiveIndex()
	vc := sh.TTY.Console(idx)
	fullPath := resolvePath(vc.Cwd, filePath)
	curBytes, _ := sh.vfsRead(ctx, fullPath)
	lines := strings.Split(string(curBytes), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}

	sh.TTY.ClearConsole(idx)
	sh.TTY.WriteConsole(idx, fmt.Sprintf("--- EDIT %s (:w save, :q quit, :wq save&quit) ---\n", fullPath))
	for i, l := range lines {
		sh.TTY.WriteConsole(idx, fmt.Sprintf("%2d| %s\n", i+1, l))
	}
	const prompt = "edit> "
	writeFile := func() error {
		return sh.callVFSWrite(ctx, fullPath, []byte(strings.Join(lines, "\n")+"\n"), false)
	}

	for {
		if ctx.Err() != nil || sh.TTY.ActiveIndex() != idx {
			return
		}
		sh.TTY.WriteConsole(idx, prompt)
		cmdLine, err := readEditedLinePrompt(reader, sh, idx, vc, prompt)
		if err != nil {
			if errors.Is(err, io.EOF) {
				sh.TTY.CommitConsoleBuffer(idx, "\n")
				sh.TTY.WriteHost("\n")
			}
			return
		}
		if sh.TTY.ActiveIndex() != idx {
			return
		}
		sh.TTY.CommitConsoleBuffer(idx, cmdLine+"\n")
		sh.TTY.WriteHost("\n")
		switch cmdLine {
		case ":q":
			sh.TTY.WriteConsole(idx, "exit editor\n")
			return
		case ":w":
			if err := writeFile(); err != nil {
				sh.TTY.WriteConsole(idx, fmt.Sprintf("error: %v\n", err))
				continue
			}
			sh.TTY.WriteConsole(idx, "saved\n")
		case ":wq":
			if err := writeFile(); err != nil {
				sh.TTY.WriteConsole(idx, fmt.Sprintf("error: %v\n", err))
				continue
			}
			sh.TTY.WriteConsole(idx, "saved & exit\n")
			return
		default:
			lines = append(lines, cmdLine)
			sh.TTY.WriteConsole(idx, fmt.Sprintf("  +%d: %s\n", len(lines), cmdLine))
		}
	}
}

// runDebugger loads a VM binary and runs an interactive debugger until quit,
// EOF, context cancellation, or a console switch.
func runDebugger(ctx context.Context, sh *ShellEnv, filePath string, reader *bufio.Reader) {
	vc := sh.activeConsole()
	idx := sh.TTY.ActiveIndex()
	fullPath := resolvePath(vc.Cwd, filePath)
	raw, err := sh.vfsRead(ctx, fullPath)
	if err != nil {
		sh.TTY.WriteConsole(idx, fmt.Sprintf("debug: %v\n", err))
		return
	}
	code, err := asm.DecodeBinary(raw)
	if err != nil {
		sh.TTY.WriteConsole(idx, fmt.Sprintf("debug: %v\n", err))
		return
	}
	sess, err := dbg.New(path.Base(fullPath), code)
	if err != nil {
		sh.TTY.WriteConsole(idx, fmt.Sprintf("debug: %v\n", err))
		return
	}
	const prompt = "(dbg) "
	header := fmt.Sprintf("--- DEBUG %s (type 'help' for commands, 'quit' to exit) ---\n", fullPath)
	sh.TTY.WriteConsole(idx, header+sess.Regs()+sess.Disasm(sess.CPU().IP, 4))
	for {
		if ctx.Err() != nil || sh.TTY.ActiveIndex() != idx {
			return
		}
		sh.TTY.WriteConsole(idx, prompt)
		line, err := readEditedLinePrompt(reader, sh, idx, vc, prompt)
		if err != nil {
			if errors.Is(err, io.EOF) {
				sh.TTY.CommitConsoleBuffer(idx, "\n")
				sh.TTY.WriteHost("\n")
			}
			return
		}
		if sh.TTY.ActiveIndex() != idx {
			return
		}
		sh.TTY.CommitConsoleBuffer(idx, line+"\n")
		sh.TTY.WriteHost("\n")
		out, quit := sess.Exec(line)
		if out != "" {
			sh.TTY.WriteConsole(idx, out)
		}
		if quit {
			return
		}
	}
}

// SampleDemoASM is a sample program that sums 1..10; installed as /home/user/demo.asm.
const SampleDemoASM = `; Sum 1..10 and print the result with SYSCALL 1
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
