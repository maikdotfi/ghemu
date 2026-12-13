package ghemu

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Workflow expressions, as far as Sofa's generated workflows use them: the
// job's if:, ${{ }} in env:, run:, run-name: and concurrency. Literals,
// contexts (github, inputs, secrets, env, vars, runner), property access,
// ! == != < <= > >= && || and parentheses, and the functions contains,
// startsWith, endsWith, format, join, fromJSON, toJSON, success, always,
// failure and cancelled. Comparisons follow GitHub's: strings ignore case,
// mixed types compare as numbers.

type exprParser struct {
	toks []string
	i    int
	ctx  map[string]any
}

// evalExpr evaluates one expression, with or without its ${{ }}.
func evalExpr(src string, ctx map[string]any) (v any, err error) {
	s := strings.TrimSpace(src)
	if strings.HasPrefix(s, "${{") && strings.HasSuffix(s, "}}") && strings.Count(s, "${{") == 1 {
		s = strings.TrimSpace(s[3 : len(s)-2])
	}
	toks, err := lexExpr(s)
	if err != nil {
		return nil, err
	}
	defer func() {
		if r := recover(); r != nil {
			v, err = nil, fmt.Errorf("expression %q: %v", src, r)
		}
	}()
	p := &exprParser{toks: toks, ctx: ctx}
	v = p.or()
	if p.i != len(p.toks) {
		return nil, fmt.Errorf("expression %q: unexpected %q", src, p.toks[p.i])
	}
	return v, nil
}

// interpolate replaces each ${{ expr }} in s with its value as a string.
func interpolate(s string, ctx map[string]any) (string, error) {
	var b strings.Builder
	for {
		i := strings.Index(s, "${{")
		if i < 0 {
			b.WriteString(s)
			return b.String(), nil
		}
		j := strings.Index(s[i:], "}}")
		if j < 0 {
			return "", fmt.Errorf("unclosed ${{ in %q", s)
		}
		v, err := evalExpr(s[i+3:i+j], ctx)
		if err != nil {
			return "", err
		}
		b.WriteString(s[:i])
		b.WriteString(exprString(v))
		s = s[i+j+2:]
	}
}

func lexExpr(s string) ([]string, error) {
	var toks []string
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '\'':
			j := i + 1
			for {
				if j >= len(s) {
					return nil, fmt.Errorf("unclosed string in %q", s)
				}
				if s[j] == '\'' {
					if j+1 < len(s) && s[j+1] == '\'' {
						j += 2
						continue
					}
					break
				}
				j++
			}
			toks = append(toks, s[i:j+1])
			i = j + 1
		case strings.HasPrefix(s[i:], "==") || strings.HasPrefix(s[i:], "!=") || strings.HasPrefix(s[i:], "&&") ||
			strings.HasPrefix(s[i:], "||") || strings.HasPrefix(s[i:], "<=") || strings.HasPrefix(s[i:], ">="):
			toks = append(toks, s[i:i+2])
			i += 2
		case strings.ContainsRune("!<>().,[]", rune(c)):
			toks = append(toks, string(c))
			i++
		case c == '_' || c == '-' || c == '+' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z':
			j := i + 1
			for j < len(s) && (s[j] == '_' || s[j] == '-' || s[j] == '.' && c >= '0' && c <= '9' ||
				s[j] >= '0' && s[j] <= '9' || s[j] >= 'a' && s[j] <= 'z' || s[j] >= 'A' && s[j] <= 'Z') {
				j++
			}
			toks = append(toks, s[i:j])
			i = j
		default:
			return nil, fmt.Errorf("unexpected %q in %q", c, s)
		}
	}
	return toks, nil
}

func (p *exprParser) peek() string {
	if p.i < len(p.toks) {
		return p.toks[p.i]
	}
	return ""
}

func (p *exprParser) next() string {
	t := p.peek()
	if t == "" {
		panic("unexpected end")
	}
	p.i++
	return t
}

func (p *exprParser) expect(t string) {
	if got := p.next(); got != t {
		panic(fmt.Sprintf("want %q, got %q", t, got))
	}
}

func (p *exprParser) or() any {
	v := p.and()
	for p.peek() == "||" {
		p.next()
		r := p.and()
		if !truthy(v) {
			v = r
		}
	}
	return v
}

func (p *exprParser) and() any {
	v := p.cmp()
	for p.peek() == "&&" {
		p.next()
		r := p.cmp()
		if truthy(v) {
			v = r
		}
	}
	return v
}

func (p *exprParser) cmp() any {
	v := p.unary()
	for {
		switch op := p.peek(); op {
		case "==", "!=":
			p.next()
			eq := looseEqual(v, p.unary())
			v = eq == (op == "==")
		case "<", "<=", ">", ">=":
			p.next()
			r := p.unary()
			a, b := toNumber(v), toNumber(r)
			if as, ok := v.(string); ok {
				if bs, ok := r.(string); ok {
					c := strings.Compare(strings.ToLower(as), strings.ToLower(bs))
					a, b = float64(c), 0
				}
			}
			switch op {
			case "<":
				v = a < b
			case "<=":
				v = a <= b
			case ">":
				v = a > b
			default:
				v = a >= b
			}
		default:
			return v
		}
	}
}

func (p *exprParser) unary() any {
	if p.peek() == "!" {
		p.next()
		return !truthy(p.unary())
	}
	return p.postfix()
}

func (p *exprParser) postfix() any {
	v := p.primary()
	for {
		switch p.peek() {
		case ".":
			p.next()
			v = property(v, p.next())
		case "[":
			p.next()
			k := p.or()
			p.expect("]")
			if a, ok := v.([]any); ok {
				n := int(toNumber(k))
				if n >= 0 && n < len(a) {
					v = a[n]
				} else {
					v = nil
				}
			} else {
				v = property(v, exprString(k))
			}
		default:
			return v
		}
	}
}

func (p *exprParser) primary() any {
	t := p.next()
	switch {
	case t == "(":
		v := p.or()
		p.expect(")")
		return v
	case strings.HasPrefix(t, "'"):
		return strings.ReplaceAll(t[1:len(t)-1], "''", "'")
	case t == "true":
		return true
	case t == "false":
		return false
	case t == "null":
		return nil
	case t[0] >= '0' && t[0] <= '9' || t[0] == '-' || t[0] == '+':
		f, err := strconv.ParseFloat(t, 64)
		if err != nil {
			panic("bad number " + t)
		}
		return f
	}
	if p.peek() == "(" {
		p.next()
		var args []any
		for p.peek() != ")" {
			args = append(args, p.or())
			if p.peek() == "," {
				p.next()
			}
		}
		p.expect(")")
		return callFunc(t, args)
	}
	return property(p.ctx, t)
}

func property(v any, name string) any {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	if x, ok := m[name]; ok {
		return x
	}
	for k, x := range m {
		if strings.EqualFold(k, name) {
			return x
		}
	}
	return nil
}

func callFunc(name string, args []any) any {
	arg := func(i int) any {
		if i < len(args) {
			return args[i]
		}
		return nil
	}
	switch strings.ToLower(name) {
	case "contains":
		if a, ok := arg(0).([]any); ok {
			for _, x := range a {
				if looseEqual(x, arg(1)) {
					return true
				}
			}
			return false
		}
		return strings.Contains(strings.ToLower(exprString(arg(0))), strings.ToLower(exprString(arg(1))))
	case "startswith":
		return strings.HasPrefix(strings.ToLower(exprString(arg(0))), strings.ToLower(exprString(arg(1))))
	case "endswith":
		return strings.HasSuffix(strings.ToLower(exprString(arg(0))), strings.ToLower(exprString(arg(1))))
	case "format":
		s := exprString(arg(0))
		for i := 1; i < len(args); i++ {
			s = strings.ReplaceAll(s, "{"+strconv.Itoa(i-1)+"}", exprString(args[i]))
		}
		return s
	case "join":
		a, ok := arg(0).([]any)
		if !ok {
			return exprString(arg(0))
		}
		sep := ","
		if len(args) > 1 {
			sep = exprString(arg(1))
		}
		parts := make([]string, len(a))
		for i, x := range a {
			parts[i] = exprString(x)
		}
		return strings.Join(parts, sep)
	case "fromjson":
		var v any
		if err := json.Unmarshal([]byte(exprString(arg(0))), &v); err != nil {
			panic("fromJSON: " + err.Error())
		}
		return v
	case "tojson":
		b, _ := json.MarshalIndent(arg(0), "", "  ")
		return string(b)
	case "success", "always":
		return true
	case "failure", "cancelled":
		return false
	}
	panic("unknown function " + name)
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0 && !math.IsNaN(x)
	case string:
		return x != ""
	}
	return true
}

func toNumber(v any) float64 {
	switch x := v.(type) {
	case nil:
		return 0
	case bool:
		if x {
			return 1
		}
		return 0
	case float64:
		return x
	case string:
		if strings.TrimSpace(x) == "" {
			return 0
		}
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err != nil {
			return math.NaN()
		}
		return f
	}
	return math.NaN()
}

func looseEqual(a, b any) bool {
	as, aok := a.(string)
	bs, bok := b.(string)
	if aok && bok {
		return strings.EqualFold(as, bs)
	}
	switch a.(type) {
	case map[string]any, []any:
		return false
	}
	switch b.(type) {
	case map[string]any, []any:
		return false
	}
	if a == nil && b == nil {
		return true
	}
	return toNumber(a) == toNumber(b)
}

func exprString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	b, _ := json.MarshalIndent(v, "", "  ")
	return string(b)
}
