// Package shell — пользовательское окружение GoOS: парсер команд,
// шелл с пайпами/редиректами/фоном и мини-редактор.
package shell

import (
	"errors"
	"strings"
)

// Redirection — тип перенаправления вывода.
type Redirection int

const (
	// RedirNone — без перенаправления.
	RedirNone Redirection = iota
	// RedirWrite — `>` (перезапись).
	RedirWrite
	// RedirAppend — `>>` (дописывание).
	RedirAppend
)

// Command — одна команда (один stage пайплайна) в нормализованном виде.
type Command struct {
	Name string   // имя утилиты (первый токен, без кавычек)
	Args []string // аргументы без программы
	Out  string   // путь файла для редиректа ("" если нет)
	Mode Redirection
}

// Pipeline — результат разбора строки: стадии пайплайна + признак фона.
type Pipeline struct {
	Stages []Command
	Bg     bool // `&` в конце
}

// ErrEmptyCommand — пустая строка после разбора.
var ErrEmptyCommand = errors.New("empty command")

// ErrUnclosedQuote — кавычка не закрыта до конца строки.
var ErrUnclosedQuote = errors.New("unclosed quote")

// ErrDanglingRedir — `>`/`>>` без имени файла.
var ErrDanglingRedir = errors.New("redirection without target")

// ParsePipeline разбирает строку команды: пайпы `|`, редиректы `>` `>>`,
// фон `&`, одинарные/двойные кавычки, `$VAR` остаётся нетронутым
// (раскрытие переменных — на стороне шелла, где есть env).
func ParsePipeline(line string) (Pipeline, error) {
	raw := strings.TrimSpace(line)
	if raw == "" {
		return Pipeline{}, ErrEmptyCommand
	}
	bg := false
	if strings.HasSuffix(raw, "&") {
		bg = true
		raw = strings.TrimSpace(strings.TrimSuffix(raw, "&"))
		if raw == "" {
			return Pipeline{}, ErrEmptyCommand
		}
	}

	stageStrs := splitTop(raw, '|')
	stages := make([]Command, 0, len(stageStrs))
	for _, s := range stageStrs {
		tokens, err := tokenize(s)
		if err != nil {
			return Pipeline{}, err
		}
		if len(tokens) == 0 {
			return Pipeline{}, errors.New("empty pipeline stage")
		}
		cmd := Command{Name: tokens[0]}
		args := tokens[1:]
		// Выделяем редиректы (они могут стоять в любой позиции).
		var out string
		mode := RedirNone
		for i := 0; i < len(args); i++ {
			switch {
			case args[i] == ">>":
				if i+1 >= len(args) {
					return Pipeline{}, ErrDanglingRedir
				}
				out, mode = args[i+1], RedirAppend
				args = append(args[:i:i], args[i+2:]...)
				i--
			case args[i] == ">":
				if i+1 >= len(args) {
					return Pipeline{}, ErrDanglingRedir
				}
				out, mode = args[i+1], RedirWrite
				args = append(args[:i:i], args[i+2:]...)
				i--
			case strings.HasPrefix(args[i], ">>"):
				out, mode = args[i][2:], RedirAppend
				args = append(args[:i:i], args[i+1:]...)
				i--
			case strings.HasPrefix(args[i], ">"):
				out, mode = args[i][1:], RedirWrite
				args = append(args[:i:i], args[i+1:]...)
				i--
			}
		}
		cmd.Args = args
		cmd.Out = out
		cmd.Mode = mode
		stages = append(stages, cmd)
	}
	return Pipeline{Stages: stages, Bg: bg}, nil
}

// splitTop разбивает строку по разделителю, игнорируя вхождения внутри кавычек.
func splitTop(s string, sep byte) []string {
	var out []string
	var cur strings.Builder
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0:
			cur.WriteByte(c)
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
			cur.WriteByte(c)
		case c == sep:
			out = append(out, cur.String())
			cur.Reset()
		default:
			cur.WriteByte(c)
		}
	}
	out = append(out, cur.String())
	return out
}

// tokenize разбивает строку на токены с поддержкой кавычек и escape `\`.
// Кавычки снимаются, `\x` внутри кавычек — литеральный x; вне кавычек `\` экранирует следующий символ.
func tokenize(s string) ([]string, error) {
	var tokens []string
	var cur strings.Builder
	var quote byte
	hasTok := false
	flush := func() {
		if hasTok {
			tokens = append(tokens, cur.String())
			cur.Reset()
			hasTok = false
		}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
				continue
			}
			if c == '\\' && quote == '"' && i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
				continue
			}
			cur.WriteByte(c)
		case c == '\'' || c == '"':
			quote = c
			hasTok = true
		case c == '\\' && i+1 < len(s):
			i++
			cur.WriteByte(s[i])
			hasTok = true
		case c == ' ' || c == '\t':
			flush()
		default:
			cur.WriteByte(c)
			hasTok = true
		}
	}
	if quote != 0 {
		return nil, ErrUnclosedQuote
	}
	flush()
	return tokens, nil
}
