package ghemu

import (
	"net/http"
	"net/url"
	"sort"
	"strings"
)

// Layout is where the REST API and GraphQL live relative to the emulator's
// URL.
type Layout string

const (
	// LayoutEnterprise is GitHub Enterprise Server's: REST at URL+"/api/v3"
	// and GraphQL at URL+"/api/graphql". The default.
	LayoutEnterprise Layout = "enterprise"
	// LayoutDotCom is github.com's and GHE.com's: for a URL of
	// https://company.ghe.com, REST at https://api.company.ghe.com and
	// GraphQL at https://api.company.ghe.com/graphql.
	LayoutDotCom Layout = "dotcom"
)

// ParseLayout parses "enterprise" (or "") and "dotcom".
func ParseLayout(s string) (Layout, bool) {
	switch Layout(s) {
	case "", LayoutEnterprise:
		return LayoutEnterprise, true
	case LayoutDotCom:
		return LayoutDotCom, true
	}
	return "", false
}

// bases are the URL prefixes a layout puts in what ghemu returns: web pages
// and git, the REST API, and GraphQL.
type bases struct{ web, api, graphql string }

func layoutBases(web string, l Layout) bases {
	if l == LayoutDotCom {
		if u, err := url.Parse(web); err == nil && u.Host != "" {
			a := u.Scheme + "://api." + u.Host
			return bases{web, a, a + "/graphql"}
		}
	}
	return bases{web, web + "/api/v3", web + "/api/graphql"}
}

// bases are the configured layout's. e.mu must be held.
func (e *Emulator) bases() bases { return layoutBases(e.url, e.opts.Layout) }

func (e *Emulator) api() string     { return e.bases().api }
func (e *Emulator) html() string    { return e.url }
func (e *Emulator) graphql() string { return e.bases().graphql }

// apiHost reports whether host (a Host header) is an API host, api.<host>,
// and returns the web host it belongs to. The configured web host is never
// an API host, even if it starts with "api.".
func (e *Emulator) apiHost(host string) (string, bool) {
	host = strings.ToLower(host)
	if !strings.HasPrefix(host, "api.") || host == strings.ToLower(e.configuredHost()) {
		return host, false
	}
	return strings.TrimPrefix(host, "api."), true
}

func (e *Emulator) configuredHost() string {
	if u, err := url.Parse(e.URL()); err == nil {
		return u.Host
	}
	return ""
}

// clientBases are the bases of the layout r came in on: api.<host> is the
// github.com layout at <host>, and /api/v3 on any host is the GitHub
// Enterprise Server layout at that host. A request in the configured layout
// gets the configured URLs, so /api/v3 behaves as it always has.
func (e *Emulator) clientBases(r *http.Request) (client, configured bases) {
	e.mu.Lock()
	configured, layout, cfgURL := e.bases(), e.opts.Layout, e.url
	e.mu.Unlock()
	webHost, isAPI := e.apiHost(r.Host)
	if !isAPI && (layout == "" || layout == LayoutEnterprise) {
		return configured, configured
	}
	scheme := "http"
	if u, err := url.Parse(cfgURL); err == nil && strings.EqualFold(u.Host, webHost) {
		scheme = u.Scheme
	} else if p := r.Header.Get("X-Forwarded-Proto"); p != "" {
		scheme = p
	} else if r.TLS != nil {
		scheme = "https"
	}
	l := LayoutEnterprise
	if isAPI {
		l = LayoutDotCom
	}
	return layoutBases(scheme+"://"+webHost, l), configured
}

// rewriter turns the configured layout's URLs into the client's.
type rewriter []struct{ from, to string }

func newRewriter(client, configured bases) rewriter {
	var rw rewriter
	for _, p := range [][2]string{{configured.api, client.api}, {configured.graphql, client.graphql}, {configured.web, client.web}} {
		if p[0] != p[1] {
			rw = append(rw, struct{ from, to string }{p[0], p[1]})
		}
	}
	// The longest first: the web base is a prefix of the enterprise API's.
	sort.Slice(rw, func(i, j int) bool { return len(rw[i].from) > len(rw[j].from) })
	return rw
}

// apply replaces each configured prefix in s that ends at a URL boundary, so
// http://h:300 is not found inside http://h:3000.
func (rw rewriter) apply(s string) string {
	if len(rw) == 0 || !strings.Contains(s, "://") {
		return s
	}
	var b strings.Builder
	i := 0
	for {
		j := strings.Index(s[i:], "://")
		if j < 0 {
			break
		}
		sep := i + j
		// Back up to where the scheme starts.
		start := sep
		for start > i && isSchemeChar(s[start-1]) {
			start--
		}
		b.WriteString(s[i:start])
		i = sep + 3
		matched := false
		for _, p := range rw {
			if strings.HasPrefix(s[start:], p.from) && urlBoundary(s, start+len(p.from)) {
				b.WriteString(p.to)
				i = start + len(p.from)
				matched = true
				break
			}
		}
		if !matched {
			b.WriteString(s[start:i])
		}
	}
	b.WriteString(s[i:])
	return b.String()
}

func isSchemeChar(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '+' || c == '-' || c == '.'
}

func urlBoundary(s string, i int) bool {
	if i >= len(s) {
		return true
	}
	c := s[i]
	return !(isSchemeChar(c) || c == ':' || c == '_')
}
