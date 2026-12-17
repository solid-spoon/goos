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
| `internal/vm` | Virtual CPU with 8 registers, 64 KiB RAM and 17 opcodes |
| `internal/asm` | Two-pass assembler with label support |
| `internal/vfs` | In-memory filesystem, `/proc` files and disk-image persistence |
| `internal/proc` | Process table, round-robin scheduler and zombie cleanup |
| `internal/tty` | Three virtual consoles and host terminal handling |
| `internal/shell` | Command parser, pipelines, redirection and interactive shell |

## Shell commands

| Command | Description |
|---------|-------------|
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
| `run <file>` | Execute an assembled program |
| `ps` / `top` | Show processes / live process view |
| `jobs` | List background shell pipelines |
| `grep [-v] <pat>` | Filter lines |
| `wc [-l \| -w \| -c]` | Count lines, words or bytes |
| `history` | Show command history |
| `fg <pid>` | Bring a background process to the foreground |
| `reap` | Remove zombie processes |
| `uptime` | Show system uptime |
| `sync` | Save the virtual disk image |
| `shutdown` | Save and exit |

## Development

Run the checks used in CI:

```sh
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
