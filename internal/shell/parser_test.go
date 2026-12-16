package shell

import (
	"reflect"
	"testing"
)

func TestParseSimpleCommand(t *testing.T) {
	pl, err := ParsePipeline("ls -la /tmp")
	if err != nil {
		t.Fatalf("ParsePipeline: %v", err)
	}
	if pl.Bg {
		t.Fatal("Bg should be false")
	}
	if len(pl.Stages) != 1 {
		t.Fatalf("want 1 stage, got %d", len(pl.Stages))
	}
	c := pl.Stages[0]
	if c.Name != "ls" {
		t.Fatalf("Name want ls, got %q", c.Name)
	}
	if !reflect.DeepEqual(c.Args, []string{"-la", "/tmp"}) {
		t.Fatalf("Args want [-la /tmp], got %v", c.Args)
	}
	if c.Out != "" || c.Mode != RedirNone {
		t.Fatalf("unexpected redirection: %+v", c)
	}
}

func TestParseEmpty(t *testing.T) {
	if _, err := ParsePipeline(""); err != ErrEmptyCommand {
		t.Fatalf("empty line want ErrEmptyCommand, got %v", err)
	}
	if _, err := ParsePipeline("   \t  "); err != ErrEmptyCommand {
		t.Fatalf("whitespace line want ErrEmptyCommand, got %v", err)
	}
}

func TestParsePipelineMultiStage(t *testing.T) {
	pl, err := ParsePipeline("cat /etc/hostname | grep goos | wc -l")
	if err != nil {
		t.Fatalf("ParsePipeline: %v", err)
	}
	if len(pl.Stages) != 3 {
		t.Fatalf("want 3 stages, got %d", len(pl.Stages))
	}
	wantNames := []string{"cat", "grep", "wc"}
	for i, w := range wantNames {
		if pl.Stages[i].Name != w {
			t.Fatalf("stage %d want %q, got %q", i, w, pl.Stages[i].Name)
		}
	}
}

func TestParseQuotedArgs(t *testing.T) {
	pl, err := ParsePipeline(`echo "hello world" 'a b c' plain`)
	if err != nil {
		t.Fatalf("ParsePipeline: %v", err)
	}
	args := pl.Stages[0].Args
	if !reflect.DeepEqual(args, []string{"hello world", "a b c", "plain"}) {
		t.Fatalf("quoted args want [hello world a b c plain], got %v", args)
	}
}

func TestParseQuoteEscapes(t *testing.T) {
	// Inside double quotes, \" escapes a quote.
	pl, err := ParsePipeline(`echo "a\"b"`)
	if err != nil {
		t.Fatalf("ParsePipeline: %v", err)
	}
	if args := pl.Stages[0].Args; !reflect.DeepEqual(args, []string{`a"b`}) {
		t.Fatalf("double-quote escape want [a\"b], got %v", args)
	}
	// Single-quoted text is literal, as in POSIX sh.
	pl, err = ParsePipeline(`echo 'a\b'`)
	if err != nil {
		t.Fatalf("ParsePipeline: %v", err)
	}
	if args := pl.Stages[0].Args; !reflect.DeepEqual(args, []string{`a\b`}) {
		t.Fatalf("single-quote literal want [a\\b], got %v", args)
	}
}

func TestParseUnclosedQuote(t *testing.T) {
	if _, err := ParsePipeline(`echo "oops`); err != ErrUnclosedQuote {
		t.Fatalf("unclosed quote want ErrUnclosedQuote, got %v", err)
	}
	if _, err := ParsePipeline("echo 'oops"); err != ErrUnclosedQuote {
		t.Fatalf("unclosed single quote want ErrUnclosedQuote, got %v", err)
	}
}

func TestParsePipeInsideQuotes(t *testing.T) {
	// A pipe inside quotes does not separate pipeline stages.
	pl, err := ParsePipeline(`echo "a | b"`)
	if err != nil {
		t.Fatalf("ParsePipeline: %v", err)
	}
	if len(pl.Stages) != 1 {
		t.Fatalf("want 1 stage, got %d", len(pl.Stages))
	}
	if !reflect.DeepEqual(pl.Stages[0].Args, []string{"a | b"}) {
		t.Fatalf("args want [a | b], got %v", pl.Stages[0].Args)
	}
}

func TestParseRedirects(t *testing.T) {
	cases := []struct {
		line    string
		out     string
		mode    Redirection
		args    []string
		wantErr bool
	}{
		{"echo hi > /tmp/out.txt", "/tmp/out.txt", RedirWrite, []string{"hi"}, false},
		{"echo hi >> /tmp/out.txt", "/tmp/out.txt", RedirAppend, []string{"hi"}, false},
		{"cat <in.txt > /tmp/out.txt", "/tmp/out.txt", RedirWrite, []string{"<in.txt"}, false},
		{"echo hi >", "", RedirNone, nil, true},  // dangling >
		{"echo hi >>", "", RedirNone, nil, true}, // dangling >>
	}
	for _, tc := range cases {
		pl, err := ParsePipeline(tc.line)
		if tc.wantErr {
			if err != ErrDanglingRedir {
				t.Fatalf("%q: want ErrDanglingRedir, got %v", tc.line, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%q: %v", tc.line, err)
		}
		c := pl.Stages[0]
		if c.Out != tc.out || c.Mode != tc.mode {
			t.Fatalf("%q: redir want (%q,%d), got (%q,%d)", tc.line, tc.out, tc.mode, c.Out, c.Mode)
		}
		if !reflect.DeepEqual(c.Args, tc.args) {
			t.Fatalf("%q: args want %v, got %v", tc.line, tc.args, c.Args)
		}
	}
}

func TestParseBackground(t *testing.T) {
	pl, err := ParsePipeline("run /bin/sum10.bin &")
	if err != nil {
		t.Fatalf("ParsePipeline: %v", err)
	}
	if !pl.Bg {
		t.Fatal("Bg should be true")
	}
	if pl.Stages[0].Name != "run" {
		t.Fatalf("Name want run, got %q", pl.Stages[0].Name)
	}

	// A lone & is an empty command.
	if _, err := ParsePipeline("&"); err != ErrEmptyCommand {
		t.Fatalf("'&' want ErrEmptyCommand, got %v", err)
	}
}

func TestParseDollarUntouched(t *testing.T) {
	// The parser leaves $VAR unchanged; the shell expands it with expandVars.
	pl, err := ParsePipeline("cat $PATH/x")
	if err != nil {
		t.Fatalf("ParsePipeline: %v", err)
	}
	if !reflect.DeepEqual(pl.Stages[0].Args, []string{"$PATH/x"}) {
		t.Fatalf("args should keep $PATH/x literal, got %v", pl.Stages[0].Args)
	}
}

// ---------------------------------------------------------------------------
// utils: expandVars, resolvePath, runGrep, runWC
// ---------------------------------------------------------------------------

func TestExpandVars(t *testing.T) {
	env := map[string]string{"FOO": "bar", "NUM": "42"}
	cases := []struct{ in, want string }{
		{"$FOO", "bar"},
		{"${FOO}", "bar"},
		{"x$FOO", "xbar"},
		{"$FOO$NUM", "bar42"},
		{"${NUM}-end", "42-end"},
		{"$MISSING", ""},         // unknown variable becomes empty
		{"\\$FOO", "$FOO"},       // escaped dollar sign
		{"price: $5", "price: "}, // $5 is treated as variable name "5", which is unknown
		{"plain", "plain"},
		{"a$b$c", "a"},    // one-character names are valid; unknown variables become empty
		{"$FOO-", "bar-"}, // a hyphen terminates the variable name
	}
	for _, tc := range cases {
		if got := expandVars(tc.in, env); got != tc.want {
			t.Errorf("expandVars(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestExpandVarsUnclosedBrace(t *testing.T) {
	env := map[string]string{}
	// An unclosed brace is preserved and does not panic.
	if got := expandVars("${FOO", env); got != "${FOO" {
		t.Fatalf("unclosed brace want literal, got %q", got)
	}
}

func TestResolvePath(t *testing.T) {
	cases := []struct{ cwd, target, want string }{
		{"/home/user", "docs", "/home/user/docs"},
		{"/home/user", "/tmp", "/tmp"},
		{"/home/user", "", "/home/user"},
		{"/home/user", "../etc", "/home/etc"},
		{"/home/user", "a/./b/../c", "/home/user/a/c"},
		{"/", "x", "/x"},
		{"/home/user", "dir/", "/home/user/dir"},
		{"/home/user", "//tmp//x//", "/tmp/x"},
	}
	for _, tc := range cases {
		if got := resolvePath(tc.cwd, tc.target); got != tc.want {
			t.Errorf("resolvePath(%q,%q) = %q, want %q", tc.cwd, tc.target, got, tc.want)
		}
	}
}

func TestRunGrep(t *testing.T) {
	in := "alpha\nbeta\ngamma\n"
	out, err := runGrep([]string{"alpha"}, in)
	if err != nil || out != "alpha\n" {
		t.Fatalf("grep alpha: %q err=%v", out, err)
	}
	// Invert the match.
	out, err = runGrep([]string{"-v", "alpha"}, in)
	if err != nil || out != "beta\ngamma\n" {
		t.Fatalf("grep -v alpha: %q err=%v", out, err)
	}
	// No matches produce empty output.
	out, err = runGrep([]string{"zzz"}, in)
	if err != nil || out != "" {
		t.Fatalf("grep zzz: %q err=%v", out, err)
	}
	// Invalid usage returns an error.
	if _, err := runGrep(nil, in); err == nil {
		t.Fatal("grep without arguments should fail")
	}
	if _, err := runGrep([]string{"-v"}, in); err == nil {
		t.Fatal("grep -v without a pattern should fail")
	}
}

func TestRunWC(t *testing.T) {
	in := "one two\nthree\n"
	cases := []struct {
		args []string
		want string
	}{
		{nil, "2 3 14\n"}, // lines, words, bytes (14 bytes including \n)
		{[]string{"-l"}, "2\n"},
		{[]string{"-w"}, "3\n"},
		{[]string{"-c"}, "14\n"},
	}
	for _, tc := range cases {
		out, err := runWC(tc.args, in)
		if err != nil {
			t.Fatalf("wc %v: %v", tc.args, err)
		}
		if out != tc.want {
			t.Errorf("wc %v = %q, want %q", tc.args, out, tc.want)
		}
	}
	// Invalid input returns an error.
	if _, err := runWC([]string{"-x"}, in); err == nil {
		t.Fatal("wc -x should error")
	}
	if _, err := runWC([]string{"-l", "-w"}, in); err == nil {
		t.Fatal("wc with two flags should fail")
	}
}

func TestSplitLinesDropsTrailingEmpty(t *testing.T) {
	// splitLines matches wc -l: a trailing \n does not create an empty line.
	if got := splitLines("a\nb\n"); len(got) != 2 {
		t.Fatalf("splitLines want 2, got %d (%v)", len(got), got)
	}
	if got := splitLines(""); len(got) != 0 {
		t.Fatalf("splitLines('') want 0, got %d", len(got))
	}
	if got := splitLines("no-nl"); len(got) != 1 {
		t.Fatalf("splitLines without \\n: want 1, got %d", len(got))
	}
}
