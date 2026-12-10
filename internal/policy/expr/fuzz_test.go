package expr

import (
	"errors"
	"math"
	"strings"
	"testing"
)

// fuzzSeeds are sources that cover the grammar, valid and not.
var fuzzSeeds = []string{
	``, ` `, `true`, `false`, `stream`, `!stream`, `!!stream`, `(stream)`,
	`model == "gpt-5"`, `model != ""`, `profile == "a" && task == "b"`,
	`difficulty > 0.5`, `difficulty <= -1.25`, `est_input_tokens >= 100000`,
	`time.hour < 9 || time.hour > 17`, `time.weekday in [0, 6]`,
	`key.id == "k"`, `"batch" in key.tags`, `tags.team == "x"`, `tags.a.b-c == ""`,
	`has(tags.team)`, `has(header("x-team"))`, `header("X-Team") == "a"`,
	`glob(model, "gpt-*")`, `glob(header("x"), "[a-c]?")`, `glob(model, "[")`,
	`model in ["a", "b"]`, `difficulty in [1, 2.5, -3]`, `model in []`,
	`model in ["a", 1]`, `model == 1`, `model`, `key.tags`, `[1]`,
	`stream && has_tools || has_images`, `stream && (has_tools || !has_images)`,
	`model == "a" == stream`, `"unterminated`, `"bad \q escape"`, "\"ctl\x01\"",
	`1e5 > difficulty`, `0x1 == 1`, `1. == 1`, `- 1 == 1`, `tags. == ""`, `tags.Bad == ""`,
	`modl == "x"`, `foo(1)`, `header == ""`, `has(model)`, `glob(model, model)`,
	`header("bad name") == ""`, `((((((((stream))))))))`, `!!!!!!!!!!stream`,
	strings.Repeat("(", 40), strings.Repeat("!", 40), strings.Repeat("glob(", 40),
	strings.Repeat("stream && ", 70) + "stream", "\xff", "model == \"\xc3\"",
	allKinds, `a = b`, `a & b`, `a | b`, `@`, "stream\n&&\n\tstream",
}

// fuzzEnvs are the environments compiled fuzz inputs are evaluated in.
func fuzzEnvs() []*Env {
	return []*Env{
		nil,
		{},
		baseEnv(),
		{Difficulty: math.NaN(), Hour: -1, Weekday: 99, EstInputTokens: math.MaxInt64},
		{Difficulty: math.Inf(-1), Tags: map[string]string{"": ""}, Header: map[string][]string{"": nil}},
	}
}

func FuzzCompile(f *testing.F) {
	for _, s := range fuzzSeeds {
		f.Add(s)
	}
	envs := fuzzEnvs()
	f.Fuzz(func(t *testing.T, src string) {
		p, err := Compile(src)
		if err != nil {
			var ce *Error
			if !errors.As(err, &ce) {
				t.Fatalf("error %T is not *Error", err)
			}
			if ce.Line < 1 || ce.Col < 1 || ce.Col > MaxLen+1 {
				t.Fatalf("error position %d:%d out of range", ce.Line, ce.Col)
			}
			if len(ce.Msg) > 200 {
				t.Fatalf("error message is %d bytes: %s", len(ce.Msg), ce.Msg)
			}
			if p != nil {
				t.Fatal("Compile returned a program and an error")
			}
			return
		}
		if p.String() != src {
			t.Fatalf("String() = %q, want %q", p.String(), src)
		}
		for _, env := range envs {
			got := p.Eval(env)
			ok, failing := p.Explain(env)
			if ok != got {
				t.Fatalf("Explain = %v, Eval = %v", ok, got)
			}
			if ok != (failing == "") {
				t.Fatalf("Explain = %v, %q", ok, failing)
			}
			if !strings.Contains(src, failing) {
				t.Fatalf("failing %q is not part of the source", failing)
			}
		}
	})
}

// fuzzPrograms are the expressions FuzzEval evaluates.
var fuzzPrograms = []string{
	allKinds,
	`model == profile || task != key.id`,
	`difficulty > 0.5 && difficulty <= 1 || est_input_tokens < -3`,
	`time.hour in [0, 23] || time.weekday == 6 || !(time.hour >= 12)`,
	`tags.t == "x" || has(tags.t) && glob(tags.t, "a*b?[c-e]")`,
	`header("x-a") == model || has(header("x-a")) && glob(header("x-a"), "*")`,
	`model in ["a", "b", "c", "d", "e", "f", "g", "h", "i", "j"] || profile in ["x", "y"]`,
	`key.id in key.tags || model in key.tags`,
	`stream == has_tools && has_images != stream || !stream`,
	`difficulty in [0.5, -1, 1000000] || est_input_tokens in [0, 1, 2]`,
	`glob(model, "*") && glob(task, "\\*") && glob(key.id, "[!a]")`,
}

func FuzzEval(f *testing.F) {
	f.Add("gpt-5", "balanced", "code", 0.75, "key_1", "batch", "t", "ab", "X-A", "v", true, false, true, int64(1500), 14, 3)
	f.Add("", "", "", 0.0, "", "", "", "", "", "", false, false, false, int64(0), 0, 0)
	f.Add("a", "a", "a", -1.5, "a", "a", "t", "aXbc", "x-a", "a", false, true, false, int64(-1), 23, 6)
	f.Add("j", "y", "*", math.NaN(), "k", "k", "t", "", "X-A", "", true, true, true, int64(math.MaxInt64), -5, 100)
	f.Add("é", "\x00", "\xff", math.Inf(1), "key", "model", "a.b", "a*b?c", "Content-Type", "x/y", true, false, false, int64(math.MinInt64), 12, 1)
	progs := make([]*Program, len(fuzzPrograms))
	for i, src := range fuzzPrograms {
		p, err := Compile(src)
		if err != nil {
			f.Fatalf("Compile(%q): %v", src, err)
		}
		progs[i] = p
	}
	f.Fuzz(func(t *testing.T, model, profile, task string, difficulty float64, keyID, keyTag, tagKey, tagVal, headerName, headerVal string,
		stream, tools, images bool, tokens int64, hour, weekday int) {
		env := &Env{
			Model: model, Profile: profile, Task: task, Difficulty: difficulty,
			KeyID: keyID, KeyTags: []string{keyTag},
			Tags:   map[string]string{tagKey: tagVal},
			Header: map[string][]string{headerName: {headerVal}},
			Stream: stream, HasTools: tools, HasImages: images,
			EstInputTokens: tokens, Hour: hour, Weekday: weekday,
		}
		for _, p := range progs {
			got := p.Eval(env)
			ok, failing := p.Explain(env)
			if ok != got || ok != (failing == "") {
				t.Fatalf("%q: Eval = %v, Explain = %v, %q", p, got, ok, failing)
			}
		}
	})
}
