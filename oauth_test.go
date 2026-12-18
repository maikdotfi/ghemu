package ghemu_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/maikdotfi/ghemu"
	"github.com/maikdotfi/ghemu/ghemutest"
)

// A product like Amp connects as GitHub does it: a person installs the App
// on an org for selected repos and authorizes it through the OAuth web
// flow; the App then acts as that person on only the repos both the
// installation and the person reach, refreshes its 8-hour token, and loses
// access when the person revokes it. Both host layouts serve it.
func TestAppUserAuthorization(t *testing.T) {
	for _, layout := range []ghemu.Layout{ghemu.LayoutEnterprise, ghemu.LayoutDotCom} {
		t.Run(string(layout), func(t *testing.T) { testAppUserAuthorization(t, layout) })
	}
}

func testAppUserAuthorization(t *testing.T, layout ghemu.Layout) {
	clock := ghemu.NewManualClock(t0)
	emu := ghemutest.New(t, ghemu.Options{Clock: clock, Seed: 1, Layout: layout})
	addr := strings.TrimPrefix(emu.URL(), "http://")
	if layout == ghemu.LayoutDotCom {
		_, port, _ := net.SplitHostPort(addr)
		emu.SetURL("http://ghemu.test:" + port)
	}
	web, api := emu.URL(), emu.APIURL()
	hooks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer hooks.Close()

	// Every request goes to the emulator, whatever its URL's host; no
	// redirect is followed.
	jar, _ := cookiejar.New(nil)
	client := &http.Client{
		Jar:           jar,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		}},
	}
	send := func(method, u, contentType, accept, token string, body io.Reader) (int, http.Header, []byte) {
		t.Helper()
		req, _ := http.NewRequest(method, u, body)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, res.Header, b
	}
	form := func(u string, v url.Values) (int, http.Header, []byte) {
		t.Helper()
		return send("POST", u, "application/x-www-form-urlencoded", "", "", strings.NewReader(v.Encode()))
	}
	rest := func(method, path, token string, body any, want int) map[string]any {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		status, _, b := send(method, api+path, "application/json", "application/vnd.github+json", token, rd)
		if status != want {
			t.Fatalf("%s %s: %d, want %d: %s", method, path, status, want, b)
		}
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		return m
	}
	ctl := func(method, path string, body any, want int) map[string]any {
		t.Helper()
		b, _ := json.Marshal(body)
		status, _, out := send(method, web+"/_ghemu"+path, "application/json", "", "", bytes.NewReader(b))
		if status != want {
			t.Fatalf("%s %s: %d, want %d: %s", method, path, status, want, out)
		}
		var m map[string]any
		_ = json.Unmarshal(out, &m)
		return m
	}
	// location checks a redirect of status want and returns where it goes.
	location := func(want int) func(int, http.Header, []byte) *url.URL {
		return func(status int, h http.Header, body []byte) *url.URL {
			t.Helper()
			if status != want {
				t.Fatalf("status %d, want %d: %s", status, want, body)
			}
			u, err := url.Parse(h.Get("Location"))
			if err != nil {
				t.Fatal(err)
			}
			return u
		}
	}

	emu.CreateUser("alice")
	emu.CreateUser("bob")
	emu.CreateOrg("kiesit")
	for name, collabs := range map[string]map[string]string{
		"kiesit/a":  {"alice": "write", "bob": "read"},
		"kiesit/b":  {"alice": "write"},
		"kiesit/c":  {},
		"alice/own": {},
	} {
		if err := emu.CreateRepo(name, ghemu.RepoOptions{Collaborators: collabs}); err != nil {
			t.Fatal(err)
		}
	}
	app := ctl("POST", "/apps", map[string]any{
		"slug": "amp", "client_id": "Iv1.amp", "client_secret": "s3cret",
		"callback_url": "https://amp.test/auth/callback", "setup_url": "https://amp.test/setup",
		"webhook_url": hooks.URL, "permissions": map[string]string{"contents": "write", "issues": "write", "metadata": "read"},
	}, 201)
	appID := int64(app["id"].(float64))
	if app["client_id"] != "Iv1.amp" || app["client_secret"] != "s3cret" {
		t.Fatalf("app %v", app)
	}

	// Install on the org, for a and c only, through the pages.
	pat := emu.PersonalToken("alice", "")
	orgID := int64(rest("GET", "/users/kiesit", pat, nil, 200)["id"].(float64))
	status, _, page := send("GET", web+"/apps/amp/installations/new?login=alice&state=s1", "", "", "", nil)
	if status != 200 || !strings.Contains(string(page), "target_id="+itoa(orgID)) {
		t.Fatalf("select_target: %d %s", status, page)
	}
	status, _, page = send("GET", web+"/apps/amp/installations/new?target_id="+itoa(orgID)+"&state=s1", "", "", "", nil)
	if status != 200 || !strings.Contains(string(page), `value="c"`) {
		t.Fatalf("repo picker: %d %s", status, page)
	}
	setup := location(302)(form(web+"/apps/amp/installations/new", url.Values{
		"target_id": {itoa(orgID)}, "state": {"s1"}, "repository_selection": {"selected"}, "repositories": {"a", "c"},
	}))
	q := setup.Query()
	instID := q.Get("installation_id")
	if setup.Host != "amp.test" || setup.Path != "/setup" || q.Get("setup_action") != "install" || q.Get("state") != "s1" || instID == "" {
		t.Fatalf("setup redirect %s", setup)
	}

	// Authorize: a click-through the first time, straight back after.
	authorize := web + "/login/oauth/authorize?client_id=Iv1.amp&state=xyz"
	status, _, page = send("GET", authorize, "", "", "", nil)
	if status != 200 || !strings.Contains(string(page), "Authorize amp") {
		t.Fatalf("authorize page: %d %s", status, page)
	}
	cb := location(302)(form(web+"/login/oauth/authorize", url.Values{"client_id": {"Iv1.amp"}, "state": {"xyz"}, "login": {"alice"}}))
	if cb.Host != "amp.test" || cb.Path != "/auth/callback" || cb.Query().Get("state") != "xyz" || cb.Query().Get("code") == "" {
		t.Fatalf("callback %s", cb)
	}
	cb2 := location(302)(send("GET", web+"/login/oauth/authorize?client_id=Iv1.amp&state=second", "", "", "", nil))
	if cb2.Query().Get("state") != "second" || cb2.Query().Get("code") == "" {
		t.Fatalf("second authorize %s", cb2)
	}
	bad := location(302)(send("GET", authorize+"&redirect_uri="+url.QueryEscape("https://evil.test/cb"), "", "", "", nil))
	if bad.Host != "amp.test" || bad.Query().Get("error") != "redirect_uri_mismatch" {
		t.Fatalf("bad redirect_uri %s", bad)
	}

	// Exchange the code: form in, JSON out.
	exchange := func(v url.Values, accept string) map[string]any {
		t.Helper()
		status, h, b := send("POST", web+"/login/oauth/access_token", "application/x-www-form-urlencoded", accept, "", strings.NewReader(v.Encode()))
		if status != 200 {
			t.Fatalf("access_token: %d %s", status, b)
		}
		out := map[string]any{}
		if strings.Contains(h.Get("Content-Type"), "json") {
			_ = json.Unmarshal(b, &out)
		} else {
			vs, _ := url.ParseQuery(string(b))
			for k := range vs {
				out[k] = vs.Get(k)
			}
		}
		return out
	}
	creds := url.Values{"client_id": {"Iv1.amp"}, "client_secret": {"s3cret"}}
	with := func(kv ...string) url.Values {
		v := url.Values{}
		for k, x := range creds {
			v[k] = x
		}
		for i := 0; i < len(kv); i += 2 {
			v.Set(kv[i], kv[i+1])
		}
		return v
	}
	tok := exchange(with("code", cb.Query().Get("code")), "application/json")
	access, refresh := tok["access_token"].(string), tok["refresh_token"].(string)
	if !strings.HasPrefix(access, "ghu_") || !strings.HasPrefix(refresh, "ghr_") || tok["expires_in"] != float64(28800) || tok["token_type"] != "bearer" {
		t.Fatalf("token %v", tok)
	}
	if e := exchange(with("code", cb.Query().Get("code")), "application/json")["error"]; e != "bad_verification_code" {
		t.Errorf("reused code: %v", e)
	}
	wrong := url.Values{"client_id": {"Iv1.amp"}, "client_secret": {"nope"}, "code": {cb2.Query().Get("code")}}
	if e := exchange(wrong, "")["error"]; e != "incorrect_client_credentials" {
		t.Errorf("wrong secret (urlencoded reply): %v", e)
	}

	// The token acts as alice, on installed repos alice reaches.
	if u := rest("GET", "/user", access, nil, 200); u["login"] != "alice" {
		t.Fatalf("/user %v", u)
	}
	ins := rest("GET", "/user/installations", access, nil, 200)
	if ins["total_count"] != float64(1) || dig(ins["installations"].([]any)[0], "account", "login") != "kiesit" {
		t.Fatalf("/user/installations %v", ins)
	}
	repos := rest("GET", "/user/installations/"+instID+"/repositories", access, nil, 200)
	if repos["total_count"] != float64(1) || dig(repos["repositories"].([]any)[0], "full_name") != "kiesit/a" ||
		dig(repos["repositories"].([]any)[0], "permissions", "push") != true {
		t.Fatalf("installation repos %v", repos)
	}
	rest("GET", "/repos/kiesit/b", access, nil, 404)  // not installed
	rest("GET", "/repos/kiesit/c", access, nil, 404)  // alice can't see it
	rest("GET", "/repos/alice/own", access, nil, 404) // not installed
	rest("GET", "/installation/repositories", access, nil, 403)
	iss := rest("POST", "/repos/kiesit/a/issues", access, map[string]any{"title": "from amp"}, 201)
	if dig(iss, "user", "login") != "alice" {
		t.Errorf("issue author %v", dig(iss, "user", "login"))
	}

	// bob only reads a: his token reads but can't write, by REST or GraphQL.
	bob := ctl("POST", "/apps/"+itoa(appID)+"/authorizations", map[string]any{"login": "bob"}, 201)["access_token"].(string)
	repoA := rest("GET", "/repos/kiesit/a", bob, nil, 200)
	rest("POST", "/repos/kiesit/a/issues", bob, map[string]any{"title": "nope"}, 403)
	gq, _ := json.Marshal(map[string]any{"query": `mutation($r:ID!){createIssue(input:{repositoryId:$r,title:"nope"}){issue{number}}}`, "variables": map[string]any{"r": repoA["node_id"]}})
	_, _, g := send("POST", emu.GraphQLURL(), "application/json", "", bob, bytes.NewReader(gq))
	if !strings.Contains(string(g), "FORBIDDEN") {
		t.Errorf("bob's GraphQL createIssue: %s", g)
	}

	// Configure: all repos. b is in reach now.
	status, _, page = send("GET", web+"/settings/installations/"+instID, "", "", "", nil)
	if status != 200 || !strings.Contains(string(page), "kiesit/b") {
		t.Fatalf("settings: %d %s", status, page)
	}
	if u := location(303)(form(web+"/settings/installations/"+instID, url.Values{"repository_selection": {"all"}})); u.Path != "/settings/installations/"+instID {
		t.Errorf("save redirect %s", u)
	}
	rest("GET", "/repos/kiesit/b", access, nil, 200)

	// After 8 hours the token expires; the refresh token makes a new pair once.
	clock.Advance(8 * time.Hour)
	rest("GET", "/user", access, nil, 401)
	b, _ := json.Marshal(map[string]string{"client_id": "Iv1.amp", "client_secret": "s3cret", "grant_type": "refresh_token", "refresh_token": refresh})
	_, _, out := send("POST", web+"/login/oauth/access_token", "application/json", "application/json", "", bytes.NewReader(b))
	var fresh map[string]any
	_ = json.Unmarshal(out, &fresh)
	access2, _ := fresh["access_token"].(string)
	if !strings.HasPrefix(access2, "ghu_") || fresh["refresh_token"] == refresh {
		t.Fatalf("refresh: %s", out)
	}
	rest("GET", "/user", access2, nil, 200)
	if e := exchange(with("grant_type", "refresh_token", "refresh_token", refresh), "application/json")["error"]; e != "bad_refresh_token" {
		t.Errorf("reused refresh token: %v", e)
	}

	// The App asks for more; the org accepts on the settings page.
	ctl("PUT", "/apps/"+itoa(appID)+"/permissions", map[string]string{"contents": "write", "issues": "write", "metadata": "read", "checks": "write"}, 204)
	status, _, page = send("GET", web+"/settings/installations/"+instID, "", "", "", nil)
	if status != 200 || !strings.Contains(string(page), "Accept new permissions") {
		t.Fatalf("settings with new permissions: %d %s", status, page)
	}
	location(303)(form(web+"/settings/installations/"+instID+"/permissions", nil))

	// alice revokes: tokens 401, the refresh token is gone, the App is told.
	ctl("DELETE", "/apps/"+itoa(appID)+"/authorizations/alice", nil, 204)
	rest("GET", "/user", access2, nil, 401)
	if e := exchange(with("grant_type", "refresh_token", "refresh_token", fresh["refresh_token"].(string)), "application/json")["error"]; e != "bad_refresh_token" {
		t.Errorf("refresh after revoke: %v", e)
	}
	// Only alice's authorization went.
	bob = ctl("POST", "/apps/"+itoa(appID)+"/authorizations", map[string]any{"login": "bob"}, 201)["access_token"].(string)
	rest("GET", "/user", bob, nil, 200)

	emu.WaitDeliveries()
	var got []string
	var revoked, accepted map[string]any
	for _, d := range emu.Deliveries(appID) {
		got = append(got, d.Event+"."+d.Action)
		var p map[string]any
		_ = json.Unmarshal(d.Payload, &p)
		switch d.Event + "." + d.Action {
		case "github_app_authorization.revoked":
			revoked = p
		case "installation.new_permissions_accepted":
			accepted = p
		}
	}
	if revoked == nil || dig(revoked, "sender", "login") != "alice" || revoked["installation"] != nil {
		t.Errorf("revoked delivery %v; deliveries %v", revoked, got)
	}
	if accepted == nil || dig(accepted, "installation", "permissions", "checks") != "write" {
		t.Errorf("new_permissions_accepted delivery %v; deliveries %v", accepted, got)
	}
}
