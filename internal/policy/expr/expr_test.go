package expr

import (
	"errors"
	"strings"
	"testing"
)

// baseEnv returns the environment most cases evaluate against.
func baseEnv() *Env {
	return &Env{
		Model:          "gpt-5",
		Profile:        "balanced",
		Task:           "code",
		Difficulty:     0.75,
		KeyID:          "key_1",
		KeyTags:        []string{"batch", "team-a"},
		Tags:           map[string]string{"team": "search", "env": "prod", "empty": "", "a.b-c_d": "x"},
		Header:         map[string][]string{"X-Team": {"alpha", "beta"}, "X-Empty": {""}, "X-None": {}, "Content-Type": {"application/json"}},
		Stream:         true,
		HasTools:       false,
		HasImages:      true,
		EstInputTokens: 1500,
		Hour:           14,
		Weekday:        3,
	}
}

func TestEval(t *testing.T) {
	cases := []struct {
		src  string
		mod  func(*Env)
		want bool
	}{
		// Literals.
		{src: `true`, want: true},
		{src: `false`, want: false},
		{src: `"a" == "a"`, want: true},
		{src: `"a" == "b"`, want: false},
		{src: `1 == 1.0`, want: true},
		{src: `-0 == 0`, want: true},
		{src: `-1.5 < -1`, want: true},
		{src: `0.1 != 0.10`, want: false},
		{src: `"tab\tnl\n" == "tab\tnl\n"`, want: true},
		{src: `"q\"b\\" != "q\"b\\"`, want: false},
		{src: `"héllo" == "héllo"`, want: true},
		// String attributes.
		{src: `model == "gpt-5"`, want: true},
		{src: `model != "gpt-5"`, want: false},
		{src: `profile == "balanced"`, want: true},
		{src: `task == "code"`, want: true},
		{src: `task == "chat"`, want: false},
		{src: `key.id == "key_1"`, want: true},
		{src: `model == profile`, want: false},
		{src: `model == model`, want: true},
		{src: `"gpt-5" == model`, want: true},
		{src: `model == ""`, mod: func(e *Env) { e.Model = "" }, want: true},
		// Number attributes.
		{src: `difficulty == 0.75`, want: true},
		{src: `difficulty > 0.5`, want: true},
		{src: `difficulty >= 0.75`, want: true},
		{src: `difficulty < 0.75`, want: false},
		{src: `difficulty <= 0.75`, want: true},
		{src: `difficulty != 0.75`, want: false},
		{src: `difficulty > -1`, mod: func(e *Env) { e.Difficulty = -0.5 }, want: true},
		{src: `est_input_tokens > 1000`, want: true},
		{src: `est_input_tokens <= 1499`, want: false},
		{src: `est_input_tokens == 1500`, want: true},
		{src: `1000 < est_input_tokens`, want: true},
		{src: `est_input_tokens > difficulty`, want: true},
		{src: `time.hour == 14`, want: true},
		{src: `time.hour >= 9 && time.hour < 17`, want: true},
		{src: `time.hour >= 9 && time.hour < 17`, mod: func(e *Env) { e.Hour = 20 }, want: false},
		{src: `time.weekday == 0`, mod: func(e *Env) { e.Weekday = 0 }, want: true},
		{src: `time.weekday in [0, 6]`, want: false},
		{src: `time.weekday in [0, 6]`, mod: func(e *Env) { e.Weekday = 6 }, want: true},
		{src: `time.weekday in [1, 2, 3, 4, 5]`, want: true},
		// Bool attributes.
		{src: `stream`, want: true},
		{src: `!stream`, want: false},
		{src: `has_tools`, want: false},
		{src: `!has_tools`, want: true},
		{src: `has_images`, want: true},
		{src: `stream == true`, want: true},
		{src: `has_tools == false`, want: true},
		{src: `stream != has_images`, want: false},
		{src: `(model == "gpt-5") == stream`, want: true},
		// Tags.
		{src: `tags.team == "search"`, want: true},
		{src: `tags.missing == ""`, want: true},
		{src: `tags.empty == ""`, want: true},
		{src: `tags.a.b-c_d == "x"`, want: true},
		{src: `tags.team == "x"`, mod: func(e *Env) { e.Tags = nil }, want: false},
		{src: `tags.team == ""`, mod: func(e *Env) { e.Tags = nil }, want: true},
		{src: `has(tags.team)`, want: true},
		{src: `has(tags.empty)`, want: true},
		{src: `has(tags.missing)`, want: false},
		{src: `has(tags.team)`, mod: func(e *Env) { e.Tags = nil }, want: false},
		{src: `tags.env in ["prod", "staging"]`, want: true},
		{src: `tags.env in ["dev"]`, want: false},
		// Headers.
		{src: `header("X-Team") == "alpha"`, want: true},
		{src: `header("x-team") == "alpha"`, want: true},
		{src: `header("X-TEAM") == "alpha"`, want: true},
		{src: `header("x-team") == "beta"`, want: false},
		{src: `header("x-missing") == ""`, want: true},
		{src: `header("x-none") == ""`, want: true},
		{src: `header("content-type") == "application/json"`, want: true},
		{src: `has(header("x-team"))`, want: true},
		{src: `has(header("x-empty"))`, want: true},
		{src: `has(header("x-none"))`, want: false},
		{src: `has(header("x-missing"))`, want: false},
		{src: `has(header("x-team"))`, mod: func(e *Env) { e.Header = nil }, want: false},
		{src: `header("x-team") == ""`, mod: func(e *Env) { e.Header = nil }, want: true},
		// glob.
		{src: `glob(model, "gpt-*")`, want: true},
		{src: `glob(model, "claude-*")`, want: false},
		{src: `glob(model, "gpt-?")`, want: true},
		{src: `glob(model, "gpt-[0-9]")`, want: true},
		{src: `glob(model, "gpt-[^5]")`, want: false},
		{src: `glob(model, "*")`, want: true},
		{src: `glob(model, "*")`, mod: func(e *Env) { e.Model = "openai/gpt-5" }, want: false},
		{src: `glob(model, "*/*")`, mod: func(e *Env) { e.Model = "openai/gpt-5" }, want: true},
		{src: `glob(model, "gpt\\-5")`, want: true},
		{src: `glob(tags.team, "sea*")`, want: true},
		{src: `glob(header("x-team"), "al*")`, want: true},
		{src: `glob("literal", "lit*")`, want: true},
		{src: `glob((key.id), "key_*")`, want: true},
		{src: `!glob(model, "o*")`, want: true},
		// in.
		{src: `model in ["gpt-5", "gpt-4o"]`, want: true},
		{src: `model in ["a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "gpt-5"]`, want: true},
		{src: `model in ["a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k"]`, want: false},
		{src: `"batch" in key.tags`, want: true},
		{src: `"team-b" in key.tags`, want: false},
		{src: `tags.team in key.tags`, want: false},
		{src: `tags.team in key.tags`, mod: func(e *Env) { e.KeyTags = []string{"search"} }, want: true},
		{src: `"batch" in key.tags`, mod: func(e *Env) { e.KeyTags = nil }, want: false},
		{src: `difficulty in [0.5, 0.75]`, want: true},
		{src: `est_input_tokens in [-1, 1500]`, want: true},
		{src: `!(model in ["gpt-5"])`, want: false},
		{src: `!model in ["x"]`, want: true},
		// Operators and precedence.
		{src: `true || false && false`, want: true},
		{src: `(true || false) && false`, want: false},
		{src: `!true || true`, want: true},
		{src: `!(true || true)`, want: false},
		{src: `!!stream`, want: true},
		{src: `!!!stream`, want: false},
		{src: `!model == "gpt-5"`, want: false},
		{src: `!difficulty > 0.9`, want: true},
		{src: `stream && has_images && !has_tools`, want: true},
		{src: `stream && has_images && has_tools`, want: false},
		{src: `has_tools || has_images || false`, want: true},
		{src: `has_tools || false || false`, want: false},
		{src: `false && false || true`, want: true},
		{src: `true && (false || (true && !false))`, want: true},
		{src: `model == "gpt-5" && (tags.team == "x" || "batch" in key.tags)`, want: true},
		{src: "model == \"gpt-5\"\n  && difficulty > 0.5\r\n\t&& stream", want: true},
		// Short-circuit: the right side is not needed for the result.
		{src: `false && model == "gpt-5"`, want: false},
		{src: `true || model == "x"`, want: true},
	}
	for _, tc := range cases {
		env := baseEnv()
		if tc.mod != nil {
			tc.mod(env)
		}
		p, err := Compile(tc.src)
		if err != nil {
			t.Errorf("Compile(%q): %v", tc.src, err)
			continue
		}
		if got := p.Eval(env); got != tc.want {
			t.Errorf("Eval(%q) = %v, want %v", tc.src, got, tc.want)
		}
		if ok, failing := p.Explain(env); ok != tc.want || (ok && failing != "") || (!ok && failing == "") {
			t.Errorf("Explain(%q) = %v, %q; want ok %v", tc.src, ok, failing, tc.want)
		}
		if p.String() != tc.src {
			t.Errorf("String() = %q, want %q", p.String(), tc.src)
		}
	}
}

// TestShortCircuit checks that && and || stop at the first deciding
// operand, by putting a closure that fails the test after it.
func TestShortCircuit(t *testing.T) {
	trap := func(*Env) bool { t.Fatal("operand after the deciding one was evaluated"); return false }
	for _, src := range []string{`false && stream`, `true || stream`, `false && stream && stream`, `true || stream || stream`} {
		p, err := Compile(src)
		if err != nil {
			t.Fatal(err)
		}
		// Recompile the tree with the trap in place of every attribute
		// read: the cached closures of the attribute nodes are replaced.
		toks, _ := lex(src)
		ps := &parser{src: src, toks: toks}
		root, err := ps.parse()
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range root.kids[1:] {
			k.fn = trap
		}
		c := &compiler{src: src}
		want := p.Eval(nil)
		if got := c.boolFn(root)(&Env{}); got != want {
			t.Errorf("%q = %v, want %v", src, got, want)
		}
	}
}

func TestNilEnvAndProgram(t *testing.T) {
	p, err := Compile(`model == "" && !stream && tags.x == "" && header("x") == ""`)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Eval(nil) {
		t.Error("Eval(nil) = false, want true")
	}
	if ok, _ := p.Explain(nil); !ok {
		t.Error("Explain(nil) = false, want true")
	}
	var zero Program
	if zero.Eval(&Env{}) {
		t.Error("zero Program evaluated to true")
	}
	var nilProg *Program
	if ok, _ := nilProg.Explain(nil); ok {
		t.Error("nil Program explained as true")
	}
}

func TestCompileErrors(t *testing.T) {
	long := `model == "` + strings.Repeat("a", MaxLen) + `"`
	cases := []struct {
		src  string
		want string
	}{
		// Empty input and trailing garbage.
		{``, `1:1: empty expression`},
		{`   `, `1:4: empty expression`},
		{`stream stream`, `1:8: unexpected "stream" after the expression`},
		{`stream)`, `1:7: unexpected ")" after the expression`},
		{`(stream`, `1:8: expected ")", found end of input`},
		{`stream &&`, `1:10: expected an operand, found end of input`},
		{`&& stream`, `1:1: expected an operand, found "&&"`},
		{`model ==`, `1:9: expected an operand, found end of input`},
		{`model == "a" "b"`, `1:14: unexpected string "b" after the expression`},
		// Lexical errors.
		{`model = "a"`, `1:7: unexpected "="; did you mean "=="?`},
		{`stream & stream`, `1:8: unexpected "&"; did you mean "&&"?`},
		{`stream | stream`, `1:8: unexpected "|"; did you mean "||"?`},
		{`model == @`, `1:10: unexpected character '@'`},
		{`model == "é" && ☃`, `1:18: unexpected character '☃'`},
		{`model == "abc`, `1:10: unterminated string`},
		{`model == "abc\`, `1:10: unterminated string`},
		{`model == "a\x"`, `1:12: invalid escape in string; only \", \\, \n and \t are allowed`},
		{`model == "a\q"`, `1:12: invalid escape in string; only \", \\, \n and \t are allowed`},
		{"model == \"a\x01\"", `1:12: control character in string; write \n or \t`},
		{"model == \"a\tb\"", `1:12: control character in string; write \n or \t`},
		{"model == \"a\nb\"", `1:12: control character in string; write \n or \t`},
		{"model == \"a\x7f\"", `1:12: control character in string; write \n or \t`},
		{"model == \"\xff\"", `1:11: expression is not valid UTF-8`},
		{`difficulty > 1e5`, `1:14: malformed number "1e5"; numbers are decimal, like 3, -2 or 0.75`},
		{`difficulty > 0x10`, `1:14: malformed number "0x10"; numbers are decimal, like 3, -2 or 0.75`},
		{`difficulty > 1.`, `1:14: malformed number "1."; numbers are decimal, like 3, -2 or 0.75`},
		{`difficulty > 1.2.3`, `1:14: malformed number "1.2.3"; numbers are decimal, like 3, -2 or 0.75`},
		{`difficulty > 1.5e-3`, `1:14: malformed number "1.5e-3"; numbers are decimal, like 3, -2 or 0.75`},
		{`difficulty > .5`, `1:14: unexpected character '.'`},
		{`difficulty > NaN`, `1:14: unknown attribute "NaN"`},
		{`difficulty > Inf`, `1:14: unknown attribute "Inf"`},
		{`difficulty > - 1`, `1:14: unexpected character '-'`},
		{`difficulty > ` + strings.Repeat("9", 400), `1:14: number "99999999999999999999999999999..." is out of range`},
		{`tags. == "a"`, `1:1: tags needs a key, like tags.team`},
		{`tags.Team == "a"`, `1:6: invalid tag key "Team"; a key is 1 to 32 of a-z 0-9 _ . - and starts with a letter or digit`},
		{`tags._x == "a"`, `1:6: invalid tag key "_x"; a key is 1 to 32 of a-z 0-9 _ . - and starts with a letter or digit`},
		{`tags.` + strings.Repeat("k", 33) + ` == "a"`, `1:6: invalid tag key "kkkkkkkkkkkkkkkkkkkkkkkkkkkkk..."; a key is 1 to 32 of a-z 0-9 _ . - and starts with a letter or digit`},
		// Unknown names.
		{`modl == "a"`, `1:1: unknown attribute "modl"; did you mean "model"?`},
		{`key.idd == "a"`, `1:1: unknown attribute "key.idd"; did you mean "key.id"?`},
		{`time.hours > 3`, `1:1: unknown attribute "time.hours"; did you mean "time.hour"?`},
		{`banana == "a"`, `1:1: unknown attribute "banana"`},
		{`tags == "a"`, `1:1: tags needs a key, like tags.team`},
		{`stream && headr("x") == "a"`, `1:11: unknown function "headr"; did you mean "header"?`},
		{`regex(model, "a")`, `1:1: unknown function "regex"`},
		{`header == "a"`, `1:1: header is a function; write header("Name")`},
		{`glob`, `1:1: glob is a function; write glob(...)`},
		{strings.Repeat("x", 40) + ` == "a"`, `1:1: unknown attribute "xxxxxxxxxxxxxxxxxxxxxxxxxxxxx..."`},
		// Type errors.
		{`model == 1`, `1:7: == needs operands of the same type, got string and number`},
		{`stream && model == 1`, `1:17: == needs operands of the same type, got string and number`},
		{`model != true`, `1:7: != needs operands of the same type, got string and bool`},
		{`difficulty == "0.5"`, `1:12: == needs operands of the same type, got number and string`},
		{`model < "b"`, `1:7: < needs number operands, got string and string`},
		{`difficulty >= stream`, `1:12: >= needs number operands, got number and bool`},
		{`stream > 1`, `1:8: > needs number operands, got bool and number`},
		{`model`, `1:1: the expression must be bool, got string`},
		{`difficulty`, `1:1: the expression must be bool, got number`},
		{`"x"`, `1:1: the expression must be bool, got string`},
		{`(est_input_tokens)`, `1:2: the expression must be bool, got number`},
		{`header("x-team")`, `1:1: the expression must be bool, got string`},
		{`model && stream`, `1:1: && needs bool operands, got string`},
		{`stream && model`, `1:11: && needs bool operands, got string`},
		{`stream || 1`, `1:11: || needs bool operands, got number`},
		{`!model`, `1:2: ! needs bool operands, got string`},
		{`model == "a" == stream`, `1:14: comparisons do not chain; use && or parentheses`},
		{`1 < difficulty < 2`, `1:16: comparisons do not chain; use && or parentheses`},
		{`model in "gpt-5"`, `1:10: the right of in must be a list or key.tags, got string`},
		{`model in ["a"] in ["b"]`, `1:16: comparisons do not chain; use && or parentheses`},
		{`model in [1, 2]`, `1:7: in needs a number on the left of a number list, got string`},
		{`difficulty in ["a"]`, `1:12: in needs a string on the left of a string list, got number`},
		{`stream in ["a"]`, `1:8: in needs a string on the left of a string list, got bool`},
		{`difficulty in key.tags`, `1:12: in needs a string on the left of a string set, got number`},
		{`key.tags == "a"`, `1:1: key.tags is only valid on the right of in, as in "x" in key.tags`},
		{`"a" == key.tags`, `1:8: key.tags is only valid on the right of in, as in "x" in key.tags`},
		{`key.tags`, `1:1: key.tags is only valid on the right of in, as in "x" in key.tags`},
		{`key.tags in key.tags`, `1:1: key.tags is only valid on the right of in, as in "x" in key.tags`},
		{`stream && key.tags`, `1:11: key.tags is only valid on the right of in, as in "x" in key.tags`},
		{`["a"] == model`, `1:1: a list is only valid on the right of in`},
		{`["a"] in ["a"]`, `1:1: a list is only valid on the right of in`},
		{`[1]`, `1:1: a list is only valid on the right of in`},
		// Lists.
		{`model in []`, `1:11: empty list`},
		{`model in ["a", 1]`, `1:16: list mixes strings and numbers`},
		{`difficulty in [1, "a"]`, `1:19: list mixes strings and numbers`},
		{`model in [true]`, `1:11: list elements must be string or number literals, found "true"`},
		{`model in [model]`, `1:11: list elements must be string or number literals, found "model"`},
		{`model in ["a",]`, `1:15: list elements must be string or number literals, found "]"`},
		{`model in ["a" "b"]`, `1:15: expected "," or "]" in list, found string "b"`},
		{`model in ["a"`, `1:14: expected "," or "]" in list, found end of input`},
		{`model in [` + strings.Repeat(`"a",`, MaxListLen) + `"b"]`, `1:267: list has more than 64 elements`},
		// Functions.
		{`glob(model, "[")`, `1:13: malformed glob pattern "["`},
		{`glob(model, "a[")`, `1:13: malformed glob pattern "a["`},
		{`glob(model, "\\")`, `1:13: malformed glob pattern "\\"`},
		{`glob(model, profile)`, `1:13: glob needs a string literal pattern as its second argument, found "profile"`},
		{`glob(difficulty, "a")`, `1:6: glob needs a string as its first argument, got number`},
		{`glob(key.tags, "a")`, `1:6: key.tags is only valid on the right of in, as in "x" in key.tags`},
		{`glob(model)`, `1:11: expected "," after the first argument of glob, found ")"`},
		{`glob(model, "a", "b")`, `1:16: expected ")" to close glob(, found ","`},
		{`glob(model, "a"`, `1:16: expected ")" to close glob(, found end of input`},
		{`header("X Team") == ""`, `1:8: invalid header name "X Team"`},
		{`header("") == ""`, `1:8: invalid header name ""`},
		{`header("a:b") == ""`, `1:8: invalid header name "a:b"`},
		{`header(model) == ""`, `1:8: header needs a string literal header name, like header("X-Team"), found "model"`},
		{`header() == ""`, `1:8: header needs a string literal header name, like header("X-Team"), found ")"`},
		{`header("a", "b") == ""`, `1:11: expected ")" to close header(, found ","`},
		{`has(model)`, `1:5: has needs tags.<key> or header("Name")`},
		{`has("x")`, `1:5: has needs tags.<key> or header("Name")`},
		{`has(tags.a == "b")`, `1:12: expected ")" to close has(, found "=="`},
		{`has()`, `1:5: expected an operand, found ")"`},
		// Limits.
		{long, `1:1025: expression is 1035 bytes, more than the limit of 1024`},
		{strings.Repeat("(", 100000), `1:1025: expression is 100000 bytes, more than the limit of 1024`},
		{strings.Repeat("(", MaxDepth+1) + "stream" + strings.Repeat(")", MaxDepth+1), `1:33: expression is nested more than 32 levels deep`},
		{strings.Repeat("!", MaxDepth+1) + "stream", `1:33: expression is nested more than 32 levels deep`},
		{strings.Repeat("!", 1000), `1:33: expression is nested more than 32 levels deep`},
		{strings.Repeat("(", 1000), `1:33: expression is nested more than 32 levels deep`},
		{strings.Repeat("glob(", 40), `1:161: expression is nested more than 32 levels deep`},
		{strings.Repeat("stream && ", 64) + "stream", `1:641: expression has more than 128 nodes`},
		{"stream &&\n  model == 1", `2:9: == needs operands of the same type, got string and number`},
		{"stream &&\n\n\tstream @", `3:9: unexpected character '@'`},
	}
	for _, tc := range cases {
		p, err := Compile(tc.src)
		if err == nil {
			t.Errorf("Compile(%q) = %q, want error %q", trunc(tc.src), p, tc.want)
			continue
		}
		var ce *Error
		if !errors.As(err, &ce) {
			t.Errorf("Compile(%q) error %T is not *Error", trunc(tc.src), err)
			continue
		}
		if err.Error() != tc.want {
			t.Errorf("Compile(%q) error\n got  %s\n want %s", trunc(tc.src), err, tc.want)
		}
		if n := len(ce.Msg); n > 160 {
			t.Errorf("Compile(%q) message is %d bytes", trunc(tc.src), n)
		}
	}
}

// trunc shortens long test sources in failure messages.
func trunc(s string) string {
	if len(s) > 60 {
		return s[:60] + "..."
	}
	return s
}

// TestLimitsAccepted checks the largest accepted inputs.
func TestLimitsAccepted(t *testing.T) {
	list := `model in [` + strings.Repeat(`"a",`, MaxListLen-1) + `"gpt-5"]`
	cases := []string{
		strings.Repeat("(", MaxDepth) + "stream" + strings.Repeat(")", MaxDepth),
		strings.Repeat("!", MaxDepth) + "stream",
		strings.Repeat("stream && ", 63) + "stream", // 64 + 63 = 127 nodes
		list,
		`model == "` + strings.Repeat("a", MaxLen-12) + `"`,
	}
	for _, src := range cases {
		if _, err := Compile(src); err != nil {
			t.Errorf("Compile(%q): %v", trunc(src), err)
		}
	}
	if p, _ := Compile(list); p == nil || !p.Eval(baseEnv()) {
		t.Error("64-element list does not match its last element")
	}
}

func TestReads(t *testing.T) {
	cases := []struct {
		src           string
		content, time bool
	}{
		{`stream`, false, false},
		{`model == "a" && profile == "b" && key.id == "c" && tags.x == "" && header("x") == ""`, false, false},
		{`"a" in key.tags || has_tools || has_images || has(tags.x) || has(header("y"))`, false, false},
		{`glob(model, "a*")`, false, false},
		{`task == "code"`, true, false},
		{`glob(task, "c*")`, true, false},
		{`task in ["a", "b"]`, true, false},
		{`difficulty > 0.5`, true, false},
		{`stream || difficulty > 0.5`, true, false},
		{`est_input_tokens > 100`, true, false},
		{`false && est_input_tokens > 100`, true, false},
		{`time.hour < 9`, false, true},
		{`time.weekday in [0, 6]`, false, true},
		{`!(time.weekday == 0)`, false, true},
		{`time.hour > 9 && difficulty < 0.2`, true, true},
	}
	for _, tc := range cases {
		p, err := Compile(tc.src)
		if err != nil {
			t.Fatalf("Compile(%q): %v", tc.src, err)
		}
		if p.ReadsContent() != tc.content || p.ReadsTime() != tc.time {
			t.Errorf("%q: ReadsContent %v ReadsTime %v, want %v %v", tc.src, p.ReadsContent(), p.ReadsTime(), tc.content, tc.time)
		}
	}
}

func TestExplain(t *testing.T) {
	cases := []struct {
		src     string
		ok      bool
		failing string
	}{
		{`stream`, true, ""},
		{`has_tools`, false, "has_tools"},
		{`stream && has_tools`, false, "has_tools"},
		{`has_tools && stream`, false, "has_tools"},
		{`stream && has_images && model == "x"`, false, `model == "x"`},
		{`stream && ( has_images && ( difficulty > 0.9 || has_tools ) )`, false, `difficulty > 0.9 || has_tools`},
		{`stream && (has_images && (tags.team == "x" && stream))`, false, `tags.team == "x"`},
		{`has_tools || model == "x"`, false, `has_tools || model == "x"`},
		{`!stream`, false, `!stream`},
		{`!(stream && has_images)`, false, `!(stream && has_images)`},
		{`model == "gpt-5" &&   glob(model, "o*")  `, false, `glob(model, "o*")`},
		{`"x" in key.tags && stream`, false, `"x" in key.tags`},
		{`stream && has(tags.nope)`, false, `has(tags.nope)`},
		{"stream &&\n  (time.hour < 9\n   || time.hour > 17)", false, "time.hour < 9\n   || time.hour > 17"},
		{`false`, false, `false`},
		{`(false)`, false, `false`},
		{`stream && (false)`, false, `false`},
	}
	for _, tc := range cases {
		p, err := Compile(tc.src)
		if err != nil {
			t.Fatalf("Compile(%q): %v", tc.src, err)
		}
		ok, failing := p.Explain(baseEnv())
		if ok != tc.ok || failing != tc.failing {
			t.Errorf("Explain(%q) = %v, %q; want %v, %q", tc.src, ok, failing, tc.ok, tc.failing)
		}
	}
}

// allKinds is an expression that uses every attribute, function and
// operator kind.
const allKinds = `model == "gpt-5" && profile != "cheap" && task in ["code", "chat"]
	&& difficulty >= 0.5 && key.id == "key_1" && "batch" in key.tags
	&& tags.team == "search" && has(tags.env) && header("x-team") == "alpha"
	&& has(header("content-type")) && stream && !has_tools && has_images
	&& est_input_tokens < 100000 && time.hour >= 9 && time.hour <= 17
	&& time.weekday in [1, 2, 3, 4, 5] && glob(model, "gpt-*")
	&& tags.env in ["a", "b", "c", "d", "e", "f", "g", "h", "i", "prod"]
	&& (has_tools || difficulty > 0.1) && model != profile && est_input_tokens > difficulty
	&& stream == has_images`

func TestEvalAllocs(t *testing.T) {
	p, err := Compile(allKinds)
	if err != nil {
		t.Fatal(err)
	}
	env := baseEnv()
	if !p.Eval(env) {
		_, failing := p.Explain(env)
		t.Fatalf("allKinds does not hold; failing %q", failing)
	}
	if n := testing.AllocsPerRun(1000, func() { p.Eval(env) }); n != 0 {
		t.Errorf("Eval allocates %v times per run, want 0", n)
	}
	env.Model = "claude"
	if p.Eval(env) {
		t.Fatal("allKinds holds for another model")
	}
	if n := testing.AllocsPerRun(1000, func() { p.Eval(env) }); n != 0 {
		t.Errorf("failing Eval allocates %v times per run, want 0", n)
	}
	if n := testing.AllocsPerRun(1000, func() { p.Eval(nil) }); n != 0 {
		t.Errorf("Eval(nil) allocates %v times per run, want 0", n)
	}
}

func TestConcurrentEval(t *testing.T) {
	p, err := Compile(allKinds)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan bool)
	for range 8 {
		go func() {
			env := baseEnv()
			ok := true
			for range 1000 {
				ok = ok && p.Eval(env)
				if r, _ := p.Explain(env); !r {
					ok = false
				}
			}
			done <- ok
		}()
	}
	for range 8 {
		if !<-done {
			t.Error("concurrent Eval disagreed")
		}
	}
}

func BenchmarkEval(b *testing.B) {
	p, err := Compile(allKinds)
	if err != nil {
		b.Fatal(err)
	}
	env := baseEnv()
	b.ReportAllocs()
	for b.Loop() {
		p.Eval(env)
	}
}

func BenchmarkCompile(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if _, err := Compile(allKinds); err != nil {
			b.Fatal(err)
		}
	}
}
