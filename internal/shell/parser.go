// Package shell provides the GoOS user environment: command parsing,
// a shell with pipelines, redirection, background jobs, and a mini-editor.
package shell

import (
	"errors"
	"strings"
)

// Redirection is the output redirection mode.
type Redirection int

const (
	// RedirNone means output is not redirected.
	RedirNone Redirection = iota
	// RedirWrite means overwrite output using `>`.
	RedirWrite
	// RedirAppend means append output using `>>`.
	RedirAppend
)

// Command represents one normalized command (pipeline stage).
type Command struct {
	Name string   // command name (first token, without quotes)
	Args []string // arguments, excluding the command name
	Out  string   // output redirection path, or empty if unset
	Mode Redirection
}

// Pipeline is a parsed command line with its stages and background flag.
type Pipeline struct {
	Stages []Command
	Bg     bool // true when the command ends with `&`
}

// ErrEmptyCommand indicates that the parsed command is empty.
var ErrEmptyCommand = errors.New("empty command")

// ErrUnclosedQuote indicates that a quote was not closed before the end of the line.
var ErrUnclosedQuote = errors.New("unclosed quote")

// ErrDanglingRedir indicates that `>` or `>>` has no file name.
var ErrDanglingRedir = errors.New("redirection without target")

// ParsePipeline parses a command line with pipes (`|`), redirection (`>` and `>>`),
// background execution (`&`), and single/double quotes. `$VAR` is left unchanged
// because variable expansion requires the shell environment.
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
		// Extract redirections, which may appear anywhere in the command.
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

// splitTop splits a string on a separator while ignoring quoted occurrences.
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

// tokenize splits a string into tokens with quote and escape (`\`) support.
// Quotes are removed; `\x` inside quotes is literal x, while outside quotes `\` escapes the next character.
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
