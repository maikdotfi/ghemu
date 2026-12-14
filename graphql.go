package ghemu

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// GraphQL, at /api/graphql as on GitHub Enterprise Server: enough of
// GitHub's schema for the gh CLI's everyday commands (pull requests, issues,
// labels, the repo and the viewer). Documents are parsed and executed
// dynamically against the resolvers in graphql_schema.go; a field ghemu does
// not know is an error, as it is on GitHub, so a gap shows up at once. The
// schema introspection gh does to detect features (__type(name:) { fields
// { name } }) is answered from the same resolvers.

// gqlNode is a value of a GraphQL object type.
type gqlNode struct {
	typ string
	v   any
}

// gqlResolver resolves one field of a type, given the parent's value.
type gqlResolver func(x *gqlExec, src any, args map[string]any) (any, error)

// gqlTypes maps type → field → resolver. Fields of a plain obj (a map) are
// its keys, for small value types such as PageInfo.
var gqlTypes = map[string]map[string]gqlResolver{}

// gqlImplements lists the interfaces and unions a type belongs to, for
// fragments "... on Interface".
var gqlImplements = map[string][]string{}

func gqlType(name string, fields map[string]gqlResolver, implements ...string) {
	if gqlTypes[name] == nil {
		gqlTypes[name] = map[string]gqlResolver{}
	}
	for k, v := range fields {
		gqlTypes[name][k] = v
	}
	gqlImplements[name] = append(gqlImplements[name], implements...)
}

// gqlError is a GraphQL error, with GitHub's type (NOT_FOUND, FORBIDDEN,
// UNPROCESSABLE, ...).
type gqlError struct {
	typ, msg string
}

func (g *gqlError) Error() string { return g.msg }

func gqlErrorf(typ, format string, args ...any) *gqlError {
	return &gqlError{typ: typ, msg: fmt.Sprintf(format, args...)}
}

// gqlFromREST turns a REST error from a shared operation into a GraphQL one.
func gqlFromREST(err *Error) error {
	if err == nil {
		return nil
	}
	msg := err.Message
	for _, d := range err.Errors {
		if m, ok := d["message"].(string); ok {
			msg = m
		}
	}
	typ := "UNPROCESSABLE"
	switch err.Status {
	case http.StatusNotFound:
		typ = "NOT_FOUND"
	case http.StatusForbidden:
		typ = "FORBIDDEN"
	}
	return &gqlError{typ: typ, msg: msg}
}

// ---- documents ----

type gqlDoc struct {
	ops   []*gqlOp
	frags map[string]*gqlFrag
}

type gqlOp struct {
	kind, name string
	vars       []gqlVarDef
	sel        []*gqlSel
}

type gqlVarDef struct {
	name   string
	def    any
	hasDef bool
}

type gqlFrag struct {
	on  string
	sel []*gqlSel
}

// gqlSel is a field, a fragment spread (spread set) or an inline fragment
// (inline set, on its type condition or "").
type gqlSel struct {
	alias, name string
	args        map[string]any
	sel         []*gqlSel
	spread      string
	inline      bool
	on          string
	dirs        map[string]map[string]any
}

func (s *gqlSel) key() string {
	if s.alias != "" {
		return s.alias
	}
	return s.name
}

// gqlVar and gqlEnum are unresolved values in a document.
type gqlVar string
type gqlEnum string

type gqlParser struct {
	src  string
	pos  int
	tok  string // the current token; "" at the end
	kind byte   // 'p' punctuator, 'n' name, 's' string, 'i' int, 'f' float
	val  string // a string token's value
}

func parseGraphQL(src string) (doc *gqlDoc, err error) {
	defer func() {
		if r := recover(); r != nil {
			pe, ok := r.(gqlParseError)
			if !ok {
				panic(r)
			}
			doc, err = nil, pe
		}
	}()
	p := &gqlParser{src: src}
	p.next()
	doc = &gqlDoc{frags: map[string]*gqlFrag{}}
	for p.tok != "" {
		switch {
		case p.tok == "{":
			doc.ops = append(doc.ops, &gqlOp{kind: "query", sel: p.selectionSet()})
		case p.kind == 'n' && (p.tok == "query" || p.tok == "mutation" || p.tok == "subscription"):
			op := &gqlOp{kind: p.tok}
			p.next()
			if p.kind == 'n' {
				op.name = p.tok
				p.next()
			}
			if p.tok == "(" {
				p.next()
				for p.tok != ")" {
					p.expect("$")
					v := gqlVarDef{name: p.name()}
					p.expect(":")
					p.typeRef()
					if p.tok == "=" {
						p.next()
						v.def, v.hasDef = p.value(true), true
					}
					p.directives()
					op.vars = append(op.vars, v)
				}
				p.next()
			}
			p.directives()
			op.sel = p.selectionSet()
			doc.ops = append(doc.ops, op)
		case p.kind == 'n' && p.tok == "fragment":
			p.next()
			name := p.name()
			if p.name() != "on" {
				p.fail("expected on")
			}
			f := &gqlFrag{on: p.name()}
			p.directives()
			f.sel = p.selectionSet()
			doc.frags[name] = f
		default:
			p.fail("unexpected " + strconv.Quote(p.tok))
		}
	}
	return doc, nil
}

type gqlParseError string

func (e gqlParseError) Error() string { return string(e) }

func (p *gqlParser) fail(msg string) {
	line := 1 + strings.Count(p.src[:min(p.pos, len(p.src))], "\n")
	panic(gqlParseError(fmt.Sprintf("Parse error on line %d: %s", line, msg)))
}

func (p *gqlParser) next() {
	s := p.src
	for p.pos < len(s) {
		c := s[p.pos]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == ',' || c == 0xEF || c == 0xBB || c == 0xBF {
			p.pos++
		} else if c == '#' {
			for p.pos < len(s) && s[p.pos] != '\n' {
				p.pos++
			}
		} else {
			break
		}
	}
	if p.pos >= len(s) {
		p.tok, p.kind = "", 0
		return
	}
	start := p.pos
	c := s[p.pos]
	switch {
	case strings.HasPrefix(s[p.pos:], "..."):
		p.pos += 3
		p.tok, p.kind = "...", 'p'
	case strings.ContainsRune("!$()&:=@[]{}|", rune(c)):
		p.pos++
		p.tok, p.kind = string(c), 'p'
	case c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z':
		for p.pos < len(s) && (s[p.pos] == '_' || s[p.pos] >= 'a' && s[p.pos] <= 'z' || s[p.pos] >= 'A' && s[p.pos] <= 'Z' || s[p.pos] >= '0' && s[p.pos] <= '9') {
			p.pos++
		}
		p.tok, p.kind = s[start:p.pos], 'n'
	case c == '-' || c >= '0' && c <= '9':
		p.pos++
		p.kind = 'i'
		for p.pos < len(s) && strings.IndexByte("0123456789.eE+-", s[p.pos]) >= 0 {
			if strings.IndexByte(".eE", s[p.pos]) >= 0 {
				p.kind = 'f'
			}
			p.pos++
		}
		p.tok = s[start:p.pos]
	case strings.HasPrefix(s[p.pos:], `"""`):
		end := strings.Index(s[p.pos+3:], `"""`)
		if end < 0 {
			p.fail("unterminated string")
		}
		p.val = blockString(strings.ReplaceAll(s[p.pos+3:p.pos+3+end], `\"""`, `"""`))
		p.pos += 6 + end
		p.tok, p.kind = s[start:p.pos], 's'
	case c == '"':
		p.pos++
		var b strings.Builder
		for {
			if p.pos >= len(s) || s[p.pos] == '\n' {
				p.fail("unterminated string")
			}
			ch := s[p.pos]
			if ch == '"' {
				p.pos++
				break
			}
			if ch != '\\' {
				r, n := utf8.DecodeRuneInString(s[p.pos:])
				b.WriteRune(r)
				p.pos += n
				continue
			}
			if p.pos+1 >= len(s) {
				p.fail("unterminated string")
			}
			esc := s[p.pos+1]
			p.pos += 2
			switch esc {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'r':
				b.WriteByte('\r')
			case 'b':
				b.WriteByte('\b')
			case 'f':
				b.WriteByte('\f')
			case 'u':
				if p.pos+4 > len(s) {
					p.fail("bad escape")
				}
				n, err := strconv.ParseUint(s[p.pos:p.pos+4], 16, 32)
				if err != nil {
					p.fail("bad escape")
				}
				b.WriteRune(rune(n))
				p.pos += 4
			default:
				b.WriteByte(esc)
			}
		}
		p.tok, p.kind, p.val = s[start:p.pos], 's', b.String()
	default:
		p.fail("unexpected character " + strconv.Quote(string(c)))
	}
}

// blockString removes a block string's common indentation and its blank
// first and last lines.
func blockString(raw string) string {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	indent := -1
	for _, l := range lines[1:] {
		t := strings.TrimLeft(l, " \t")
		if t == "" {
			continue
		}
		if n := len(l) - len(t); indent < 0 || n < indent {
			indent = n
		}
	}
	for i := 1; i < len(lines) && indent > 0; i++ {
		if len(lines[i]) >= indent {
			lines[i] = lines[i][indent:]
		}
	}
	for len(lines) > 0 && strings.TrimSpace(lines[0]) == "" {
		lines = lines[1:]
	}
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	return strings.Join(lines, "\n")
}

func (p *gqlParser) expect(tok string) {
	if p.tok != tok || p.kind != 'p' {
		p.fail(fmt.Sprintf("expected %q, found %q", tok, p.tok))
	}
	p.next()
}

func (p *gqlParser) name() string {
	if p.kind != 'n' {
		p.fail(fmt.Sprintf("expected a name, found %q", p.tok))
	}
	n := p.tok
	p.next()
	return n
}

func (p *gqlParser) typeRef() {
	if p.tok == "[" {
		p.next()
		p.typeRef()
		p.expect("]")
	} else {
		p.name()
	}
	if p.tok == "!" {
		p.next()
	}
}

func (p *gqlParser) directives() map[string]map[string]any {
	var dirs map[string]map[string]any
	for p.tok == "@" {
		p.next()
		if dirs == nil {
			dirs = map[string]map[string]any{}
		}
		name := p.name()
		dirs[name] = p.arguments()
	}
	return dirs
}

func (p *gqlParser) arguments() map[string]any {
	args := map[string]any{}
	if p.tok != "(" {
		return args
	}
	p.next()
	for p.tok != ")" {
		name := p.name()
		p.expect(":")
		args[name] = p.value(false)
	}
	p.next()
	return args
}

func (p *gqlParser) value(constant bool) any {
	switch p.kind {
	case 'p':
		switch p.tok {
		case "$":
			if constant {
				p.fail("variable in a constant")
			}
			p.next()
			return gqlVar(p.name())
		case "[":
			p.next()
			list := []any{}
			for p.tok != "]" {
				if p.tok == "" {
					p.fail("unterminated list")
				}
				list = append(list, p.value(constant))
			}
			p.next()
			return list
		case "{":
			p.next()
			o := map[string]any{}
			for p.tok != "}" {
				name := p.name()
				p.expect(":")
				o[name] = p.value(constant)
			}
			p.next()
			return o
		}
	case 's':
		v := p.val
		p.next()
		return v
	case 'i':
		n, err := strconv.ParseInt(p.tok, 10, 64)
		if err != nil {
			p.fail("bad number " + p.tok)
		}
		p.next()
		return n
	case 'f':
		f, err := strconv.ParseFloat(p.tok, 64)
		if err != nil {
			p.fail("bad number " + p.tok)
		}
		p.next()
		return f
	case 'n':
		t := p.tok
		p.next()
		switch t {
		case "true":
			return true
		case "false":
			return false
		case "null":
			return nil
		}
		return gqlEnum(t)
	}
	p.fail(fmt.Sprintf("unexpected %q", p.tok))
	return nil
}

func (p *gqlParser) selectionSet() []*gqlSel {
	p.expect("{")
	var sels []*gqlSel
	for p.tok != "}" {
		if p.tok == "" {
			p.fail("unterminated selection set")
		}
		if p.tok == "..." {
			p.next()
			if p.kind == 'n' && p.tok != "on" {
				s := &gqlSel{spread: p.name()}
				s.dirs = p.directives()
				sels = append(sels, s)
				continue
			}
			s := &gqlSel{inline: true}
			if p.tok == "on" {
				p.next()
				s.on = p.name()
			}
			s.dirs = p.directives()
			s.sel = p.selectionSet()
			sels = append(sels, s)
			continue
		}
		s := &gqlSel{name: p.name()}
		if p.tok == ":" {
			p.next()
			s.alias, s.name = s.name, p.name()
		}
		s.args = p.arguments()
		s.dirs = p.directives()
		if p.tok == "{" {
			s.sel = p.selectionSet()
		}
		sels = append(sels, s)
	}
	p.next()
	return sels
}

// ---- execution ----

// gqlExec executes one request. e.mu is held throughout.
type gqlExec struct {
	e    *Emulator
	c    *call
	doc  *gqlDoc
	vars map[string]any
	errs []any
}

// resolveValue substitutes variables and turns enums into strings.
func (x *gqlExec) resolveValue(v any) any {
	switch t := v.(type) {
	case gqlVar:
		return x.vars[string(t)]
	case gqlEnum:
		return string(t)
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = x.resolveValue(e)
		}
		return out
	case map[string]any:
		out := map[string]any{}
		for k, e := range t {
			out[k] = x.resolveValue(e)
		}
		return out
	}
	return v
}

func (x *gqlExec) args(raw map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range raw {
		out[k] = x.resolveValue(v)
	}
	return out
}

// skipped applies @skip and @include.
func (x *gqlExec) skipped(dirs map[string]map[string]any) bool {
	if d, ok := dirs["skip"]; ok && x.resolveValue(d["if"]) == true {
		return true
	}
	if d, ok := dirs["include"]; ok && x.resolveValue(d["if"]) != true {
		return true
	}
	return false
}

func typeMatches(typ, cond string) bool {
	if cond == "" || cond == typ {
		return true
	}
	for _, i := range gqlImplements[typ] {
		if i == cond {
			return true
		}
	}
	return false
}

// collect flattens fragments into the fields that apply to typ, in order,
// merging fields with the same response key.
func (x *gqlExec) collect(typ string, sels []*gqlSel, out *[]*gqlSel, seen map[string]int) {
	for _, s := range sels {
		if x.skipped(s.dirs) {
			continue
		}
		switch {
		case s.spread != "":
			f := x.doc.frags[s.spread]
			if f != nil && typeMatches(typ, f.on) {
				x.collect(typ, f.sel, out, seen)
			}
		case s.inline:
			if typeMatches(typ, s.on) {
				x.collect(typ, s.sel, out, seen)
			}
		default:
			if i, ok := seen[s.key()]; ok {
				merged := *(*out)[i]
				merged.sel = append(append([]*gqlSel(nil), merged.sel...), s.sel...)
				(*out)[i] = &merged
				continue
			}
			seen[s.key()] = len(*out)
			*out = append(*out, s)
		}
	}
}

func (x *gqlExec) addError(err error, path []any) {
	e := obj{"message": err.Error(), "path": append([]any(nil), path...)}
	if g, ok := err.(*gqlError); ok && g.typ != "" {
		e["type"] = g.typ
	}
	x.errs = append(x.errs, e)
}

// selectObject resolves a selection set on an object value: a gqlNode or a
// plain obj.
func (x *gqlExec) selectObject(v any, sels []*gqlSel, path []any) any {
	typ := ""
	switch t := v.(type) {
	case gqlNode:
		typ = t.typ
	case obj:
		typ, _ = t["__typename"].(string)
	}
	var fields []*gqlSel
	x.collect(typ, sels, &fields, map[string]int{})
	out := obj{}
	for _, f := range fields {
		p := append(path, f.key())
		if f.name == "__typename" {
			out[f.key()] = typ
			continue
		}
		var val any
		var err error
		switch t := v.(type) {
		case gqlNode:
			val, err = x.field(t, f)
		case obj:
			val = t[f.name]
		}
		if err != nil {
			x.addError(err, p)
			out[f.key()] = nil
			continue
		}
		out[f.key()] = x.complete(val, f.sel, p)
	}
	return out
}

func (x *gqlExec) field(n gqlNode, f *gqlSel) (any, error) {
	args := x.args(f.args)
	if c, ok := n.v.(*gqlConn); ok {
		if v, ok := c.field(x, f.name, args); ok {
			return v, nil
		}
	}
	if f.name == "__type" && n.typ == "Query" {
		name, _ := args["name"].(string)
		if !gqlKnownType(name) {
			return nil, nil
		}
		return gqlNode{"__Type", name}, nil
	}
	r := gqlTypes[n.typ][f.name]
	if r == nil {
		return nil, gqlErrorf("undefinedField", "Field '%s' doesn't exist on type '%s'", f.name, n.typ)
	}
	return r(x, n.v, args)
}

func (x *gqlExec) complete(v any, sels []*gqlSel, path []any) any {
	switch t := v.(type) {
	case nil:
		return nil
	case gqlNode, obj:
		if sels == nil {
			return nil
		}
		return x.selectObject(t, sels, path)
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = x.complete(e, sels, append(path, i))
		}
		return out
	case []string:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = e
		}
		return out
	}
	return v
}

// ---- connections ----

// gqlConn is a connection: a page of items, with the generic fields
// nodes, edges, totalCount and pageInfo.
type gqlConn struct {
	items      []any
	lo, hi     int
	extraTotal int
}

func (c *gqlConn) cursor(i int) string {
	return base64.StdEncoding.EncodeToString([]byte("cursor:v2:" + strconv.Itoa(i+1)))
}

func cursorIndex(s string) (int, bool) {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimPrefix(string(b), "cursor:v2:"))
	return n - 1, err == nil
}

func (c *gqlConn) field(x *gqlExec, name string, args map[string]any) (any, bool) {
	switch name {
	case "nodes":
		return append([]any{}, c.items[c.lo:c.hi]...), true
	case "edges":
		out := []any{}
		for i := c.lo; i < c.hi; i++ {
			out = append(out, obj{"node": c.items[i], "cursor": c.cursor(i)})
		}
		return out, true
	case "totalCount":
		return len(c.items), true
	case "pageInfo":
		pi := obj{"hasNextPage": c.hi < len(c.items), "hasPreviousPage": c.lo > 0, "startCursor": nil, "endCursor": nil}
		if c.hi > c.lo {
			pi["startCursor"], pi["endCursor"] = c.cursor(c.lo), c.cursor(c.hi-1)
		}
		return pi, true
	}
	return nil, false
}

// conn pages items as first/after/last/before ask.
func conn(typ string, items []any, args map[string]any) gqlNode {
	lo, hi := 0, len(items)
	if s, ok := args["after"].(string); ok {
		if i, ok := cursorIndex(s); ok {
			lo = min(max(i+1, 0), hi)
		}
	}
	if s, ok := args["before"].(string); ok {
		if i, ok := cursorIndex(s); ok {
			hi = max(min(i, hi), lo)
		}
	}
	if n, ok := intArg(args, "first"); ok && lo+n < hi {
		hi = lo + n
	}
	if n, ok := intArg(args, "last"); ok && hi-n > lo {
		lo = hi - n
	}
	return gqlNode{typ, &gqlConn{items: items, lo: lo, hi: hi}}
}

var gqlConnFields = []string{"edges", "nodes", "pageInfo", "totalCount"}

func intArg(args map[string]any, name string) (int, bool) {
	switch v := args[name].(type) {
	case int64:
		return int(v), true
	case float64:
		return int(v), true
	case json.Number:
		n, err := v.Int64()
		return int(n), err == nil
	}
	return 0, false
}

func strArg(args map[string]any, name string) string {
	s, _ := args[name].(string)
	return s
}

func strListArg(args map[string]any, name string) []string {
	var out []string
	switch v := args[name].(type) {
	case []any:
		for _, e := range v {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
	case string:
		out = []string{v}
	}
	return out
}

func objArg(args map[string]any, name string) map[string]any {
	m, _ := args[name].(map[string]any)
	if m == nil {
		m = map[string]any{}
	}
	return m
}

// ---- introspection ----

// gqlEnums are the enums gh introspects.
var gqlEnums = map[string][]string{
	"SearchType": {"ISSUE", "REPOSITORY", "USER", "DISCUSSION"},
}

func gqlKnownType(name string) bool {
	_, ok := gqlTypes[name]
	_, enum := gqlEnums[name]
	return ok || enum
}

func init() {
	gqlType("__Type", map[string]gqlResolver{
		"name": func(x *gqlExec, src any, args map[string]any) (any, error) { return src, nil },
		"kind": func(x *gqlExec, src any, args map[string]any) (any, error) {
			if _, ok := gqlEnums[src.(string)]; ok {
				return "ENUM", nil
			}
			return "OBJECT", nil
		},
		"enumValues": func(x *gqlExec, src any, args map[string]any) (any, error) {
			vals, ok := gqlEnums[src.(string)]
			if !ok {
				return nil, nil
			}
			out := []any{}
			for _, v := range vals {
				out = append(out, obj{"name": v, "isDeprecated": false, "deprecationReason": nil, "description": nil})
			}
			return out, nil
		},
		"fields": func(x *gqlExec, src any, args map[string]any) (any, error) {
			name := src.(string)
			names := []string{}
			for f := range gqlTypes[name] {
				names = append(names, f)
			}
			if strings.HasSuffix(name, "Connection") {
				names = append(names, gqlConnFields...)
			}
			sort.Strings(names)
			out := []any{}
			for _, f := range names {
				out = append(out, obj{"name": f, "args": []any{}, "isDeprecated": false, "deprecationReason": nil, "description": nil})
			}
			return out, nil
		},
	})
}

// ---- HTTP ----

func (e *Emulator) serveGraphQL(w http.ResponseWriter, r *http.Request) {
	c := &call{e: e, w: w, r: r}
	status, body, err := e.serve(c, routeOpts{auth: authToken}, func(c *call) (int, any, *Error) {
		raw, rerr := io.ReadAll(r.Body)
		if rerr != nil {
			return 0, nil, &Error{Status: http.StatusBadRequest, Message: "Problems parsing JSON"}
		}
		var req struct {
			Query         string         `json:"query"`
			OperationName string         `json:"operationName"`
			Variables     map[string]any `json:"variables"`
		}
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.UseNumber()
		if err := dec.Decode(&req); err != nil {
			return 0, nil, &Error{Status: http.StatusBadRequest, Message: "Problems parsing JSON"}
		}
		return http.StatusOK, e.execGraphQL(c, req.Query, req.OperationName, req.Variables), nil
	})
	if err != nil && err.Status == http.StatusUnauthorized {
		err.doc = "https://docs.github.com/graphql"
	}
	e.respond(w, r, status, body, err)
}

func (e *Emulator) execGraphQL(c *call, query, opName string, vars map[string]any) obj {
	fail := func(msg string) obj {
		return obj{"errors": []any{obj{"message": msg}}}
	}
	doc, err := parseGraphQL(query)
	if err != nil {
		return fail(err.Error())
	}
	var op *gqlOp
	for _, o := range doc.ops {
		if opName == "" || o.name == opName {
			op = o
			break
		}
	}
	if op == nil {
		return fail("No operation named " + strconv.Quote(opName))
	}
	x := &gqlExec{e: e, c: c, doc: doc, vars: map[string]any{}}
	for _, v := range op.vars {
		if val, ok := vars[v.name]; ok {
			x.vars[v.name] = normalizeJSON(val)
		} else if v.hasDef {
			x.vars[v.name] = x.resolveValue(v.def)
		}
	}
	root := "Query"
	if op.kind == "mutation" {
		root = "Mutation"
	}
	data := x.selectObject(gqlNode{root, nil}, op.sel, nil)
	out := obj{"data": data}
	if len(x.errs) > 0 {
		out["errors"] = x.errs
	}
	return out
}

// normalizeJSON turns json.Numbers into int64 or float64.
func normalizeJSON(v any) any {
	switch t := v.(type) {
	case json.Number:
		if n, err := t.Int64(); err == nil {
			return n
		}
		f, _ := t.Float64()
		return f
	case []any:
		for i := range t {
			t[i] = normalizeJSON(t[i])
		}
	case map[string]any:
		for k := range t {
			t[k] = normalizeJSON(t[k])
		}
	}
	return v
}
