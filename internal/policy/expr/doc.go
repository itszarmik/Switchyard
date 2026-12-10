// Package expr implements the rule-expression language of policy rules
// (DESIGN §13, PLAN P18): the condition a rule's `when:` field holds, ANDed
// with the rule's match block.
//
// The language is small and hand-written so that it is safe to accept from
// tenants: it has no regular expressions, loops, arithmetic or user
// functions, every expression is parsed and type-checked once by [Compile],
// and a compiled [Program] evaluates without allocating.
//
// # Grammar
//
// In EBNF, lowest precedence first:
//
//	expr       = and { "||" and } .
//	and        = unary { "&&" unary } .
//	unary      = "!" unary | comparison .
//	comparison = primary [ cmpop primary ] .           (does not chain)
//	cmpop      = "==" | "!=" | "<" | "<=" | ">" | ">=" | "in" .
//	primary    = literal | list | attribute | call | "(" expr ")" .
//	literal    = string | number | "true" | "false" .
//	list       = "[" literal { "," literal } "]" .       (1 to 64 strings or 1 to 64 numbers)
//	attribute  = "model" | "profile" | "task" | "difficulty" | "key.id" | "key.tags"
//	           | "tags." tagkey | "stream" | "has_tools" | "has_images"
//	           | "est_input_tokens" | "time.hour" | "time.weekday" .
//	call       = "header" "(" string ")"
//	           | "glob" "(" expr "," string ")"
//	           | "has" "(" ( "tags." tagkey | "header" "(" string ")" ) ")" .
//	string     = `"` { char | `\"` | `\\` | `\n` | `\t` } `"` .
//	number     = [ "-" ] digit { digit } [ "." digit { digit } ] .
//	tagkey     = [a-z0-9] [a-z0-9_.-]{0,31} .
//
// Whitespace (space, tab, newline, carriage return) separates tokens and is
// otherwise ignored. Numbers are float64; exponents, hexadecimal, NaN and
// infinities are not numbers. Strings reject control characters and every
// escape other than the four above.
//
// # Types
//
// Every expression has one of the types bool, string, number, string list,
// number list or string set, and the whole expression must be bool.
//
//   - model, profile, task, key.id, tags.<key> and header("Name") are
//     strings; an absent tag or header reads as "". A header reads its first
//     value, and its name is canonicalized when the expression is compiled,
//     so header("x-team") reads X-Team.
//   - difficulty, est_input_tokens, time.hour (0-23, UTC) and time.weekday
//     (0-6, UTC, Sunday is 0) are numbers.
//   - stream, has_tools and has_images are bools.
//   - key.tags is a string set and is only valid on the right of in.
//   - glob(s, "pattern") reports whether the string s matches the pattern
//     with path.Match semantics; the pattern must be a string literal and is
//     validated at compile time.
//   - has(tags.<key>) and has(header("Name")) report whether the tag or
//     header is present, which tells an absent value from an empty one.
//
// == and != need two operands of the same type (string, number or bool);
// < <= > >= need numbers; x in [list] needs x to have the list's element
// type; s in key.tags needs a string; && || and ! need bools. && and ||
// short-circuit.
//
// # Limits
//
// Source longer than [MaxLen] bytes, more than [MaxDepth] levels of nesting
// or more than [MaxNodes] nodes is rejected at compile time. A level of
// nesting is opened by each parenthesized group, each operand of ! and each
// function call's argument list; && and || chains are flat. A node is each
// literal (including each list element), list, attribute, function call and
// operator. Because the limits are checked while the parser descends, no
// input can exhaust the stack.
//
// # Errors
//
// Compile errors are *[Error] values that carry a 1-based line and column,
// with columns counted in bytes, and print as "line:col: message". A message
// quotes at most 32 bytes of the source.
package expr
