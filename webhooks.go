package ghemu

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Webhooks. An App with a webhook URL gets every event on the repos it is
// installed on, for the events it subscribes to, POSTed as GitHub does:
// signed with its secret, with the installation in the payload. Events a
// GITHUB_TOKEN caused are delivered too. A delivery fails when the receiver
// doesn't answer 2xx within 10 s, and is not retried; the deliveries API
// lists them and redelivers one on request.

// hookTimeout is how long GitHub waits for a receiver to answer.
const hookTimeout = 10 * time.Second

// webhookEvents are the events ghemu sends, what an App with no Events
// subscribes to. installation, installation_repositories and
// github_app_authorization go to every App.
var webhookEvents = []string{
	"check_run", "check_suite", "create", "delete", "issue_comment", "issues", "merge_group",
	"pull_request", "pull_request_review", "pull_request_review_comment", "push", "repository_dispatch", "status",
	"workflow_dispatch", "workflow_job", "workflow_run",
}

func (a *app) subscribes(event string) bool {
	if event == "installation" || event == "installation_repositories" || event == "github_app_authorization" {
		return true
	}
	if a.events == nil {
		return slices.Contains(webhookEvents, event)
	}
	return slices.Contains(a.events, event)
}

func (a *app) eventsJSON() []any {
	evs := a.events
	if evs == nil {
		evs = webhookEvents
	}
	out := []any{}
	for _, ev := range evs {
		out = append(out, ev)
	}
	return out
}

// hookDelivery is one attempt to deliver an event, as the deliveries API
// lists it.
type hookDelivery struct {
	id          int64
	guid        string
	app         *app
	installID   int64
	repoID      int64 // 0: not about a repo
	event       string
	action      string
	body        []byte
	redelivery  bool
	url         string
	reqHeader   map[string]string
	deliveredAt time.Time
	duration    float64 // seconds
	status      string
	statusCode  int
	respHeader  map[string]string
	respBody    string
}

// Delivery is one attempt to deliver an event to an App's webhook.
type Delivery struct {
	ID   int64
	GUID string // X-GitHub-Delivery; a redelivery or duplicate keeps it
	// Event and Action are the event's name and action, such as "issues"
	// and "labeled".
	Event, Action  string
	InstallationID int64
	Repo           string // "owner/name", if the event is about a repo
	Redelivery     bool
	// StatusCode is what the receiver answered: 0 when it didn't answer
	// in time or the delivery was dropped.
	StatusCode int
	// Status is "OK" for a 2xx answer, otherwise why the delivery failed.
	Status      string
	DeliveredAt time.Time
	Payload     json.RawMessage
}

// deliverEvent sends ev to the webhook of every App installed on r that
// subscribes to it. e.mu must be held.
func (e *Emulator) deliverEvent(r *repo, ev Event) {
	for _, id := range sortedInstallIDs(e.installs) {
		in := e.installs[id]
		if in.covers(r) && in.app.subscribes(ev.Name) {
			e.deliver(in, r.id, ev.Name, ev.Action, ev.Payload)
		}
	}
}

// deliver sends one event to in's App, with the delivery faults. payload is
// the event's payload without the installation. e.mu must be held.
func (e *Emulator) deliver(in *installation, repoID int64, event, action string, payload []byte) {
	e.deliverTo(in.app, in.id, repoID, event, action, payload)
}

// deliverTo sends one event to a's webhook, with the delivery faults. An
// installID of 0 means the event is about no installation, such as
// github_app_authorization. e.mu must be held.
func (e *Emulator) deliverTo(a *app, installID, repoID int64, event, action string, payload []byte) {
	if a.hookURL == "" {
		return
	}
	var p map[string]any
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	if dec.Decode(&p) != nil {
		return
	}
	if _, ok := p["installation"]; !ok && installID != 0 {
		p["installation"] = obj{"id": installID, "node_id": nodeID("II", installID)}
	}
	body, _ := json.Marshal(p)
	d := &hookDelivery{guid: e.newGUID(), app: a, installID: installID, repoID: repoID, event: event, action: action, body: body}
	what := fmt.Sprintf("%s delivery %s to %s", strings.TrimSuffix(event+"."+action, "."), d.guid, a.slug)
	f := e.opts.Faults
	switch {
	case e.chance(f.DropDelivery):
		e.fault("dropped_delivery", nil, 0, what+" dropped")
		x := *d
		x.id, x.url, x.deliveredAt = e.newID(), a.hookURL, e.clock.Now()
		x.status, x.reqHeader = "timed out", e.hookHeaders(&x)
		a.deliveries = append(a.deliveries, &x)
	case e.chance(f.LateDelivery):
		late := e.between(5*time.Second, orDefault(f.LateDeliveryMax, 2*time.Minute))
		e.fault("late_delivery", nil, 0, fmt.Sprintf("%s sent %s late", what, late))
		e.after(late, func() { e.sendHook(d) })
	default:
		e.sendHook(d)
	}
	if e.chance(f.DuplicateDelivery) {
		again := e.between(time.Second, 30*time.Second)
		e.fault("duplicate_delivery", nil, 0, fmt.Sprintf("%s sent again %s later", what, again))
		x := *d
		e.after(again, func() { e.sendHook(&x) })
	}
}

// newGUID returns a random GUID for X-GitHub-Delivery, from the seeded
// source.
func (e *Emulator) newGUID() string {
	var b [16]byte
	for i := range b {
		b[i] = byte(e.guids.IntN(256))
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// hookHeaders are the headers GitHub sends with a delivery.
func (e *Emulator) hookHeaders(d *hookDelivery) map[string]string {
	h := map[string]string{
		"Accept":                                 "*/*",
		"Content-Type":                           "application/json",
		"User-Agent":                             "GitHub-Hookshot/ghemu",
		"X-GitHub-Event":                         d.event,
		"X-GitHub-Delivery":                      d.guid,
		"X-GitHub-Hook-ID":                       strconv.FormatInt(d.app.hookID, 10),
		"X-GitHub-Hook-Installation-Target-Type": "integration",
		"X-GitHub-Hook-Installation-Target-ID":   strconv.FormatInt(d.app.id, 10),
	}
	if s := d.app.hookSecret; s != "" {
		m := hmac.New(sha256.New, []byte(s))
		m.Write(d.body)
		h["X-Hub-Signature-256"] = "sha256=" + hex.EncodeToString(m.Sum(nil))
		m1 := hmac.New(sha1.New, []byte(s))
		m1.Write(d.body)
		h["X-Hub-Signature"] = "sha1=" + hex.EncodeToString(m1.Sum(nil))
	}
	return h
}

// sendHook queues an attempt of d with a new delivery id. Deliveries go out
// one at a time, in the order they were queued. e.mu must be held.
func (e *Emulator) sendHook(d *hookDelivery) {
	x := *d
	x.id, x.url = e.newID(), d.app.hookURL
	x.reqHeader = e.hookHeaders(&x)
	e.hookQueue = append(e.hookQueue, &x)
	if !e.hookRunning {
		e.hookRunning = true
		go e.hookWorker()
	}
}

func (e *Emulator) hookWorker() {
	client := &http.Client{Timeout: hookTimeout}
	e.mu.Lock()
	defer e.mu.Unlock()
	for len(e.hookQueue) > 0 && !e.closed {
		d := e.hookQueue[0]
		e.hookQueue = e.hookQueue[1:]
		d.deliveredAt = e.clock.Now()
		e.mu.Unlock()
		start := time.Now()
		d.statusCode, d.status, d.respHeader, d.respBody = post(e.hookCtx, client, d)
		d.duration = float64(time.Since(start).Milliseconds()) / 1000
		e.mu.Lock()
		d.app.deliveries = append(d.app.deliveries, d)
	}
	e.hookRunning = false
	e.idle.Broadcast()
}

func post(ctx context.Context, client *http.Client, d *hookDelivery) (int, string, map[string]string, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.url, bytes.NewReader(d.body))
	if err != nil {
		return 0, "invalid URL", nil, ""
	}
	for k, v := range d.reqHeader {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "Client.Timeout") {
			return 0, "timed out", nil, ""
		}
		return 0, "failed to connect to host", nil, ""
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return 0, "timed out", nil, ""
	}
	h := map[string]string{}
	for k := range resp.Header {
		h[k] = resp.Header.Get(k)
	}
	status := "OK"
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		status = fmt.Sprintf("Invalid HTTP Response: %d", resp.StatusCode)
	}
	return resp.StatusCode, status, h, string(b)
}

// WaitDeliveries waits until every webhook delivery queued so far has been
// attempted. Deliveries a fault makes late wait for the clock.
func (e *Emulator) WaitDeliveries() {
	e.mu.Lock()
	defer e.mu.Unlock()
	for e.hookRunning {
		e.idle.Wait()
	}
}

// Deliveries returns the attempts to deliver events to an App's webhook,
// oldest first, as GET /app/hook/deliveries lists them newest first.
func (e *Emulator) Deliveries(appID int64) []Delivery {
	e.mu.Lock()
	defer e.mu.Unlock()
	a := e.apps[appID]
	if a == nil {
		return nil
	}
	repoNames := map[int64]string{}
	for _, r := range e.repos {
		repoNames[r.id] = r.fullName()
	}
	var out []Delivery
	for _, d := range a.deliveries {
		out = append(out, Delivery{
			ID: d.id, GUID: d.guid, Event: d.event, Action: d.action, InstallationID: d.installID,
			Repo: repoNames[d.repoID], Redelivery: d.redelivery, StatusCode: d.statusCode, Status: d.status,
			DeliveredAt: d.deliveredAt, Payload: d.body,
		})
	}
	return out
}

// ---- the REST API ----

func (e *Emulator) hookConfig(c *call) (int, any, *Error) {
	secret := any(nil)
	if c.app.hookSecret != "" {
		secret = "********"
	}
	return http.StatusOK, obj{"content_type": "json", "insecure_ssl": "0", "secret": secret, "url": c.app.hookURL}, nil
}

func (e *Emulator) deliveryJSON(d *hookDelivery, full bool) obj {
	var action, repoID any
	if d.action != "" {
		action = d.action
	}
	if d.repoID != 0 {
		repoID = d.repoID
	}
	o := obj{
		"id": d.id, "guid": d.guid, "delivered_at": ts(d.deliveredAt), "redelivery": d.redelivery,
		"duration": d.duration, "status": d.status, "status_code": d.statusCode, "event": d.event,
		"action": action, "installation_id": d.installID, "repository_id": repoID, "throttled_at": nil,
	}
	if full {
		var payload any
		_ = json.Unmarshal(d.body, &payload)
		var resp any
		if d.respHeader != nil {
			resp = obj{"headers": d.respHeader, "payload": d.respBody}
		} else {
			resp = obj{"headers": obj{}, "payload": nil}
		}
		o["url"] = d.url
		o["request"] = obj{"headers": d.reqHeader, "payload": payload}
		o["response"] = resp
	}
	return o
}

// listDeliveries pages newest first with an opaque cursor, as GitHub does:
// cursor names the first delivery of the page.
func (e *Emulator) listDeliveries(c *call) (int, any, *Error) {
	ds := slices.Clone(c.app.deliveries)
	sort.Slice(ds, func(i, j int) bool { return ds[i].id > ds[j].id })
	q := c.r.URL.Query()
	per := 30
	if v, err := strconv.Atoi(q.Get("per_page")); err == nil && v > 0 {
		per = v
	}
	per = min(per, 100)
	if m := e.opts.MaxPerPage; m > 0 {
		per = min(per, m)
	}
	if cur := q.Get("cursor"); cur != "" {
		n, err := strconv.ParseInt(strings.TrimPrefix(cur, "v1_"), 10, 64)
		if err != nil {
			return 0, nil, &Error{Status: http.StatusBadRequest, Message: "Invalid cursor"}
		}
		i := sort.Search(len(ds), func(i int) bool { return ds[i].id <= n })
		ds = ds[i:]
	}
	if len(ds) > per {
		qq := c.r.URL.Query()
		qq.Set("per_page", strconv.Itoa(per))
		qq.Set("cursor", fmt.Sprintf("v1_%d", ds[per].id))
		c.w.Header().Set("Link", fmt.Sprintf("<%s%s?%s>; rel=\"next\"", e.api(), strings.TrimPrefix(c.r.URL.Path, "/api/v3"), qq.Encode()))
		ds = ds[:per]
	}
	out := []any{}
	for _, d := range ds {
		out = append(out, e.deliveryJSON(d, false))
	}
	return http.StatusOK, out, nil
}

func (e *Emulator) findDelivery(c *call) (*hookDelivery, *Error) {
	id, err := c.intParam("id")
	if err != nil {
		return nil, err
	}
	for _, d := range c.app.deliveries {
		if d.id == id {
			return d, nil
		}
	}
	return nil, errNotFound
}

func (e *Emulator) getDelivery(c *call) (int, any, *Error) {
	d, err := e.findDelivery(c)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, e.deliveryJSON(d, true), nil
}

// redeliver sends a delivery again, with its GUID and payload, marked as a
// redelivery.
func (e *Emulator) redeliver(c *call) (int, any, *Error) {
	d, err := e.findDelivery(c)
	if err != nil {
		return 0, nil, err
	}
	x := &hookDelivery{guid: d.guid, app: d.app, installID: d.installID, repoID: d.repoID, event: d.event, action: d.action, body: d.body, redelivery: true}
	e.sendHook(x)
	return http.StatusAccepted, obj{}, nil
}
