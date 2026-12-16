package proc

import (
	"context"
	"strings"
	"testing"
	"time"

	"goos/internal/kernel"
	"goos/internal/vm"
)

func TestBusSpawnOutputExitReap(t *testing.T) {
	k := kernel.NewKernel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	p := NewProcService()
	k.Register(ctx, p)

	// Спавним через шину (Call — нужен PID).
	rep, err := k.Call(ctx, "test", "proc", "spawn", map[string]any{
		"ppid": 1, "name": "hltprog", "tty": "tty1", "code": []byte{vm.OpHLT},
	})
	if err != nil {
		t.Fatalf("spawn via bus: %v", err)
	}
	pid, _ := rep.(int)
	if pid == 0 {
		t.Fatal("spawn returned pid 0")
	}

	// Ждём завершения: планировщик тикает каждые 10 мс, HLT — сразу.
	deadline := time.Now().Add(3 * time.Second)
	var exitCode int
	for time.Now().Before(deadline) {
		exitRep, err := k.Call(ctx, "test", "proc", "exit", pid)
		if err != nil {
			t.Fatalf("exit via bus: %v", err)
		}
		exitCode, _ = exitRep.(int)
		if exitCode != -1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if exitCode != ExitOK {
		t.Fatalf("exit code want ExitOK(0), got %d", exitCode)
	}

	// Reap через шину.
	reapRep, err := k.Call(ctx, "test", "proc", "reap", pid)
	if err != nil {
		t.Fatalf("reap via bus: %v", err)
	}
	if code, _ := reapRep.(int); code != ExitOK {
		t.Fatalf("reap want exit 0, got %v", reapRep)
	}
	// После reap процесс исчезает из таблицы.
	psRep, err := k.Call(ctx, "test", "proc", "ps", nil)
	if err != nil {
		t.Fatalf("ps via bus: %v", err)
	}
	snaps, _ := psRep.([]ProcInfo)
	for _, s := range snaps {
		if s.PID == pid {
			t.Fatalf("reaped pid %d still in table", pid)
		}
	}
}

func TestBusKillAction(t *testing.T) {
	k := kernel.NewKernel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	p := NewProcService()
	k.Register(ctx, p)

	// Бесконечный цикл: JMP 0 (опкод 0x20 + адрес 0).
	code := []byte{vm.OpJMP, 0, 0, 0, 0}
	rep, err := k.Call(ctx, "test", "proc", "spawn", map[string]any{
		"ppid": 1, "name": "looper", "tty": "tty1", "code": code,
	})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	pid, _ := rep.(int)

	// Kill через Cast.
	if err := k.Cast("test", "proc", "kill", pid); err != nil {
		t.Fatalf("kill cast: %v", err)
	}
	// Ждём перехода в ZOMBIE с кодом ExitKill.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		exitRep, _ := k.Call(ctx, "test", "proc", "exit", pid)
		if code, _ := exitRep.(int); code == ExitKill {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("process did not transition to ExitKill after kill")
}

func TestBusUnknownActionErrors(t *testing.T) {
	k := kernel.NewKernel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	k.Register(ctx, NewProcService())

	if _, err := k.Call(ctx, "test", "proc", "bogus", nil); err == nil {
		t.Fatal("unknown proc action should return error via bus")
	}
}

func TestBusSpawnOversizedFails(t *testing.T) {
	k := kernel.NewKernel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	k.Register(ctx, NewProcService())

	_, err := k.Call(ctx, "test", "proc", "spawn", map[string]any{
		"ppid": 0, "name": "big", "tty": "tty1", "code": make([]byte, vm.RAMSize),
	})
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("oversized spawn should fail with 'too large', got %v", err)
	}
}

func TestProcExitEventPublished(t *testing.T) {
	k := kernel.NewKernel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ch, unsub := k.Subscribe(kernel.TopicProcExit, 4)
	defer unsub()

	p := NewProcService()
	k.Register(ctx, p)

	if _, err := k.Call(ctx, "test", "proc", "spawn", map[string]any{
		"ppid": 0, "name": "exiter", "tty": "tty1", "code": []byte{vm.OpHLT},
	}); err != nil {
		t.Fatalf("spawn: %v", err)
	}

	// Ждём событие proc.exit.
	select {
	case msg := <-ch:
		payload, _ := msg.Payload.(map[string]any)
		if payload["name"] != "exiter" {
			t.Fatalf("proc.exit payload name want exiter, got %v", payload["name"])
		}
		if _, ok := payload["pid"]; !ok {
			t.Fatalf("proc.exit payload missing pid: %v", payload)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no proc.exit event published")
	}
}

func TestProcModuleRunReturnsOnCancel(t *testing.T) {
	k := kernel.NewKernel()
	ctx, cancel := context.WithCancel(context.Background())
	p := NewProcService()
	k.Register(ctx, p)

	// Run модуля — вечный цикл; отменяем ctx, модуль должен завершиться.
	runDone := make(chan error, 1)
	go func() {
		// Прямой запуск Run с пустым inbox — только для проверки ctx-отмены.
		in := make(chan kernel.Message)
		runDone <- p.Run(ctx, k, in)
	}()
	time.Sleep(30 * time.Millisecond)
	cancel()
	select {
	case err := <-runDone:
		if err == nil || !strings.Contains(err.Error(), "canceled") {
			t.Fatalf("Run should return ctx.Err, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("proc Run did not return after ctx cancel")
	}
}
