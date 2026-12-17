# GoOS

GoOS is a self-contained operating-system simulator written in Go. It combines
a message-based microkernel, a virtual machine, a virtual filesystem, a
round-robin process scheduler, virtual terminals, and an interactive shell.
The project has no third-party dependencies.

> GoOS is a simulator, not a bootable operating system. It runs as a host
> process and does not provide hardware isolation or security boundaries.

## Requirements

- Go 1.26.8 or newer
- Linux, macOS, FreeBSD, OpenBSD, or NetBSD

The raw terminal implementation is provided for Linux and BSD-family systems.
Windows is not currently supported.

## Build and run

```sh
git clone https://github.com/solid-spoon/goos.git
cd goos
go run .
```

Or build a standalone executable:

```sh
go build -o goos .
./goos
```

The simulator stores its virtual filesystem in `disk.img` in the current
working directory. This file is local runtime state and is ignored by Git.
The sample programs are initialized automatically on startup.

## Architecture

All communication between services goes through the kernel message bus. Shell
filesystem and process operations use `kernel.Call` and `kernel.Cast`.

| Package | Responsibility |
|---------|----------------|
| `internal/kernel` | Message bus, module supervision and event pub/sub |
| `internal/vm` | Virtual CPU with 8 registers, 64 KiB RAM, 19 opcodes and syscalls |
| `internal/asm` | Two-pass assembler with labels, CALL/RET, data directives and disassembler |
| `internal/dbg` | Interactive VM debugger with breakpoints, memory dump and tracing |
| `internal/vfs` | In-memory filesystem, `/proc` files and disk-image persistence |
| `internal/proc` | Process table, round-robin scheduler and zombie cleanup |
| `internal/tty` | Three virtual consoles and host terminal handling |
| `internal/shell` | Command parser, pipelines, redirection and interactive shell |

## Shell commands

| Command | Description |
|---------|-------------|
| `help` | List available commands |
| `clear` | Clear the active console |
| `echo <text>` | Print text |
| `pwd` | Print the working directory |
| `cd <dir>` / `cd -` | Change directory |
| `ls [<dir>]` | List a directory |
| `cat <file>` | Print a file |
| `mkdir <dir>` | Create a directory |
| `rm <path>` | Remove a file or empty directory |
| `cp <src> <dst>` | Copy a file |
| `echo > <file>` / `>>` | Redirect output (overwrite/append) |
| `cmd1 \| cmd2` | Pipe output between commands |
| `cmd &` | Run a command in the background |
| `asm <file>` | Assemble source to `.bin` |
| `disasm <file>` | Disassemble a GoOS `.bin` file |
| `trace <file> [steps]` | Execute a `.bin` file and print an instruction trace |
| `debug <file>` | Open the interactive VM debugger (REPL only) |
| `run <file>` | Execute an assembled program |
| `edit <file>` | Open the line-oriented text editor |
| `ps` / `top` | Show processes / live process view |
| `jobs` | List background shell pipelines |
| `kill <pid>` | Terminate a process |
| `grep [-v] <pat>` | Filter lines |
| `wc [-l \| -w \| -c]` | Count lines, words or bytes |
| `history` | Show command history |
| `fg <pid>` | Bring a background process to the foreground |
| `reap` | Remove zombie processes |
| `uptime` | Show system uptime |
| `sync` | Save the virtual disk image |
| `shutdown` | Save and exit |

## VM, assembly and debugger

Each process has 8 32-bit registers (`R0..R7`), 64 KiB of RAM, a downward-growing
stack at the top of RAM, and `ZF`/`CF` flags. Instructions include `MOV`, `LOAD`,
`STORE`, `ADD`, `SUB`, `MUL`, `CMP`, `JMP`, `JE`, `JNE`, `CALL`, `RET`, `PUSH`,
`POP`, `SYSCALL` and `HLT`. `CALL` pushes the return address onto the stack and
`RET` pops it.

Data directives `.byte`, `.word`, `.ascii`, `.asciz` and `.space` append data after
the code. Labels resolve to absolute RAM addresses, so a program can load a data
address with `MOV R0, msg` before calling `SYSCALL 4`.

| System call | Effect |
|-------------|--------|
| `SYSCALL 1` | Print `R0` as a decimal number followed by a newline |
| `SYSCALL 2` | Print `R0` as a single character |
| `SYSCALL 3` | Exit the process with `R0` as its exit code |
| `SYSCALL 4` | Print the NUL-terminated string at RAM address `R0` |
| `SYSCALL 5` | Yield the remaining quantum to the scheduler |

The interactive debugger (`debug prog.bin`) supports `step [n]`, `continue [limit]`,
`break <addr>`, `unbreak <addr>`, `regs`, `mem <addr> [len]`, `disasm [addr] [count]`,
`help` and `quit`.

## Development

Run the checks used in CI:

```sh
gofmt -l .
go vet ./...
go build ./...
go test -race ./...
```

Cross-compile checks for supported terminal implementations:

```sh
GOOS=darwin GOARCH=arm64 go build ./...
GOOS=darwin GOARCH=amd64 go build ./...
GOOS=freebsd go build ./...
```

## License

This project is licensed under the [Apache License 2.0](LICENSE).
