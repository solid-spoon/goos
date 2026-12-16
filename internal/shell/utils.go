package shell

import (
	"errors"
	"fmt"
	"strings"
)

// expandVars раскрывает $VAR и ${VAR} в строке по env; неизвестные -> "".
// `\$` экранирует доллар (остаётся литеральным `$`).
func expandVars(tok string, env map[string]string) string {
	var b strings.Builder
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		if c == '\\' && i+1 < len(tok) && tok[i+1] == '$' {
			b.WriteByte('$')
			i++
			continue
		}
		if c != '$' {
			b.WriteByte(c)
			continue
		}
		// $VAR или ${VAR}
		i++
		if i >= len(tok) {
			b.WriteByte('$')
			break
		}
		if tok[i] == '{' {
			end := strings.IndexByte(tok[i:], '}')
			if end < 0 {
				b.WriteString(tok[i-1:])
				break
			}
			key := tok[i+1 : i+end]
			b.WriteString(env[key])
			i += end
			continue
		}
		j := i
		for j < len(tok) && isVarChar(tok[j]) {
			j++
		}
		if j == i {
			b.WriteByte('$')
			continue
		}
		b.WriteString(env[tok[i:j]])
		i = j - 1
	}
	return b.String()
}

func isVarChar(c byte) bool {
	return c == '_' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// resolvePath собирает абсолютный путь VFS относительно cwd.
func resolvePath(cwd, target string) string {
	if target == "" {
		return cwd
	}
	if strings.HasPrefix(target, "/") {
		return cleanVPath(target)
	}
	return cleanVPath(cwd + "/" + target)
}

func cleanVPath(p string) string {
	// Чистая нормализация без импорта path (чтобы парсер был тестируем без VFS).
	if p == "" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	// убираем повторяющиеся слэши
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		if p[i] == '/' && i > 0 && p[i-1] == '/' {
			continue
		}
		b.WriteByte(p[i])
	}
	p = b.String()
	// обрабатываем . и ..
	parts := strings.Split(strings.TrimPrefix(p, "/"), "/")
	var stack []string
	for _, part := range parts {
		switch part {
		case "", ".":
			continue
		case "..":
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		default:
			stack = append(stack, part)
		}
	}
	return "/" + strings.Join(stack, "/")
}

// ---------------------------------------------------------------------------
// Пайп-утилиты userland (работают поверх stdin/stdout строк).
// ---------------------------------------------------------------------------

// runGrep фильтрует строки input, содержащие pattern.
// Флаг -v — инверсия.
func runGrep(args []string, stdin string) (string, error) {
	if len(args) < 1 {
		return "", errors.New("grep: usage grep [-v] <pattern>")
	}
	pattern := args[0]
	invert := false
	if pattern == "-v" {
		if len(args) < 2 {
			return "", errors.New("grep: usage grep [-v] <pattern>")
		}
		invert = true
		pattern = args[1]
	}
	var out strings.Builder
	for _, line := range splitLines(stdin) {
		if strings.Contains(line, pattern) != invert {
			out.WriteString(line)
			out.WriteByte('\n')
		}
	}
	return out.String(), nil
}

// runWC считает строки/слова/байты stdin.
// Флаги: -l (строки), -w (слова), -c (байты); без флагов — все три.
func runWC(args []string, stdin string) (string, error) {
	mode := "all"
	if len(args) > 1 {
		return "", fmt.Errorf("wc: too many arguments")
	}
	if len(args) == 1 {
		switch args[0] {
		case "-l":
			mode = "lines"
		case "-w":
			mode = "words"
		case "-c":
			mode = "bytes"
		default:
			return "", fmt.Errorf("wc: unknown flag %q (use -l, -w or -c)", args[0])
		}
	}
	lines := splitLines(stdin)
	nLines := len(lines)
	nBytes := len(stdin)
	nWords := 0
	for _, l := range lines {
		nWords += len(strings.Fields(l))
	}
	switch mode {
	case "lines":
		return fmt.Sprintf("%d\n", nLines), nil
	case "words":
		return fmt.Sprintf("%d\n", nWords), nil
	case "bytes":
		return fmt.Sprintf("%d\n", nBytes), nil
	default:
		return fmt.Sprintf("%d %d %d\n", nLines, nWords, nBytes), nil
	}
}

// splitLines разбивает текст на строки, отбрасывая последний пустой элемент
// после финального \n (как awk/wc -l).
func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	lines := strings.Split(s, "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	return lines
}
