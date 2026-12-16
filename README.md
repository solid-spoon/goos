# GoOS — Go-based Microkernel OS Simulator

A self-contained OS simulator written in Go: microkernel with message bus,
virtual filesystem, round-robin process scheduler, virtual terminals, and a
user shell. No external dependencies.

## Quick Start

```bash
go build -o goos .
./goos
```

Cross-compile targets (termios build-tags validated):

```bash
GOOS=darwin GOARCH=arm64 go build ./...
GOOS=darwin GOARCH=amd64 go build ./...
GOOS=freebsd           go build ./...
```

## Architecture

```
main.go                         # bootstrap: kernel, vfs, proc, tty, shell REPL
internal/
  kernel/kernel.go              # message bus (Call/Cast/Subscribe/Publish),
                                # supervisor with panic recovery and restart
  vm/cpu.go                     # CPU: 17 opcodes, 64 KB RAM, trap on invalid
                                # register/address, stack overflow detection
  asm/assembler.go              # 2-pass assembler with label support,
                                # pass-1 register validation, DecodeBinary
  vfs/vfs.go                    # VNode tree, /proc files, disk image (GOOSIMG1),
                                # corrupt image → rename to .corrupt + error
  proc/proc.go                  # PCB with ZOMBIE states + exit codes,
                                # round-robin scheduler, MaxProcs=256,
                                # Reap/ReapAll/ReapStale(grace)
  tty/tty.go                    # 3 virtual consoles, append-only WriteConsole,
                                # host-only WriteHost, CRLF normalization
  tty/termios_linux.go          # raw-mode ioctl constants (Linux)
  tty/termios_bsd.go            # raw-mode ioctl constants (macOS/BSD)
  shell/parser.go               # ParsePipeline: pipes, redirects, quotes, escapes
  shell/utils.go                # expandVars, resolvePath, grep, wc, splitLines
  shell/shell.go                # EvalLine/execStage, waitProcess, REPL
```

All inter-module communication goes through the kernel message bus. The shell
routes every vfs/proc operation via `kernel.Call` / `kernel.Cast`.

## Shell Commands

| Command | Description |
|---------|-------------|
| `echo <text>` | Print text |
| `pwd` | Print working directory |
| `cd <dir>` / `cd -` | Change directory (with OLDPWD) |
| `ls [<dir>]` | List directory |
| `cat <file>` | Print file |
| `mkdir <dir>` | Create directory |
| `rm <path>` | Remove file or empty directory |
| `cp <src> <dst>` | Copy file |
| `echo > <file>` / `>>` | Redirect stdout (write/append) |
| `cmd1 \| cmd2` | Pipe |
| `cmd &` | Background execution |
| `asm <file>` | Assemble source to `.bin` |
| `run <file>` | Execute assembled binary |
| `ps` / `top` | Process list / live view |
| `grep [-v] <pat>` | Filter lines |
| `wc [-l \| -w \| -c]` | Line/word/byte count |
| `history` | Command history |
| `fg <pid>` | Bring background job to foreground |
| `reap` | Reap zombie processes |
| `uptime` | System uptime |
| `sync` | Persist disk image |
| `shutdown` | Save and exit |

## Testing

```bash
go vet ./...
go build ./...
go test -race ./...
```

114 unit tests across 7 packages (asm, vm, vfs, proc, kernel, tty, shell).

## License

Apache-2.0
