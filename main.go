// Command goos — точка входа микро-ОС GoOS.
//
// Собирает систему: микроядро (шина сообщений), модули vfs/proc,
// виртуальные терминалы и пользовательский шелл. Всё межмодульное
// взаимодействие идёт через Call/Cast/Subscribe kernel.
package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"goos/internal/asm"
	"goos/internal/kernel"
	"goos/internal/proc"
	"goos/internal/shell"
	"goos/internal/tty"
	"goos/internal/vfs"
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

	// Регистрация модулей под супервизором ядра.
	k.Register(ctx, vfsSvc)
	k.Register(ctx, procSvc)

	// Повреждённый диск не затирается: предупреждаем и работаем в memory.
	if loadErr != nil {
		fmt.Fprintf(os.Stderr, "goos: warning: %v\n", loadErr)
	}

	// Демо-контент VFS (исходник + собранный бинарник).
	if bin, err := asm.Assemble(shell.SampleDemoASM); err == nil {
		vfsSvc.InitSamplePrograms(shell.SampleDemoASM, bin)
	}

	// Стартовый фоновый демон-счётчик через шину (Call — нужен PID/результат).
	if bin, err := asm.Assemble("MOV R0, 42\nSYSCALL 1\nHLT\n"); err == nil {
		if dec, err := asm.DecodeBinary(bin); err == nil {
			_, _ = k.Call(ctx, "kernel", "proc", "spawn", map[string]any{
				"ppid": 0, "name": "initd", "tty": "tty1", "code": dec,
			})
		}
	}

	// Демон-сборщик зомби: reap'ит зомби старше grace (чтобы родитель успел
	// прочитать вывод), не давая таблице расти бесконечно.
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

	// Подписка на системные события: kernel.panic логируется на stderr,
	// proc.exit — живёт в шине (демонстрация рабочего pub/sub).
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

	// Graceful shutdown: сохраняем диск, восстанавливаем терминал, ждём модули.
	_ = vfsSvc.SaveImage()
	raw.Restore()
	stop()
	k.Wait()
}
