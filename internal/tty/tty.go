package tty

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
)

// ErrNotTerminal — stdin не терминал (пайп/файл/CI); raw-режим не включается.
var ErrNotTerminal = errors.New("stdin is not a terminal")

// EnterRawMode переводит stdin в raw-режим (кроссплатформенно: Linux/BSD).
// Возвращает сессию с Restore() для восстановления исходных настроек.
// Если stdin — не терминал, возвращается неактивная сессия (без паники).
func EnterRawMode() *RawSession {
	rs, err := enterRawTermios(os.Stdin.Fd())
	if err != nil {
		return &RawSession{}
	}
	return rs
}

// Restore возвращает терминал в исходное состояние (безопасно при неактивной сессии).
func (rs *RawSession) Restore() {
	rs.restoreTermios()
}

// VConsole — виртуальная консоль: экранный буфер (всё, что видел пользователь:
// prompt, введённые строки, вывод программ), история команд, cwd, env.
type VConsole struct {
	Name    string
	Buf     strings.Builder
	History []string
	Cwd     string
	Env     map[string]string
}

// TTYManager — менеджер виртуальных консолей (tty1..tty3).
//
// Модель рендеринга — append-only:
//   - WriteConsole(s) коммитит данные в экранный буфер консоли И печатает их
//     на хосте (если консоль активна). Prompt, эхо ввода и вывод программ
//     идут единым потоком, поэтому Buf всегда ровно повторяет экран.
//   - Переключение консолей (Switch) и ClearConsole делают полную
//     перерисовку (clear screen + весь Buf).
//   - Интерактивное line-editing (backspace, стрелки) перерисовывает только
//     текущую строку через "\r\x1b[K" + повторный вывод, не трогая Buf:
//     строка попадает в Buf один раз — при нажатии Enter.
type TTYManager struct {
	mu       sync.Mutex
	active   int
	consoles [3]*VConsole
	out      io.Writer
}

// NewTTYManager создаёт менеджер с тремя консолями.
func NewTTYManager(out io.Writer) *TTYManager {
	tm := &TTYManager{out: out}
	for i := 0; i < 3; i++ {
		tm.consoles[i] = &VConsole{
			Name: fmt.Sprintf("tty%d", i+1),
			Cwd:  "/home/user",
			Env: map[string]string{
				"USER": "user",
				"PATH": "/bin",
			},
		}
	}
	return tm
}

// Switch переключает активную консоль и полностью перерисовывает экран.
func (t *TTYManager) Switch(idx int) string {
	if idx < 0 || idx > 2 {
		return ""
	}
	t.mu.Lock()
	t.active = idx
	name := t.consoles[idx].Name
	buf := t.consoles[idx].Buf.String()
	t.mu.Unlock()
	t.renderToHost(name, buf)
	return name
}

// ActiveIndex возвращает индекс активной консоли.
func (t *TTYManager) ActiveIndex() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.active
}

// ActiveConsole возвращает активную консоль.
func (t *TTYManager) ActiveConsole() *VConsole {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.consoles[t.active]
}

// Console возвращает консоль по индексу.
func (t *TTYManager) Console(idx int) *VConsole {
	if idx < 0 || idx > 2 {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.consoles[idx]
}

// WriteConsole коммитит данные в экранный буфер консоли и печатает их на
// хосте (если консоль активна). Единый поток вывода для prompt/эха/программ.
func (t *TTYManager) WriteConsole(idx int, s string) {
	if idx < 0 || idx > 2 || s == "" {
		return
	}
	t.mu.Lock()
	c := t.consoles[idx]
	c.Buf.WriteString(s)
	isAct := idx == t.active
	t.mu.Unlock()
	if isAct {
		t.writeHost(s)
	}
}

// WriteHost пишет напрямую на хост-терминал БЕЗ сохранения в буфер консоли:
// интерактивный line-editing (эхо символов, перерисовка строки, курсор).
// Текст строки коммитится в Buf один раз — при нажатии Enter (вызывающей стороной).
func (t *TTYManager) WriteHost(s string) {
	if t.out == nil {
		return
	}
	fmt.Fprint(t.out, normalizeNewlines(s))
}

// ClearConsole очищает консоль (буфер + экран).
func (t *TTYManager) ClearConsole(idx int) {
	if idx < 0 || idx > 2 {
		return
	}
	t.mu.Lock()
	c := t.consoles[idx]
	c.Buf.Reset()
	isAct := idx == t.active
	name := c.Name
	t.mu.Unlock()
	if isAct {
		t.renderToHost(name, "")
	}
}

// writeHost — низкоуровневая печать на хост (нормализация \n -> \r\n).
func (t *TTYManager) writeHost(s string) {
	if t.out == nil {
		return
	}
	fmt.Fprint(t.out, normalizeNewlines(s))
}

// renderToHost рисует полное содержимое консоли на хост-терминале.
func (t *TTYManager) renderToHost(ttyName, content string) {
	if t.out == nil {
		return
	}
	fmt.Fprintf(t.out, "\x1b[2J\x1b[H[%s | Alt+1..3: switch tty]\r\n%s", ttyName, normalizeNewlines(content))
}

func normalizeNewlines(s string) string {
	return strings.ReplaceAll(s, "\n", "\r\n")
}
