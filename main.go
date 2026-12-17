// Command goos is the entry point for the GoOS microkernel simulator.
//
// It assembles the system from the microkernel message bus, vfs/proc modules,
// virtual terminals, and the user shell. All inter-module communication
// uses the kernel Call, Cast, and Subscribe APIs.
package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/solid-spoon/goos/internal/asm"
	"github.com/solid-spoon/goos/internal/kernel"
	"github.com/solid-spoon/goos/internal/proc"
	"github.com/solid-spoon/goos/internal/shell"
	"github.com/solid-spoon/goos/internal/tty"
	"github.com/solid-spoon/goos/internal/vfs"
)

var bootTime = time.Now()

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	raw := tty.EnterRawMode()
	defer raw.Restore()

	k := kernel.NewKernel()

	vfsSvc, loadErr := vfs.NewVFSService("disk.img")
	procSvc := proc.NewProcService()
	vfsSvc.SetProcSource(procSvc)
	vfsSvc.SetBootTime(bootTime)

	ttyMgr := tty.NewTTYManager(os.Stdout)

	// Register modules with the kernel supervisor.
	k.Register(ctx, vfsSvc)
	k.Register(ctx, procSvc)

	// Preserve a corrupt disk image, report the error, and continue in memory.
	if loadErr != nil {
		fmt.Fprintf(os.Stderr, "goos: warning: %v\n", loadErr)
	}

	// Add the sample source and assembled binary to the VFS.
	if bin, err := asm.Assemble(shell.SampleDemoASM); err == nil {
		vfsSvc.InitSamplePrograms(shell.SampleDemoASM, bin)
	}

	// Start the background counter process through the bus; Call returns its PID.
	if bin, err := asm.Assemble("MOV R0, 42\nSYSCALL 1\nHLT\n"); err == nil {
		if dec, err := asm.DecodeBinary(bin); err == nil {
			_, _ = k.Call(ctx, "kernel", "proc", "spawn", map[string]any{
				"ppid": 0, "name": "initd", "tty": "tty1", "code": dec,
			})
		}
	}

	// Reap stale zombies after the grace period, allowing parents time to
	// collect process output while keeping the process table bounded.
	go func() {
		t := time.NewTicker(500 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				procSvc.ReapStale(shell.ReapGrace)
			}
		}
	}()

	// Subscribe to system events: log kernel.panic to stderr,
	// and keep proc.exit on the bus to demonstrate pub/sub.
	if ch, unsub := k.Subscribe(kernel.TopicKernelPanic, 4); ch != nil {
		defer unsub()
		go func() {
			for msg := range ch {
				if p, ok := msg.Payload.(map[string]any); ok {
					fmt.Fprintf(os.Stderr, "kernel panic: module=%s err=%v\n", p["module"], p["err"])
				}
			}
		}()
	}
	if ch, unsub := k.Subscribe(kernel.TopicProcExit, 4); ch != nil {
		defer unsub()
		go func() {
			for range ch {
			}
		}()
	}

	sh := shell.NewEnv(k, vfsSvc, ttyMgr, stop)
	repl := &shell.ShellEnv{Env: *sh, TTYIdx: 0}

	ttyMgr.Switch(0)
	if motd, err := vfsSvc.ReadFile("/etc/motd"); err == nil {
		ttyMgr.WriteConsole(0, string(motd))
	} else {
		ttyMgr.WriteConsole(0, "goos\n")
	}

	shell.RunREPL(ctx, repl, bufio.NewReader(os.Stdin))
	// Let canceled background pipelines finish before persisting the disk.
	repl.Wait()

	// Gracefully save the disk, restore the terminal, and wait for modules.
	_ = vfsSvc.SaveImage()
	raw.Restore()
	stop()
	k.Wait()
}
