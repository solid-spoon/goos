// Package kernel implements the GoOS microkernel: a module registry, per-module
// mailboxes, a supervisor that restarts panicked modules, and a system event
// bus (pub/sub). Modules communicate exclusively through messages.
package kernel

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// MsgKind identifies the kind of message.
type MsgKind int

const (
	// MsgCall is a synchronous request that requires a reply.
	MsgCall MsgKind = iota
	// MsgCast is an asynchronous notification without a reply.
	MsgCast
	// MsgEvent is an event broadcast to subscribers of a topic.
	MsgEvent
)

// Message is a generic envelope for inter-module communication.
type Message struct {
	Kind    MsgKind
	From    string
	Target  string
	Action  string
	Payload any
	Reply   chan Reply
}

// Reply is the response to a MsgCall.
type Reply struct {
	Data any
	Err  error
}

// Module is a service managed by the kernel.
type Module interface {
	Name() string
	Run(ctx context.Context, k *Kernel, in <-chan Message) error
}

type subEntry struct {
	id int
	ch chan Message
}

// Kernel is the microkernel, with a module registry, mailboxes, supervisor, and event bus.
type Kernel struct {
	mu      sync.RWMutex
	modules map[string]Module
	inboxes map[string]chan Message
	subs    map[string][]subEntry
	nextSub int
	wg      sync.WaitGroup
}

// NewKernel creates an empty kernel.
func NewKernel() *Kernel {
	return &Kernel{
		modules: make(map[string]Module),
		inboxes: make(map[string]chan Message),
		subs:    make(map[string][]subEntry),
	}
}

// Register starts a module under the kernel supervisor.
func (k *Kernel) Register(ctx context.Context, m Module) {
	name := m.Name()
	in := make(chan Message, 64)

	k.mu.Lock()
	k.modules[name] = m
	k.inboxes[name] = in
	k.mu.Unlock()

	k.wg.Add(1)
	go k.supervise(ctx, name, in)
}

// supervise restarts a module after a panic, with a 150 ms cooldown.
func (k *Kernel) supervise(ctx context.Context, name string, in chan Message) {
	defer k.wg.Done()
	for {
		if ctx.Err() != nil {
			return
		}
		k.mu.RLock()
		m := k.modules[name]
		k.mu.RUnlock()
		if m == nil {
			return
		}

		panicErr := k.runModuleOnce(ctx, m, in)
		if ctx.Err() != nil {
			return
		}
		if panicErr != nil {
			k.Publish("kernel.panic", map[string]any{"module": name, "err": panicErr.Error()})
			select {
			case <-ctx.Done():
				return
			case <-time.After(150 * time.Millisecond):
			}
		} else {
			return
		}
	}
}

func (k *Kernel) runModuleOnce(ctx context.Context, m Module, in <-chan Message) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic in %s: %v", m.Name(), r)
		}
	}()
	return m.Run(ctx, k, in)
}

// Cast sends an asynchronous message to the target module mailbox.
func (k *Kernel) Cast(from, target, action string, payload any) error {
	k.mu.RLock()
	in, ok := k.inboxes[target]
	k.mu.RUnlock()
	if !ok {
		return fmt.Errorf("service %q not found", target)
	}
	msg := Message{Kind: MsgCast, From: from, Target: target, Action: action, Payload: payload}
	select {
	case in <- msg:
		return nil
	default:
		return fmt.Errorf("service %q inbox full", target)
	}
}

// Call sends a synchronous request to the target module and waits for its reply or context cancellation.
func (k *Kernel) Call(ctx context.Context, from, target, action string, payload any) (any, error) {
	k.mu.RLock()
	in, ok := k.inboxes[target]
	k.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("service %q not found", target)
	}
	repCh := make(chan Reply, 1)
	msg := Message{Kind: MsgCall, From: from, Target: target, Action: action, Payload: payload, Reply: repCh}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case in <- msg:
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case rep := <-repCh:
		return rep.Data, rep.Err
	}
}

// Subscribe registers a channel for a topic and returns an unsubscribe function.
// Messages are dropped when the buffer is full so publishers never block.
func (k *Kernel) Subscribe(topic string, buf int) (<-chan Message, func()) {
	if buf <= 0 {
		buf = 16
	}
	ch := make(chan Message, buf)
	k.mu.Lock()
	k.nextSub++
	id := k.nextSub
	k.subs[topic] = append(k.subs[topic], subEntry{id: id, ch: ch})
	k.mu.Unlock()

	var once sync.Once

	unsub := func() {
		once.Do(func() {
			k.mu.Lock()
			defer k.mu.Unlock()
			list := k.subs[topic]
			for i, item := range list {
				if item.id == id {
					k.subs[topic] = append(list[:i], list[i+1:]...)
					close(item.ch)
					return
				}
			}
		})
	}
	return ch, unsub
}

// Publish broadcasts an event to all topic subscribers without blocking.
// Sends happen under the read lock so unsubscribe cannot close a channel
// concurrently with a send.
func (k *Kernel) Publish(topic string, payload any) {
	msg := Message{Kind: MsgEvent, Action: topic, Payload: payload}
	k.mu.RLock()
	defer k.mu.RUnlock()
	for _, item := range k.subs[topic] {
		select {
		case item.ch <- msg:
		default:
		}
	}
}

// Wait blocks until all module supervisors have exited.
func (k *Kernel) Wait() {
	k.wg.Wait()
}

// ReplyOK sends a successful MsgCall reply; it is safe when Reply is nil.
func ReplyOK(msg Message, data any) {
	if msg.Reply != nil {
		msg.Reply <- Reply{Data: data}
	}
}

// ReplyErr sends an error reply to MsgCall; it is safe when Reply is nil.
func ReplyErr(msg Message, err error) {
	if msg.Reply != nil {
		msg.Reply <- Reply{Err: err}
	}
}

// System event topics.
const (
	TopicKernelPanic = "kernel.panic"
	TopicProcSpawn   = "proc.spawn"
	TopicProcExit    = "proc.exit"
)
