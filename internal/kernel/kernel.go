// Package kernel реализует микроядро GoOS: реестр модулей, per-module
// почтовые ящики, супервизор с перезапуском после паники и шину системных
// событий (pub/sub). Все межмодульное взаимодействие идёт через сообщения.
package kernel

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// MsgKind — тип сообщения.
type MsgKind int

const (
	// MsgCall — синхронный запрос с обязательным ответом.
	MsgCall MsgKind = iota
	// MsgCast — асинхронное уведомление без ответа.
	MsgCast
	// MsgEvent — событие, broadcast по теме подписчикам.
	MsgEvent
)

// Message — универсальная конверт между модулями.
type Message struct {
	Kind    MsgKind
	From    string
	Target  string
	Action  string
	Payload any
	Reply   chan Reply
}

// Reply — ответ на MsgCall.
type Reply struct {
	Data any
	Err  error
}

// Module — сервис, работающий под управлением ядра.
type Module interface {
	Name() string
	Run(ctx context.Context, k *Kernel, in <-chan Message) error
}

type subEntry struct {
	id int
	ch chan Message
}

// Kernel — микроядро: реестр модулей, ящики, супервизор, шина событий.
type Kernel struct {
	mu      sync.RWMutex
	modules map[string]Module
	inboxes map[string]chan Message
	subs    map[string][]subEntry
	nextSub int
	wg      sync.WaitGroup
}

// NewKernel создаёт пустое ядро.
func NewKernel() *Kernel {
	return &Kernel{
		modules: make(map[string]Module),
		inboxes: make(map[string]chan Message),
		subs:    make(map[string][]subEntry),
	}
}

// Register запускает модуль под супервизором ядра.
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

// supervise перезапускает модуль после паники (с cooldown 150 мс).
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

// Cast отправляет асинхронное сообщение в ящик модуля target (без ответа).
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

// Call отправляет синхронный запрос модулю target и ждёт ответа (с ctx).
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

// Subscribe подписывает канал на тему; возвращает канал и функцию отписки.
// Сообщения бросаются при переполнении буфера (не блокируя издателя).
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

	unsub := func() {
		k.mu.Lock()
		list := k.subs[topic]
		for i, item := range list {
			if item.id == id {
				k.subs[topic] = append(list[:i], list[i+1:]...)
				close(item.ch)
				break
			}
		}
		k.mu.Unlock()
	}
	return ch, unsub
}

// Publish рассылает событие всем подписчикам темы (non-blocking).
func (k *Kernel) Publish(topic string, payload any) {
	k.mu.RLock()
	list := append([]subEntry(nil), k.subs[topic]...)
	k.mu.RUnlock()

	msg := Message{Kind: MsgEvent, Action: topic, Payload: payload}
	for _, item := range list {
		select {
		case item.ch <- msg:
		default:
		}
	}
}

// Wait ждёт завершения всех супервизоров модулей.
func (k *Kernel) Wait() {
	k.wg.Wait()
}

// ReplyOK отправляет успешный ответ на MsgCall (безопасно при nil Reply).
func ReplyOK(msg Message, data any) {
	if msg.Reply != nil {
		msg.Reply <- Reply{Data: data}
	}
}

// ReplyErr отправляет ошибку в ответ на MsgCall (безопасно при nil Reply).
func ReplyErr(msg Message, err error) {
	if msg.Reply != nil {
		msg.Reply <- Reply{Err: err}
	}
}

// Системные темы событий.
const (
	TopicKernelPanic = "kernel.panic"
	TopicProcSpawn   = "proc.spawn"
	TopicProcExit    = "proc.exit"
)
