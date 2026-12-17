package kernel

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// echoModule is a stub module that replies "pong" to "ping",
// returns an error for "fail", and echoes the payload for "echo".
type echoModule struct{}

func (echoModule) Name() string { return "echo" }

func (echoModule) Run(ctx context.Context, k *Kernel, in <-chan Message) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case msg := <-in:
			switch msg.Action {
			case "ping":
				ReplyOK(msg, "pong")
			case "fail":
				ReplyErr(msg, errors.New("boom"))
			case "echo":
				ReplyOK(msg, msg.Payload)
			default:
				ReplyErr(msg, errors.New("unknown action"))
			}
		}
	}
}

// silentModule receives Call messages and never replies, for context cancellation tests.
type silentModule struct{}

func (silentModule) Name() string { return "silent" }

func (silentModule) Run(ctx context.Context, k *Kernel, in <-chan Message) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-in:
			// Ignore the message without replying.
		}
	}
}

func TestCallRoundTrip(t *testing.T) {
	k := NewKernel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	k.Register(ctx, echoModule{})

	rep, err := k.Call(ctx, "test", "echo", "ping", nil)
	if err != nil {
		t.Fatalf("Call failed: %v", err)
	}
	if s, _ := rep.(string); s != "pong" {
		t.Fatalf("want pong, got %v", rep)
	}
}

func TestCallErrorPropagates(t *testing.T) {
	k := NewKernel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	k.Register(ctx, echoModule{})

	_, err := k.Call(ctx, "test", "echo", "fail", nil)
	if err == nil || err.Error() != "boom" {
		t.Fatalf("want 'boom', got %v", err)
	}
}

func TestCallUnknownService(t *testing.T) {
	k := NewKernel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := k.Call(ctx, "test", "nosuch", "ping", nil); err == nil {
		t.Fatal("Call to unknown service must return error")
	}
}

func TestCastAndUnknownTarget(t *testing.T) {
	k := NewKernel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	k.Register(ctx, echoModule{})

	// Cast to an existing module is fire-and-forget and succeeds.
	if err := k.Cast("test", "echo", "ping", nil); err != nil {
		t.Fatalf("Cast: %v", err)
	}
	// Cast to a nonexistent module returns an error.
	if err := k.Cast("test", "nosuch", "ping", nil); err == nil {
		t.Fatal("Cast to unknown service must return error")
	}
}

func TestCallContextCancel(t *testing.T) {
	k := NewKernel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	k.Register(ctx, silentModule{})

	// The module does not reply; context cancellation unblocks Call.
	cctx, ccancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		_, _ = k.Call(cctx, "test", "silent", "block", nil)
		close(done)
	}()
	time.Sleep(20 * time.Millisecond)
	ccancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Call did not return after ctx cancel")
	}
}

func TestSubscribePublish(t *testing.T) {
	k := NewKernel()
	ch, unsub := k.Subscribe("test.topic", 4)
	defer unsub()

	k.Publish("test.topic", "event-1")
	k.Publish("test.topic", "event-2")

	got := map[string]bool{}
	deadline := time.After(2 * time.Second)
	for len(got) < 2 {
		select {
		case msg := <-ch:
			s, _ := msg.Payload.(string)
			got[s] = true
		case <-deadline:
			t.Fatalf("timed out waiting for events, got %v", got)
		}
	}
	if !got["event-1"] || !got["event-2"] {
		t.Fatalf("missing events: %v", got)
	}
}

func TestUnsubscribeStopsDelivery(t *testing.T) {
	k := NewKernel()
	ch1, unsub1 := k.Subscribe("test.topic2", 4)
	ch2, unsub2 := k.Subscribe("test.topic2", 4)
	defer unsub2()

	unsub1() // ch1 has been unsubscribed and closed

	k.Publish("test.topic2", "late")
	// Delivery to an active subscriber succeeds.
	select {
	case msg := <-ch2:
		if s, _ := msg.Payload.(string); s != "late" {
			t.Fatalf("ch2 want 'late', got %v", msg.Payload)
		}
	case <-time.After(time.Second):
		t.Fatal("ch2 did not receive event")
	}
	// Unsubscribed channels receive no messages; len is safe on a closed channel.
	time.Sleep(50 * time.Millisecond)
	if n := len(ch1); n != 0 {
		t.Fatalf("unsubscribed channel received %d message(s)", n)
	}
}

func TestPublishUnsubscribeConcurrent(t *testing.T) {
	k := NewKernel()
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		ch, unsub := k.Subscribe("race.topic", 1)
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				k.Publish("race.topic", "event")
			}
		}()
		go func() {
			defer wg.Done()
			unsub()
			unsub() // unsubscribe must be idempotent
			for range ch {
			}
		}()
	}
	wg.Wait()
}

// panicModule panics in Run; the supervisor should restart it.
type panicModule struct{ panics atomic.Int32 }

func (m *panicModule) Name() string { return "panicky" }

func (m *panicModule) Run(ctx context.Context, k *Kernel, in <-chan Message) error {
	m.panics.Add(1)
	panic("kaboom")
}

func TestSupervisorRestartsPanickedModule(t *testing.T) {
	k := NewKernel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := &panicModule{}
	k.Register(ctx, m)

	// The supervisor catches the panic and restarts the module at least once.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if m.panics.Load() >= 2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("module was not restarted after panic (runs=%d)", m.panics.Load())
}

func TestPanicTopicPublished(t *testing.T) {
	k := NewKernel()
	ch, unsub := k.Subscribe(TopicKernelPanic, 4)
	defer unsub()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := &panicModule{}
	k.Register(ctx, m)

	select {
	case msg := <-ch:
		if msg.Action != TopicKernelPanic {
			t.Fatalf("want action %q, got %q", TopicKernelPanic, msg.Action)
		}
		payload, _ := msg.Payload.(map[string]any)
		if payload["module"] != "panicky" {
			t.Fatalf("panic event missing module name: %v", payload)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no kernel.panic event published")
	}
}

func TestReplyToNilChannelSafe(t *testing.T) {
	// ReplyOK and ReplyErr must not panic when Reply is nil (as with Cast messages).
	msg := Message{Kind: MsgCast, Action: "x"}
	ReplyOK(msg, nil)
	ReplyErr(msg, errors.New("ignored"))
}

func TestTopicConstants(t *testing.T) {
	if TopicKernelPanic != "kernel.panic" {
		t.Fatalf("TopicKernelPanic = %q", TopicKernelPanic)
	}
	if TopicProcExit != "proc.exit" {
		t.Fatalf("TopicProcExit = %q", TopicProcExit)
	}
	if TopicProcSpawn != "proc.spawn" {
		t.Fatalf("TopicProcSpawn = %q", TopicProcSpawn)
	}
}
