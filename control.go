package ghemu

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// The control API, under /_ghemu/, does over HTTP what the Go API does, for
// tests that run the ghemu binary. It has no authentication. People act
// through the REST API itself, with a personal token from POST
// /_ghemu/tokens.

func (e *Emulator) controlRoutes(mux *http.ServeMux) {
	h := func(pattern string, fn func(r *http.Request) (int, any, error)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			status, body, err := fn(r)
			if err != nil {
				if status == 0 {
					status = http.StatusBadRequest
				}
				body = obj{"message": err.Error()}
			}
			if body == nil {
				w.WriteHeader(status)
				return
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(status)
			b, _ := json.MarshalIndent(body, "", "  ")
			_, _ = w.Write(append(b, '\n'))
		})
	}
	repoOf := func(r *http.Request) string { return r.PathValue("owner") + "/" + r.PathValue("repo") }

	h("POST /_ghemu/users", func(r *http.Request) (int, any, error) {
		var b struct{ Login, Type string }
		if err := decodeBody(r, &b); err != nil {
			return 0, nil, err
		}
		if b.Login == "" {
			return 0, nil, fmt.Errorf("login is required")
		}
		if b.Type == "Organization" {
			e.CreateOrg(b.Login)
		} else {
			e.CreateUser(b.Login)
		}
		return http.StatusCreated, obj{"login": b.Login}, nil
	})

	h("POST /_ghemu/repos", func(r *http.Request) (int, any, error) {
		var b struct {
			Name           string            `json:"name"`
			DefaultBranch  string            `json:"default_branch"`
			Public         bool              `json:"public"`
			Files          map[string]string `json:"files"`
			Source         string            `json:"source"`
			Collaborators  map[string]string `json:"collaborators"`
			RequiredChecks []string          `json:"required_checks"`
		}
		if err := decodeBody(r, &b); err != nil {
			return 0, nil, err
		}
		err := e.CreateRepo(b.Name, RepoOptions{DefaultBranch: b.DefaultBranch, Public: b.Public, Files: b.Files, Source: b.Source, Collaborators: b.Collaborators, RequiredChecks: b.RequiredChecks})
		if err != nil {
			return 0, nil, err
		}
		return http.StatusCreated, obj{"name": b.Name, "clone_url": e.CloneURL(b.Name)}, nil
	})

	h("PUT /_ghemu/repos/{owner}/{repo}/collaborators/{user}", func(r *http.Request) (int, any, error) {
		var b struct{ Permission string }
		if err := decodeBody(r, &b); err != nil {
			return 0, nil, err
		}
		return http.StatusNoContent, nil, e.SetCollaborator(repoOf(r), r.PathValue("user"), b.Permission)
	})

	h("POST /_ghemu/apps", func(r *http.Request) (int, any, error) {
		var b struct {
			Slug          string      `json:"slug"`
			Permissions   Permissions `json:"permissions"`
			PrivateKey    string      `json:"private_key"`
			WebhookURL    string      `json:"webhook_url"`
			WebhookSecret string      `json:"webhook_secret"`
			Events        []string    `json:"events"`
			ClientID      string      `json:"client_id"`
			ClientSecret  string      `json:"client_secret"`
			CallbackURL   string      `json:"callback_url"`
			SetupURL      string      `json:"setup_url"`
			SetupOnUpdate bool        `json:"setup_on_update"`
		}
		if err := decodeBody(r, &b); err != nil {
			return 0, nil, err
		}
		a, err := e.CreateApp(AppOptions{
			Slug: b.Slug, Permissions: b.Permissions, PrivateKeyPEM: []byte(b.PrivateKey),
			WebhookURL: b.WebhookURL, WebhookSecret: b.WebhookSecret, Events: b.Events,
			ClientID: b.ClientID, ClientSecret: b.ClientSecret, CallbackURL: b.CallbackURL, SetupURL: b.SetupURL, SetupOnUpdate: b.SetupOnUpdate,
		})
		if err != nil {
			return 0, nil, err
		}
		return http.StatusCreated, obj{"id": a.ID, "slug": a.Slug, "client_id": a.ClientID, "client_secret": a.ClientSecret, "private_key": string(a.PrivateKeyPEM)}, nil
	})

	appID := func(r *http.Request) (int64, error) { return strconv.ParseInt(r.PathValue("id"), 10, 64) }

	h("PUT /_ghemu/apps/{id}/permissions", func(r *http.Request) (int, any, error) {
		id, err := appID(r)
		if err != nil {
			return http.StatusNotFound, nil, err
		}
		var b Permissions
		if err := decodeBody(r, &b); err != nil {
			return 0, nil, err
		}
		return http.StatusNoContent, nil, e.SetAppPermissions(id, b)
	})

	h("POST /_ghemu/apps/{id}/authorizations", func(r *http.Request) (int, any, error) {
		id, err := appID(r)
		if err != nil {
			return http.StatusNotFound, nil, err
		}
		var b struct {
			Login string `json:"login"`
		}
		if err := decodeBody(r, &b); err != nil {
			return 0, nil, err
		}
		t, err := e.UserToken(id, b.Login)
		if err != nil {
			return 0, nil, err
		}
		return http.StatusCreated, obj{"access_token": t.AccessToken, "expires_at": ts(t.ExpiresAt), "refresh_token": t.RefreshToken, "refresh_token_expires_at": ts(t.RefreshTokenExpiresAt)}, nil
	})

	h("DELETE /_ghemu/apps/{id}/authorizations/{login}", func(r *http.Request) (int, any, error) {
		id, err := appID(r)
		if err != nil {
			return http.StatusNotFound, nil, err
		}
		return http.StatusNoContent, nil, e.RevokeAuthorization(id, r.PathValue("login"))
	})

	h("POST /_ghemu/installations/{id}/accept-permissions", func(r *http.Request) (int, any, error) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			return http.StatusNotFound, nil, err
		}
		return http.StatusNoContent, nil, e.AcceptPermissions(id)
	})

	h("PUT /_ghemu/signin", func(r *http.Request) (int, any, error) {
		var b struct {
			Login string `json:"login"`
		}
		if err := decodeBody(r, &b); err != nil {
			return 0, nil, err
		}
		return http.StatusNoContent, nil, e.SignIn(b.Login)
	})

	h("POST /_ghemu/apps/{id}/installations", func(r *http.Request) (int, any, error) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			return http.StatusNotFound, nil, err
		}
		var b struct {
			Account      string   `json:"account"`
			Repositories []string `json:"repositories"`
		}
		if err := decodeBody(r, &b); err != nil {
			return 0, nil, err
		}
		iid, err := e.Install(id, b.Account, b.Repositories...)
		if err != nil {
			return 0, nil, err
		}
		return http.StatusCreated, obj{"id": iid}, nil
	})

	h("DELETE /_ghemu/installations/{id}", func(r *http.Request) (int, any, error) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			return http.StatusNotFound, nil, err
		}
		return http.StatusNoContent, nil, e.Uninstall(id)
	})

	h("PUT /_ghemu/installations/{id}/repositories", func(r *http.Request) (int, any, error) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			return http.StatusNotFound, nil, err
		}
		var b struct {
			Repositories []string `json:"repositories"`
		}
		if err := decodeBody(r, &b); err != nil {
			return 0, nil, err
		}
		return http.StatusNoContent, nil, e.SetInstallationRepos(id, b.Repositories...)
	})

	h("GET /_ghemu/apps/{id}/deliveries", func(r *http.Request) (int, any, error) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			return http.StatusNotFound, nil, err
		}
		out := []any{}
		for _, d := range e.Deliveries(id) {
			out = append(out, obj{
				"id": d.ID, "guid": d.GUID, "event": d.Event, "action": d.Action, "installation_id": d.InstallationID,
				"repo": d.Repo, "redelivery": d.Redelivery, "status_code": d.StatusCode, "status": d.Status,
				"delivered_at": ts(d.DeliveredAt), "payload": d.Payload,
			})
		}
		return http.StatusOK, out, nil
	})

	h("POST /_ghemu/deliveries/wait", func(r *http.Request) (int, any, error) {
		e.WaitDeliveries()
		return http.StatusNoContent, nil, nil
	})

	h("POST /_ghemu/tokens", func(r *http.Request) (int, any, error) {
		var b struct {
			Kind           string      `json:"kind"`
			Login          string      `json:"login"`
			Value          string      `json:"value"`
			Repo           string      `json:"repo"`
			RunID          int64       `json:"run_id"`
			InstallationID int64       `json:"installation_id"`
			Permissions    Permissions `json:"permissions"`
		}
		if err := decodeBody(r, &b); err != nil {
			return 0, nil, err
		}
		switch b.Kind {
		case "", "personal":
			if b.Login == "" {
				return 0, nil, fmt.Errorf("login is required")
			}
			return http.StatusCreated, obj{"token": e.PersonalToken(b.Login, b.Value)}, nil
		case "workflow":
			t, err := e.WorkflowToken(b.Repo, b.RunID, b.Permissions)
			if err != nil {
				return 0, nil, err
			}
			return http.StatusCreated, obj{"token": t}, nil
		case "installation":
			t, exp, err := e.InstallationToken(b.InstallationID)
			if err != nil {
				return 0, nil, err
			}
			return http.StatusCreated, obj{"token": t, "expires_at": ts(exp)}, nil
		}
		return 0, nil, fmt.Errorf("kind is personal, workflow or installation")
	})

	h("POST /_ghemu/tokens/{token}/expire", func(r *http.Request) (int, any, error) {
		e.ExpireToken(r.PathValue("token"))
		return http.StatusNoContent, nil, nil
	})

	h("POST /_ghemu/repos/{owner}/{repo}/commits", func(r *http.Request) (int, any, error) {
		var b struct {
			Login   string            `json:"login"`
			Branch  string            `json:"branch"`
			From    string            `json:"from"`
			Files   map[string]string `json:"files"`
			Delete  []string          `json:"delete"`
			Message string            `json:"message"`
		}
		if err := decodeBody(r, &b); err != nil {
			return 0, nil, err
		}
		sha, err := e.Commit(repoOf(r), b.Login, CommitOptions{Branch: b.Branch, From: b.From, Files: b.Files, Delete: b.Delete, Message: b.Message})
		if err != nil {
			return 0, nil, err
		}
		return http.StatusCreated, obj{"sha": sha}, nil
	})

	h("POST /_ghemu/repos/{owner}/{repo}/check-runs", func(r *http.Request) (int, any, error) {
		var b struct {
			Ref        string `json:"ref"`
			Name       string `json:"name"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
		}
		if err := decodeBody(r, &b); err != nil {
			return 0, nil, err
		}
		id, err := e.AddCheckRun(repoOf(r), b.Ref, CheckRun{Name: b.Name, Status: b.Status, Conclusion: b.Conclusion})
		if err != nil {
			return 0, nil, err
		}
		return http.StatusCreated, obj{"id": id}, nil
	})

	h("PATCH /_ghemu/repos/{owner}/{repo}/check-runs/{id}", func(r *http.Request) (int, any, error) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			return http.StatusNotFound, nil, err
		}
		var b struct{ Status, Conclusion string }
		if err := decodeBody(r, &b); err != nil {
			return 0, nil, err
		}
		return http.StatusNoContent, nil, e.UpdateCheckRun(repoOf(r), id, b.Status, b.Conclusion)
	})

	h("POST /_ghemu/repos/{owner}/{repo}/checks/complete", func(r *http.Request) (int, any, error) {
		var b struct{ Ref, Conclusion string }
		if err := decodeBody(r, &b); err != nil {
			return 0, nil, err
		}
		return http.StatusNoContent, nil, e.CompleteChecks(repoOf(r), b.Ref, b.Conclusion)
	})

	h("POST /_ghemu/repos/{owner}/{repo}/statuses", func(r *http.Request) (int, any, error) {
		var b struct {
			Ref         string `json:"ref"`
			Context     string `json:"context"`
			State       string `json:"state"`
			Description string `json:"description"`
			TargetURL   string `json:"target_url"`
		}
		if err := decodeBody(r, &b); err != nil {
			return 0, nil, err
		}
		return http.StatusNoContent, nil, e.SetStatus(repoOf(r), b.Ref, Status{Context: b.Context, State: b.State, Description: b.Description, TargetURL: b.TargetURL})
	})

	h("GET /_ghemu/repos/{owner}/{repo}/runs", func(r *http.Request) (int, any, error) {
		out := []any{}
		for _, x := range e.Runs(repoOf(r)) {
			out = append(out, obj{"id": x.ID, "workflow": x.Workflow, "event": x.Event, "status": x.Status, "conclusion": x.Conclusion, "head_branch": x.HeadBranch, "head_sha": x.HeadSHA, "actor": x.Actor, "group": x.Group})
		}
		return http.StatusOK, out, nil
	})

	h("POST /_ghemu/repos/{owner}/{repo}/runs", func(r *http.Request) (int, any, error) {
		var b struct{ Workflow, Event, Ref, Actor string }
		if err := decodeBody(r, &b); err != nil {
			return 0, nil, err
		}
		id, err := e.CreateRun(repoOf(r), RunOptions{Workflow: b.Workflow, Event: b.Event, Ref: b.Ref, Actor: b.Actor})
		if err != nil {
			return 0, nil, err
		}
		return http.StatusCreated, obj{"id": id}, nil
	})

	h("PATCH /_ghemu/repos/{owner}/{repo}/runs/{id}", func(r *http.Request) (int, any, error) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			return http.StatusNotFound, nil, err
		}
		var b struct{ Status, Conclusion string }
		if err := decodeBody(r, &b); err != nil {
			return 0, nil, err
		}
		return http.StatusNoContent, nil, e.SetRunStatus(repoOf(r), id, b.Status, b.Conclusion)
	})

	h("DELETE /_ghemu/repos/{owner}/{repo}/runs/{id}", func(r *http.Request) (int, any, error) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			return http.StatusNotFound, nil, err
		}
		return http.StatusNoContent, nil, e.DeleteRun(repoOf(r), id)
	})

	h("GET /_ghemu/repos/{owner}/{repo}/runs/{id}/env", func(r *http.Request) (int, any, error) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			return http.StatusNotFound, nil, err
		}
		env, err := e.JobEnv(repoOf(r), id, r.URL.Query().Get("event_path"))
		if err != nil {
			return 0, nil, err
		}
		return http.StatusOK, obj{"env": env}, nil
	})

	h("GET /_ghemu/repos/{owner}/{repo}/dispatches", func(r *http.Request) (int, any, error) {
		out := []any{}
		for _, d := range e.Dispatches(repoOf(r)) {
			out = append(out, obj{"workflow": d.Workflow, "ref": d.Ref, "inputs": d.Inputs, "run_id": d.RunID, "actor": d.Actor, "by_github_token": d.ByGitHubToken, "at": ts(d.At)})
		}
		return http.StatusOK, out, nil
	})

	h("POST /_ghemu/repos/{owner}/{repo}/runs/{id}/cancel", func(r *http.Request) (int, any, error) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			return http.StatusNotFound, nil, err
		}
		return http.StatusNoContent, nil, e.CancelRun(repoOf(r), id)
	})

	h("PUT /_ghemu/faults", func(r *http.Request) (int, any, error) {
		var b map[string]float64
		if err := decodeBody(r, &b); err != nil {
			return 0, nil, err
		}
		var parts []string
		for k, v := range b {
			parts = append(parts, k+"="+strconv.FormatFloat(v, 'g', -1, 64))
		}
		f, err := ParseFaults(strings.Join(parts, ","))
		if err != nil {
			return 0, nil, err
		}
		e.SetFaults(f)
		return http.StatusNoContent, nil, nil
	})

	h("GET /_ghemu/faults", func(r *http.Request) (int, any, error) {
		out := []any{}
		for _, f := range e.FaultLog() {
			out = append(out, obj{"kind": f.Kind, "repo": f.Repo, "run_id": f.RunID, "detail": f.Detail, "at": ts(f.At)})
		}
		return http.StatusOK, out, nil
	})

	h("POST /_ghemu/jobs/wait", func(r *http.Request) (int, any, error) {
		e.WaitJobs()
		return http.StatusNoContent, nil, nil
	})

	h("GET /_ghemu/events", func(r *http.Request) (int, any, error) {
		since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
		out := []any{}
		for _, ev := range e.Events(since) {
			out = append(out, obj{
				"seq": ev.Seq, "repo": ev.Repo, "name": ev.Name, "action": ev.Action, "actor": ev.Actor,
				"by_github_token": ev.ByGitHubToken, "run_id": ev.RunID, "at": ts(ev.At), "payload": ev.Payload,
			})
		}
		return http.StatusOK, out, nil
	})

	mux.HandleFunc("GET /_ghemu/events/{seq}/payload", func(w http.ResponseWriter, r *http.Request) {
		seq, err := strconv.ParseInt(r.PathValue("seq"), 10, 64)
		evs := e.Events(seq - 1)
		if err != nil || seq < 1 || len(evs) == 0 {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("X-GitHub-Event", evs[0].Name)
		_, _ = w.Write(evs[0].Payload)
	})

	h("POST /_ghemu/clock", func(r *http.Request) (int, any, error) {
		mc, ok := e.clock.(*ManualClock)
		if !ok {
			return http.StatusConflict, nil, fmt.Errorf("the clock is real; start ghemu with --clock manual")
		}
		var b struct{ Advance, Set string }
		if err := decodeBody(r, &b); err != nil {
			return 0, nil, err
		}
		if b.Set != "" {
			t, err := time.Parse(time.RFC3339, b.Set)
			if err != nil {
				return 0, nil, err
			}
			mc.Set(t)
		}
		if b.Advance != "" {
			d, err := time.ParseDuration(b.Advance)
			if err != nil {
				return 0, nil, err
			}
			mc.Advance(d)
		}
		return http.StatusOK, obj{"now": ts(mc.Now())}, nil
	})
}

func decodeBody(r *http.Request, v any) error {
	if r.Body == nil {
		return nil
	}
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(v); err != nil && err.Error() != "EOF" {
		return fmt.Errorf("bad JSON: %w", err)
	}
	return nil
}
