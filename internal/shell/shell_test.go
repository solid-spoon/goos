package shell

import (
	"bufio"
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/solid-spoon/goos/internal/asm"
	"github.com/solid-spoon/goos/internal/kernel"
	"github.com/solid-spoon/goos/internal/proc"
	"github.com/solid-spoon/goos/internal/tty"
	"github.com/solid-spoon/goos/internal/vfs"
)

// testEnv creates a complete environment with the kernel, vfs/proc modules, and TTY.
func testEnv(t *testing.T) (*ShellEnv, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	k := kernel.NewKernel()
	v := vfs.NewEmpty()
	v.SetBootTime(time.Now())
	p := proc.NewProcService()
	v.SetProcSource(p)
	k.Register(ctx, v)
	k.Register(ctx, p)

	tm := tty.NewTTYManager(nil)
	env := NewEnv(k, v, tm, cancel)
	sh := &ShellEnv{Env: *env, TTYIdx: 0}
	return sh, cancel
}

// eval executes a command line and returns its output or error text.
func eval(t *testing.T, sh *ShellEnv, line string) string {
	t.Helper()
	return sh.EvalAndPrint(context.Background(), line)
}

func TestShellEchoAndPwd(t *testing.T) {
	sh, cancel := testEnv(t)
	defer cancel()

	if out := eval(t, sh, "echo hello world"); out != "hello world\n" {
		t.Fatalf("echo: %q", out)
	}
	if out := eval(t, sh, "pwd"); out != "/home/user\n" {
		t.Fatalf("pwd: %q", out)
	}
}

func TestRunREPLDoesNotEchoInputTwice(t *testing.T) {
	sh, cancel := testEnv(t)
	defer cancel()

	var host bytes.Buffer
	sh.TTY = tty.NewTTYManager(&host)
	RunREPL(context.Background(), sh, bufio.NewReader(strings.NewReader("help\n")))

	const prompt = "user@goos:/home/user$ "
	if got := sh.TTY.Console(0).Buf.String(); !strings.Contains(got, prompt+"help\n") {
		t.Fatalf("console buffer must retain prompt and full command, got %q", got)
	}
	if got := host.String(); !strings.Contains(got, prompt+"help\r\nCommands:") {
		t.Fatalf("host should show the edited command once before command output, got %q", got)
	}
	if strings.Contains(host.String(), prompt+"helphelp\r\n") {
		t.Fatalf("host echoed the command twice, got %q", host.String())
	}
}

func TestRunREPLMiniEditorHandlesCRAndSaveErrors(t *testing.T) {
	sh, cancel := testEnv(t)
	defer cancel()

	if err := sh.VFS.WriteFile("/home/user/notes.txt", []byte("first\n"), false); err != nil {
		t.Fatalf("seed notes.txt: %v", err)
	}
	// Use CR line endings, matching raw terminal input where Enter sends '\r'.
	RunREPL(context.Background(), sh, bufio.NewReader(strings.NewReader(
		"edit /home/user/notes.txt\rsecond line\r:w\r:q\r")))
	b, err := sh.VFS.ReadFile("/home/user/notes.txt")
	if err != nil || string(b) != "first\nsecond line\n" {
		t.Fatalf("editor save want %q, got %q err=%v", "first\nsecond line\n", b, err)
	}
	if got := sh.TTY.Console(0).Buf.String(); !strings.Contains(got, "saved") || !strings.Contains(got, "exit editor") {
		t.Fatalf("editor console output: %q", got)
	}

	// Save failures must be reported and keep the editor open.
	sh2, cancel2 := testEnv(t)
	defer cancel2()
	RunREPL(context.Background(), sh2, bufio.NewReader(strings.NewReader(
		"edit /proc/nope\r:w\r:q\r")))
	if got := sh2.TTY.Console(0).Buf.String(); !strings.Contains(got, "error: /proc is read-only") || !strings.Contains(got, "exit editor") {
		t.Fatalf("editor save error should be reported: %q", got)
	}
}

func TestShellClearCommand(t *testing.T) {
	sh, cancel := testEnv(t)
	defer cancel()

	var host bytes.Buffer
	sh.TTY = tty.NewTTYManager(&host)
	sh.TTY.WriteConsole(0, "old screen contents")

	if out := eval(t, sh, "clear"); out != "" {
		t.Fatalf("clear should not produce output, got %q", out)
	}
	if got := sh.TTY.Console(0).Buf.String(); got != "" {
		t.Fatalf("clear should empty the active console buffer, got %q", got)
	}
	if !strings.Contains(host.String(), "\x1b[2J") {
		t.Fatalf("clear should redraw the host screen, got %q", host.String())
	}
	if out := eval(t, sh, "help"); !strings.Contains(out, "clear") {
		t.Fatalf("help should list clear, got %q", out)
	}
}

func TestShellQuotesAndExpansion(t *testing.T) {
	sh, cancel := testEnv(t)
	defer cancel()

	// Quoted text with spaces remains a single token.
	if out := eval(t, sh, `echo "a b" 'c d'`); out != "a b c d\n" {
		t.Fatalf("quoted echo: %q", out)
	}
	// Expand $VAR from the console environment.
	vc := sh.TTY.ActiveConsole()
	vc.Env["GREETING"] = "hi"
	if out := eval(t, sh, "echo $GREETING"); out != "hi\n" {
		t.Fatalf("$VAR: %q", out)
	}
	if out := eval(t, sh, "echo ${GREETING}!"); out != "hi!\n" {
		t.Fatalf("${VAR}: %q", out)
	}
	// Unknown variables expand to an empty string.
	if out := eval(t, sh, "echo [$NOPE]"); out != "[]\n" {
		t.Fatalf("missing var: %q", out)
	}
}

func TestShellVFSViaBus(t *testing.T) {
	sh, cancel := testEnv(t)
	defer cancel()

	// mkdir, redirected echo, and cat all use the message bus.
	if out := eval(t, sh, "mkdir /home/user/sub"); out != "" {
		t.Fatalf("mkdir: %q", out)
	}
	if out := eval(t, sh, "echo saved-data > /home/user/sub/f.txt"); out != "" {
		t.Fatalf("redirect should produce no stdout, got %q", out)
	}
	if out := eval(t, sh, "cat /home/user/sub/f.txt"); out != "saved-data\n" {
		t.Fatalf("cat: %q", out)
	}
	// List a directory.
	if out := eval(t, sh, "ls /home/user/sub"); !strings.Contains(out, "f.txt") {
		t.Fatalf("ls: %q", out)
	}
	// cd + pwd.
	if out := eval(t, sh, "cd /home/user/sub"); out != "" {
		t.Fatalf("cd: %q", out)
	}
	if out := eval(t, sh, "pwd"); out != "/home/user/sub\n" {
		t.Fatalf("pwd after cd: %q", out)
	}
	// cd must reject regular files and leave the working directory unchanged.
	if out := eval(t, sh, "cd /home/user/sub/f.txt"); !strings.Contains(out, "not a directory") {
		t.Fatalf("cd to file should fail, got %q", out)
	}
	if out := eval(t, sh, "pwd"); out != "/home/user/sub\n" {
		t.Fatalf("pwd after failed cd: %q", out)
	}
	// cd - (OLDPWD).
	if out := eval(t, sh, "cd -"); out != "" {
		t.Fatalf("cd -: %q", out)
	}
	if out := eval(t, sh, "pwd"); out != "/home/user\n" {
		t.Fatalf("pwd after cd -: %q", out)
	}
	// Reading a nonexistent file through the bus returns an error.
	if out := eval(t, sh, "cat /no/such/file"); !strings.Contains(out, "error:") {
		t.Fatalf("cat missing should error, got %q", out)
	}
}

func TestShellGrepPipe(t *testing.T) {
	sh, cancel := testEnv(t)
	defer cancel()

	// Provide multiline stdin through a file; echo does not interpret \n.
	if err := sh.VFS.WriteFile("/tmp/lines.txt", []byte("one\ntwo\nthree\n"), false); err != nil {
		t.Fatalf("seed lines.txt: %v", err)
	}
	out := eval(t, sh, "cat /tmp/lines.txt | grep two")
	if out != "two\n" {
		t.Fatalf("grep pipe: %q", out)
	}
	out = eval(t, sh, "cat /tmp/lines.txt | grep -v two")
	if out != "one\nthree\n" {
		t.Fatalf("grep -v pipe: %q", out)
	}
}

func TestShellPipeEchoGrep(t *testing.T) {
	sh, cancel := testEnv(t)
	defer cancel()

	out := eval(t, sh, "echo hello world | grep hello")
	if out != "hello world\n" {
		t.Fatalf("echo | grep: %q", out)
	}
	out = eval(t, sh, "echo hello world | grep -v hello")
	if out != "" {
		t.Fatalf("grep -v should filter out, got %q", out)
	}
}

func TestShellWC(t *testing.T) {
	sh, cancel := testEnv(t)
	defer cancel()

	if err := sh.VFS.WriteFile("/tmp/lines.txt", []byte("one\ntwo\nthree\n"), false); err != nil {
		t.Fatalf("seed lines.txt: %v", err)
	}
	// "one\ntwo\nthree\n" contains 14 bytes, 3 lines, and 3 words.
	if out := eval(t, sh, "cat /tmp/lines.txt | wc -l"); strings.TrimSpace(out) != "3" {
		t.Fatalf("wc -l: %q", out)
	}
	if out := eval(t, sh, "cat /tmp/lines.txt | wc -w"); strings.TrimSpace(out) != "3" {
		t.Fatalf("wc -w: %q", out)
	}
	if out := eval(t, sh, "cat /tmp/lines.txt | wc -c"); strings.TrimSpace(out) != "14" {
		t.Fatalf("wc -c: %q", out)
	}
	if out := eval(t, sh, "cat /tmp/lines.txt | wc"); strings.TrimSpace(out) != "3 3 14" {
		t.Fatalf("wc (all): %q", out)
	}
	if out := eval(t, sh, "echo ab | wc -c"); strings.TrimSpace(out) != "3" { // "ab\n"
		t.Fatalf("wc -c echo: %q", out)
	}
}

func TestShellAssembleAndRun(t *testing.T) {
	sh, cancel := testEnv(t)
	defer cancel()

	// Write the sample program source (sum of 1..10 = 55) to the VFS during bootstrap,
	// then assemble it with the asm command through the bus and execute it with run.
	if err := sh.VFS.WriteFile("/home/user/demo.asm", []byte(SampleDemoASM), false); err != nil {
		t.Fatalf("seed demo.asm: %v", err)
	}
	out := eval(t, sh, "asm /home/user/demo.asm")
	if !strings.Contains(out, "assembled") || !strings.Contains(out, "demo.bin") {
		t.Fatalf("asm: %q", out)
	}
	// run executes the program in the VM, prints "55", and reaps the process through the bus.
	out = eval(t, sh, "run /home/user/demo.bin")
	if !strings.Contains(out, "55") {
		t.Fatalf("run demo.bin want 55 in output, got %q", out)
	}
	if !strings.Contains(out, "[pid") || !strings.Contains(out, "exited]") {
		t.Fatalf("run should report exit suffix, got %q", out)
	}
}

func TestShellRunTrapReportsExitCode(t *testing.T) {
	sh, cancel := testEnv(t)
	defer cancel()

	// This program traps by loading from an address outside RAM.
	src := "MOV R0, 1\nSTORE R0, 99999999\nHLT\n"
	bin, err := asm.Assemble(src)
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	if err := sh.VFS.WriteFile("/home/user/trap.bin", bin, false); err != nil {
		t.Fatalf("seed trap.bin: %v", err)
	}
	out := eval(t, sh, "run /home/user/trap.bin")
	// A trap exits with code 1 (ExitTrap) and appears in the output.
	if !strings.Contains(out, "exit=1") {
		t.Fatalf("run trap.bin want exit=1, got %q", out)
	}
	if !strings.Contains(out, "trap") {
		t.Fatalf("run trap.bin should surface trap text, got %q", out)
	}
}

func TestShellUnknownCommand(t *testing.T) {
	sh, cancel := testEnv(t)
	defer cancel()
	if out := eval(t, sh, "nosuchcmd"); !strings.Contains(out, "command not found") {
		t.Fatalf("unknown command: %q", out)
	}
}

func TestShellPsThroughBus(t *testing.T) {
	sh, cancel := testEnv(t)
	defer cancel()

	// ps uses the bus and returns a header, with zero or more processes.
	out := eval(t, sh, "ps")
	if !strings.Contains(out, "PID") || !strings.Contains(out, "NAME") {
		t.Fatalf("ps header missing: %q", out)
	}
	// The shell has no direct spawn command, but the proc module is active:
	// top also works through the same bus.
	if out := eval(t, sh, "top"); !strings.Contains(out, "GoOS TOP") {
		t.Fatalf("top: %q", out)
	}
}

func TestShellHistoryAndUptime(t *testing.T) {
	sh, cancel := testEnv(t)
	defer cancel()

	// EvalAndPrint adds commands to console history.
	eval(t, sh, "pwd")
	eval(t, sh, "echo hi")
	out := eval(t, sh, "history")
	if !strings.Contains(out, "pwd") || !strings.Contains(out, "echo hi") {
		t.Fatalf("history should list previous commands, got %q", out)
	}
	// Read uptime from /proc/uptime.
	if out := eval(t, sh, "uptime"); !strings.Contains(out, ".") {
		t.Fatalf("uptime should print seconds, got %q", out)
	}
}

func TestShellReapCommand(t *testing.T) {
	sh, cancel := testEnv(t)
	defer cancel()
	// reap uses the bus (reapall); with no zombies, it reports "reaped 0".
	out := eval(t, sh, "reap")
	if !strings.Contains(out, "reaped 0") {
		t.Fatalf("reap: %q", out)
	}
}

func TestShellRedirectAppend(t *testing.T) {
	sh, cancel := testEnv(t)
	defer cancel()

	eval(t, sh, "echo first > /home/user/log.txt")
	eval(t, sh, "echo second >> /home/user/log.txt")
	out := eval(t, sh, "cat /home/user/log.txt")
	if out != "first\nsecond\n" {
		t.Fatalf("append redirect: %q", out)
	}
}

func TestShellEvalPipelineError(t *testing.T) {
	sh, cancel := testEnv(t)
	defer cancel()
	if _, err := sh.EvalLine(context.Background(), `echo "unclosed`); err != ErrUnclosedQuote {
		t.Fatalf("unclosed quote: got %v", err)
	}
}

func TestShellDisasmAndTrace(t *testing.T) {
	sh, cancel := testEnv(t)
	defer cancel()

	bin, err := asm.Assemble("MOV R0, 42\nSYSCALL 1\nSYSCALL 3\nHLT\n")
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	if err := sh.VFS.WriteFile("/home/user/p.bin", bin, false); err != nil {
		t.Fatalf("seed p.bin: %v", err)
	}
	out := eval(t, sh, "disasm /home/user/p.bin")
	if !strings.Contains(out, "0000:  MOV R0, 42") || !strings.Contains(out, "SYSCALL 1") {
		t.Fatalf("disasm: %q", out)
	}
	out = eval(t, sh, "trace /home/user/p.bin 10")
	if !strings.Contains(out, "MOV R0, 42") || !strings.Contains(out, "halted (exit code 42)") {
		t.Fatalf("trace: %q", out)
	}
	if out := eval(t, sh, "trace /home/user/p.bin 0"); !strings.Contains(out, "error:") {
		t.Fatalf("trace with zero steps should error, got %q", out)
	}
}

func TestShellDebugREPL(t *testing.T) {
	sh, cancel := testEnv(t)
	defer cancel()

	bin, err := asm.Assemble("MOV R0, 42\nSYSCALL 1\nSYSCALL 3\nHLT\n")
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	if err := sh.VFS.WriteFile("/home/user/prog.bin", bin, false); err != nil {
		t.Fatalf("seed prog.bin: %v", err)
	}
	script := strings.Join([]string{
		"debug /home/user/prog.bin",
		"break 9",
		"continue",
		"regs",
		"step",
		"mem 0 4",
		"disasm 0 2",
		"quit",
	}, "\n") + "\n"
	RunREPL(context.Background(), sh, bufio.NewReader(strings.NewReader(script)))

	got := sh.TTY.Console(0).Buf.String()
	wants := []string{
		"--- DEBUG /home/user/prog.bin",
		"(dbg) ",
		"breakpoint at 0x0009",
		"R0=42",
		`out: "42\n"`,
		"0000: 02 00 00 00",
		"0009:  SYSCALL 1",
	}
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Fatalf("console missing %q:\n%s", want, got)
		}
	}
}

func TestShellBackgroundEcho(t *testing.T) {
	sh, cancel := testEnv(t)
	defer cancel()
	// A background command returns immediately with "[bg] started".
	out := eval(t, sh, "echo bg-test &")
	if out != "[bg] started\n" {
		t.Fatalf("bg echo: %q", out)
	}
	// Its output is delivered to the console once it finishes.
	sh.Wait()
	if got := sh.TTY.Console(0).Buf.String(); !strings.Contains(got, "bg-test\n") {
		t.Fatalf("background output missing from console, got %q", got)
	}
}

func TestShellBackgroundIsolatedState(t *testing.T) {
	sh, cancel := testEnv(t)
	defer cancel()

	out := eval(t, sh, "cd /tmp | pwd &")
	if out != "[bg] started\n" {
		t.Fatalf("bg pipeline: %q", out)
	}
	sh.Wait()
	// The background subshell changed its own cwd; the foreground console did not.
	if got := eval(t, sh, "pwd"); got != "/home/user\n" {
		t.Fatalf("foreground cwd changed: %q", got)
	}
	if got := sh.TTY.Console(0).Buf.String(); !strings.Contains(got, "/tmp\n") {
		t.Fatalf("background pwd output missing, got %q", got)
	}
	jobs := eval(t, sh, "jobs")
	if !strings.Contains(jobs, "DONE") || !strings.Contains(jobs, "cd /tmp | pwd &") {
		t.Fatalf("jobs should list completed pipeline, got %q", jobs)
	}
}

func TestShellBackgroundErrorDelivered(t *testing.T) {
	sh, cancel := testEnv(t)
	defer cancel()

	if out := eval(t, sh, "cd /no/such/dir &"); out != "[bg] started\n" {
		t.Fatalf("bg error cmd: %q", out)
	}
	sh.Wait()
	if got := sh.TTY.Console(0).Buf.String(); !strings.Contains(got, "error:") {
		t.Fatalf("background error missing from console, got %q", got)
	}
}

func TestShellRunTimeout(t *testing.T) {
	sh, cancel := testEnv(t)
	defer cancel()

	// The infinite JMP 0 loop must be killed on timeout and return an error.
	bin, err := asm.Assemble("loop:\nJMP loop\n")
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	if err := sh.VFS.WriteFile("/home/user/loop.bin", bin, false); err != nil {
		t.Fatalf("seed loop.bin: %v", err)
	}
	start := time.Now()
	out := eval(t, sh, "run /home/user/loop.bin")
	elapsed := time.Since(start)
	if !strings.Contains(out, "timeout") {
		t.Fatalf("run loop.bin should time out, got %q", out)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("timeout took too long: %v", elapsed)
	}
}
