package ghemu_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/maikdotfi/ghemu"
	"github.com/maikdotfi/ghemu/ghemutest"
)

// Listing issues returns issues and PRs as GitHub does: open ones by default,
// newest first, filtered by every label asked for.
func TestListIssues(t *testing.T) {
	w := newWorld(t, func(o *ghemu.Options, _ *ghemu.RepoOptions) { o.MaxPerPage = 0 })
	step := func() { w.clock.Advance(time.Minute) }
	bugUI, _ := w.alice.OpenIssue(repoName, "bug in ui", "", "bug", "ui")
	step()
	closed, _ := w.alice.OpenIssue(repoName, "closed", "")
	if err := w.alice.Close(repoName, closed); err != nil {
		t.Fatal(err)
	}
	step()
	pr, _ := w.openPR("feature", map[string]string{"f.txt": "f\n"})
	step()
	bug, _ := w.alice.OpenIssue(repoName, "bug", "", "bug")
	step()
	since := w.clock.Now()
	if _, err := w.alice.Comment(repoName, bugUI, "same here @bob"); err != nil {
		t.Fatal(err)
	}

	list := func(query string) []int {
		t.Helper()
		var got []struct {
			Number      int
			PullRequest map[string]any `json:"pull_request"`
		}
		w.mustJSON(w.call("GET", "/repos/"+repoName+"/issues"+query, w.token, nil), 200, &got)
		var ns []int
		for _, g := range got {
			if (g.PullRequest != nil) != (g.Number == pr) {
				t.Errorf("#%d: pull_request %v", g.Number, g.PullRequest)
			}
			ns = append(ns, g.Number)
		}
		return ns
	}
	for query, want := range map[string][]int{
		"":                                     {bug, pr, bugUI},
		"?state=closed":                        {closed},
		"?state=all&direction=asc":             {bugUI, closed, pr, bug},
		"?labels=bug,ui":                       {bugUI},
		"?labels=BUG":                          {bug, bugUI},
		"?sort=updated":                        {bugUI, bug, pr},
		"?sort=comments":                       {bugUI, bug, pr},
		"?since=" + since.Format(time.RFC3339): {bugUI},
		"?mentioned=bob":                       {bugUI},
		"?assignee=none":                       {bug, pr, bugUI},
		"?assignee=*":                          nil,
	} {
		if got := list(query); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("issues%s: %v, want %v", query, got, want)
		}
	}
	w.wantStatus(w.call("GET", "/repos/"+repoName+"/issues?state=nope", w.token, nil), 422)

	var comments []struct{ Body string }
	w.mustJSON(w.call("GET", fmt.Sprintf("/repos/%s/issues/%d/comments", repoName, bugUI), w.token, nil), 200, &comments)
	if len(comments) != 1 || comments[0].Body != "same here @bob" {
		t.Errorf("comments %+v", comments)
	}
}

// A path or method the API does not serve is a JSON 404, not the API root.
func TestUnknownPathNotFound(t *testing.T) {
	w := newWorld(t)
	for _, c := range []struct{ method, path string }{
		{"GET", "/repos/" + repoName + "/no-such-thing"},
		{"GET", "/no-such-thing"},
		{"DELETE", "/repos/" + repoName + "/issues"},
	} {
		r := w.call(c.method, c.path, w.token, nil)
		var body map[string]any
		if err := json.Unmarshal(r.body, &body); r.status != 404 || err != nil || body["message"] != "Not Found" {
			t.Errorf("%s %s: %d %s", c.method, c.path, r.status, r.body)
		}
	}
	var root map[string]any
	w.mustJSON(w.call("GET", "/", w.token, nil), 200, &root)
	if root["current_user_url"] == nil {
		t.Errorf("root %v", root)
	}
}

// A client of github.com's layout, on api.<host>, gets REST at the root,
// GraphQL at /graphql, and every URL in that layout, over HTTP or HTTPS; a
// client of /api/v3 gets GitHub Enterprise Server's. Payloads and the Go API
// use the configured layout.
func TestHostLayouts(t *testing.T) {
	emu := ghemutest.New(t, ghemu.Options{Layout: ghemu.LayoutDotCom, MaxPerPage: 1})
	srvHost := strings.TrimPrefix(emu.URL(), "http://")
	_, port, _ := net.SplitHostPort(srvHost)
	emu.SetURL("http://ghemu.test:" + port)
	if err := emu.CreateRepo(repoName, ghemu.RepoOptions{Collaborators: map[string]string{"alice": "write"}}); err != nil {
		t.Fatal(err)
	}
	tok := emu.PersonalToken("alice", "ghp_alice")
	for _, title := range []string{"one", "two"} {
		if _, err := emu.As("alice").OpenIssue(repoName, title, ""); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := emu.APIURL(), "http://api.ghemu.test:"+port; got != want {
		t.Errorf("APIURL %s, want %s", got, want)
	}
	ev, _ := emu.LastEvent()
	if got, want := dig(payload(t, ev), "repository", "url"), "http://api.ghemu.test:"+port+"/repos/"+repoName; got != want {
		t.Errorf("payload repository.url %v, want %s", got, want)
	}

	// do sends a request for url to addr, whatever url's host.
	do := func(client *http.Client, method, url, body string) (*http.Response, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest(method, url, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var v any
		if err := json.NewDecoder(res.Body).Decode(&v); err != nil {
			t.Fatalf("%s %s: %d: %v", method, url, res.StatusCode, err)
		}
		m, _ := v.(map[string]any)
		return res, m
	}
	clientTo := func(addr string, tc *tls.Config) *http.Client {
		return &http.Client{Transport: &http.Transport{
			TLSClientConfig: tc,
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, addr)
			},
		}}
	}
	want := func(m map[string]any, field, url string) {
		t.Helper()
		if m[field] != url {
			t.Errorf("%s %v, want %s", field, m[field], url)
		}
	}

	plain := clientTo(srvHost, nil)
	api, web := "http://api.ghemu.test:"+port, "http://ghemu.test:"+port
	_, r := do(plain, "GET", api+"/repos/"+repoName, "")
	want(r, "url", api+"/repos/"+repoName)
	want(r, "html_url", web+"/"+repoName)
	want(r, "clone_url", web+"/"+repoName+".git")
	res, _ := do(plain, "GET", api+"/repos/"+repoName+"/issues", "")
	if link := res.Header.Get("Link"); !strings.HasPrefix(link, "<"+api+"/repos/"+repoName+"/issues?") {
		t.Errorf("Link %s", link)
	}
	_, g := do(plain, "POST", api+"/graphql", `{"query":"{repository(owner:\"kiesit\",name:\"sopiix\"){url}}"}`)
	want(dig(g, "data", "repository").(map[string]any), "url", web+"/"+repoName)

	// GitHub Enterprise Server's paths, on the address itself.
	ghes := "http://" + srvHost
	_, r = do(plain, "GET", ghes+"/api/v3/repos/"+repoName, "")
	want(r, "url", ghes+"/api/v3/repos/"+repoName)
	want(r, "html_url", ghes+"/"+repoName)

	// HTTPS with a certificate from ghemu's CA.
	caPEM, caKey, err := ghemu.NewCA()
	if err != nil {
		t.Fatal(err)
	}
	cert, err := ghemu.IssueCert(caPEM, caKey, emu.TLSHosts()...)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewUnstartedServer(emu.Handler())
	ts.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	ts.StartTLS()
	defer ts.Close()
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	_, tlsPort, _ := net.SplitHostPort(ts.Listener.Addr().String())
	secure := clientTo(ts.Listener.Addr().String(), &tls.Config{RootCAs: pool})
	api, web = "https://api.ghemu.test:"+tlsPort, "https://ghemu.test:"+tlsPort
	_, r = do(secure, "GET", api+"/repos/"+repoName, "")
	want(r, "url", api+"/repos/"+repoName)
	want(r, "clone_url", web+"/"+repoName+".git")
}
