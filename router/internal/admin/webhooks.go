package admin

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
)

// Webhooks tell another program when something happens here: the router posts
// each event to the addresses set up under Settings.
//
// An event is stored once for each webhook that wants it and stays until it has
// been delivered or given up on, so a restart loses none. Delivery is at least
// once: a receiver that answered as the router stopped may see an event twice,
// with the same id. Requests are signed as standardwebhooks.com describes, for
// which there are libraries in most languages.

// The events a webhook can ask for.
const (
	EventClientOffline    = "client.offline"
	EventClientOnline     = "client.online"
	EventModelUnavailable = "model.unavailable"
	EventModelAvailable   = "model.available"
	EventModelFailing     = "model.failing"
	EventModelRecovered   = "model.recovered"
	EventBudgetReached    = "budget.reached"
	EventAudit            = "audit"
	eventTest             = "test"
)

// WebhookEvent describes an event, for the form and the Help page.
type WebhookEvent struct {
	Name, Does string
	Data       string // the fields of its data
	Usual      bool   // ticked for a new webhook
}

var webhookEvents = []WebhookEvent{
	{EventClientOffline, "A client has been gone for a minute", "client", true},
	{EventClientOnline, "A client connected for the first time, or came back", "client, models", true},
	{EventModelUnavailable, "No client has served a model for a minute", "model", true},
	{EventModelAvailable, "A model is served for the first time, or again", "model", true},
	{EventModelFailing, "Half or more of a model's attempts failed in 10 minutes, out of at least 5", "model, attempts, failed, window_minutes", true},
	{EventModelRecovered, "Fewer than a quarter of a failing model's attempts fail now", "model, attempts, failed, window_minutes", true},
	{EventBudgetReached, "A key, user or team used up a budget", "kind (key, user, team), name, resets_at", true},
	{EventAudit, "Anything is added to the audit log: sign-ins and changes made in the portal", "actor, action, target, ip", false},
}

// The bodies a webhook can be sent.
const (
	FormatJSON    = "json"    // the event, signed
	FormatSlack   = "slack"   // {"text": …}, which several chat programs take
	FormatDiscord = "discord" // {"content": …}
)

// Webhook is an address that is told of events. URL and Secret are secrets:
// whoever has a chat program's address can post to it.
type Webhook struct {
	ID        int64
	Name      string
	URL       string
	Format    string
	Secret    string
	Events    []string
	Enabled   bool
	CreatedAt time.Time
}

// Destination is the part of the address that is not secret.
func (h Webhook) Destination() string {
	u, err := url.Parse(h.URL)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func (h Webhook) Wants(event string) bool { return slices.Contains(h.Events, event) }

// WebhookDelivery is one event on its way to one webhook.
type WebhookDelivery struct {
	ID, WebhookID int64
	EventID       string
	Type          string
	Body          []byte // the event as JSON, whatever the webhook's format
	CreatedAt     time.Time
	Attempts      int
	NextAt        time.Time // of the next try, while pending
	State         string
	Result        string // of the last try
}

const (
	deliveryPending = "pending"
	deliveryDone    = "delivered"
	deliveryFailed  = "failed"
)

const (
	webhookTimeout = 10 * time.Second
	// maxPendingDeliveries bounds what one webhook that does not answer can pile up.
	maxPendingDeliveries = 1000
	keptDeliveries       = 100 // finished ones kept for each webhook
	maxWebhooks          = 50
)

// webhookRetries are the waits after each failed try; after the last, the
// delivery is given up on.
var webhookRetries = []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour}

const webhookSchema = `
	CREATE TABLE IF NOT EXISTS webhooks (
		id         INTEGER PRIMARY KEY AUTOINCREMENT,
		name       TEXT NOT NULL UNIQUE,
		url        TEXT NOT NULL,
		format     TEXT NOT NULL,
		secret     TEXT NOT NULL,
		events     TEXT NOT NULL,
		enabled    INTEGER NOT NULL,
		created_at INTEGER NOT NULL
	);
	CREATE TABLE IF NOT EXISTS webhook_deliveries (
		id         INTEGER PRIMARY KEY AUTOINCREMENT,
		webhook_id INTEGER NOT NULL,
		event_id   TEXT NOT NULL,
		type       TEXT NOT NULL,
		body       BLOB NOT NULL,
		created_at INTEGER NOT NULL, -- Unix milliseconds, as next_at
		attempts   INTEGER NOT NULL DEFAULT 0,
		next_at    INTEGER NOT NULL,
		state      TEXT NOT NULL,
		result     TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX IF NOT EXISTS idx_webhook_deliveries ON webhook_deliveries(webhook_id, state, next_at);
	CREATE TRIGGER IF NOT EXISTS webhook_deliveries_gone AFTER DELETE ON webhooks BEGIN
		DELETE FROM webhook_deliveries WHERE webhook_id = OLD.id;
	END;
	CREATE TRIGGER IF NOT EXISTS webhook_deliveries_paused AFTER UPDATE OF enabled ON webhooks WHEN NEW.enabled = 0 BEGIN
		UPDATE webhook_deliveries SET state = 'failed', result = 'the webhook was paused' WHERE webhook_id = NEW.id AND state = 'pending';
	END;`

// --- Storage ---

func newWebhookSecret() string {
	b := make([]byte, 32)
	rand.Read(b)
	return "whsec_" + base64.StdEncoding.EncodeToString(b)
}

func (h *Webhook) validate() error {
	h.Name, h.URL = strings.TrimSpace(h.Name), strings.TrimSpace(h.URL)
	if h.Name == "" || len(h.Name) > 48 {
		return inField("name", errors.New("give it a name of up to 48 characters"))
	}
	u, err := url.Parse(h.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return inField("url", errors.New("the address must start with http:// or https:// and name a host"))
	}
	if !slices.Contains([]string{FormatJSON, FormatSlack, FormatDiscord}, h.Format) {
		return inField("format", errors.New("choose a format"))
	}
	if len(h.Events) == 0 {
		return inField("event", errors.New("choose at least one event"))
	}
	for _, e := range h.Events {
		if !slices.ContainsFunc(webhookEvents, func(k WebhookEvent) bool { return k.Name == e }) {
			return inField("event", fmt.Errorf("there is no event %q", e))
		}
	}
	return nil
}

// SaveWebhook adds a webhook, or replaces the one with its ID.
func (s *State) SaveWebhook(h Webhook) (int64, error) {
	if err := h.validate(); err != nil {
		return 0, err
	}
	events, err := json.Marshal(h.Events)
	if err != nil {
		return 0, err
	}
	if h.ID == 0 {
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM webhooks`).Scan(&n); err != nil {
			return 0, err
		}
		if n >= maxWebhooks {
			return 0, fmt.Errorf("there are already %d webhooks", n)
		}
		res, err := s.db.Exec(`INSERT INTO webhooks (name, url, format, secret, events, enabled, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			h.Name, h.URL, h.Format, h.Secret, string(events), h.Enabled, time.Now().UnixMilli())
		if err != nil {
			return 0, webhookNameErr(h.Name, err)
		}
		return res.LastInsertId()
	}
	_, err = s.db.Exec(`UPDATE webhooks SET name = ?, url = ?, format = ?, secret = ?, events = ?, enabled = ? WHERE id = ?`,
		h.Name, h.URL, h.Format, h.Secret, string(events), h.Enabled, h.ID)
	return h.ID, webhookNameErr(h.Name, err)
}

func webhookNameErr(name string, err error) error {
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return inField("name", fmt.Errorf("there is already a webhook named %q", name))
	}
	return err
}

func (s *State) DeleteWebhook(id int64) error {
	_, err := s.db.Exec(`DELETE FROM webhooks WHERE id = ?`, id)
	return err
}

func (s *State) Webhooks() ([]Webhook, error) {
	rows, err := s.db.Query(`SELECT id, name, url, format, secret, events, enabled, created_at FROM webhooks ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Webhook
	for rows.Next() {
		var h Webhook
		var events string
		var created int64
		if err := rows.Scan(&h.ID, &h.Name, &h.URL, &h.Format, &h.Secret, &events, &h.Enabled, &created); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(events), &h.Events); err != nil {
			return nil, fmt.Errorf("events of webhook %q: %w", h.Name, err)
		}
		h.CreatedAt = time.UnixMilli(created)
		out = append(out, h)
	}
	return out, rows.Err()
}

// Webhook returns the webhook with an ID, false if there is none.
func (s *State) Webhook(id int64) (Webhook, bool, error) {
	all, err := s.Webhooks()
	if i := slices.IndexFunc(all, func(h Webhook) bool { return h.ID == id }); i >= 0 {
		return all[i], true, err
	}
	return Webhook{}, false, err
}

// deliveries lists those of a webhook that match cond.
func (s *State) deliveries(webhookID int64, cond string, args ...any) ([]WebhookDelivery, error) {
	rows, err := s.db.Query(`SELECT id, webhook_id, event_id, type, body, created_at, attempts, next_at, state, result
		FROM webhook_deliveries WHERE webhook_id = ? AND `+cond, append([]any{webhookID}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WebhookDelivery
	for rows.Next() {
		var d WebhookDelivery
		var created, next int64
		if err := rows.Scan(&d.ID, &d.WebhookID, &d.EventID, &d.Type, &d.Body, &created, &d.Attempts, &next, &d.State, &d.Result); err != nil {
			return nil, err
		}
		d.CreatedAt, d.NextAt = time.UnixMilli(created), time.UnixMilli(next)
		out = append(out, d)
	}
	return out, rows.Err()
}

// WebhookDeliveries lists a webhook's latest deliveries, newest first.
func (s *State) WebhookDeliveries(webhookID int64, limit int) ([]WebhookDelivery, error) {
	return s.deliveries(webhookID, `1 ORDER BY id DESC LIMIT ?`, limit)
}

// --- Sending ---

// Webhooks sends events. Emit may be called from anywhere; Run does the work.
type Webhooks struct {
	state  *State
	log    *slog.Logger
	router string // the router's name, for the messages
	client *http.Client
	now    func() time.Time

	wake chan struct{}
	mu   sync.Mutex
	busy map[int64]bool // webhooks being sent to
	wg   sync.WaitGroup
}

func newWebhooks(state *State, router string, log *slog.Logger) *Webhooks {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	dialer := &net.Dialer{Timeout: webhookTimeout, ControlContext: refuseLinkLocal}
	transport.DialContext = dialer.DialContext
	return &Webhooks{state: state, log: log, router: router, now: time.Now, wake: make(chan struct{}, 1), busy: map[int64]bool{},
		client: &http.Client{Timeout: webhookTimeout, Transport: transport,
			// Following one could take the event somewhere nobody chose.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

var errLinkLocal = errors.New("link-local and cloud metadata addresses are not allowed")

// metadataAddrs are where clouds serve credentials outside link-local ranges:
// AWS and Google over IPv6, and Alibaba.
var metadataAddrs = []netip.Addr{
	netip.MustParseAddr("fd00:ec2::254"),
	netip.MustParseAddr("fd20:ce::254"),
	netip.MustParseAddr("100.100.100.200"),
}

// refuseLinkLocal keeps webhooks off the addresses where cloud machines
// serve their credentials. Other private addresses are allowed: a receiver on
// the same network is a normal thing to want.
func refuseLinkLocal(_ context.Context, _, address string, _ syscall.RawConn) error {
	if ap, err := netip.ParseAddrPort(address); err == nil {
		if ip := ap.Addr().Unmap().WithZone(""); ip.IsLinkLocalUnicast() || slices.Contains(metadataAddrs, ip) {
			return errLinkLocal
		}
	}
	return nil
}

// webhookBody is what a JSON webhook receives.
type webhookBody struct {
	ID     string         `json:"id"`
	Type   string         `json:"type"`
	At     time.Time      `json:"timestamp"`
	Router string         `json:"router"`
	Text   string         `json:"text"`
	Data   map[string]any `json:"data"`
}

// Emit queues an event for the webhooks that want it. text says in a sentence
// what happened.
func (w *Webhooks) Emit(event, text string, data map[string]any) {
	hooks, err := w.state.Webhooks()
	if err != nil {
		w.log.Error("webhooks: list", "error", err)
		return
	}
	for _, h := range hooks {
		if h.Enabled && h.Wants(event) {
			if _, err := w.queue(h, event, text, data, deliveryPending); err != nil {
				w.log.Error("webhooks: event not queued", "webhook", h.Name, "event", event, "error", err)
			}
		}
	}
	w.nudge()
}

// audited passes on an audit entry.
func (w *Webhooks) audited(e AuditEntry) {
	who := e.Actor
	if who == "" {
		who = "someone not signed in"
	}
	w.Emit(EventAudit, strings.TrimSpace(who+": "+e.Action+" "+e.Target),
		map[string]any{"actor": e.Actor, "action": e.Action, "target": e.Target, "ip": e.IP})
}

func (w *Webhooks) nudge() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *Webhooks) queue(h Webhook, event, text string, data map[string]any, state string) (WebhookDelivery, error) {
	now := w.now()
	d := WebhookDelivery{WebhookID: h.ID, EventID: "evt_" + uuid.NewString(), Type: event, CreatedAt: now, NextAt: now, State: state}
	var err error
	if d.Body, err = json.Marshal(webhookBody{d.EventID, event, now.UTC().Truncate(time.Millisecond), w.router, text, data}); err != nil {
		return d, err
	}
	// Clients and models come and go at the word of whoever runs them, so
	// those events may not take the last of the room from the others.
	room := maxPendingDeliveries
	switch event {
	case EventClientOnline, EventClientOffline, EventModelAvailable, EventModelUnavailable:
		room = room * 3 / 4
	}
	res, err := w.state.db.execStat(`INSERT INTO webhook_deliveries (webhook_id, event_id, type, body, created_at, next_at, state)
		SELECT ?, ?, ?, ?, ?, ?, ? WHERE (SELECT COUNT(*) FROM webhook_deliveries WHERE webhook_id = ? AND state = 'pending') < ?`,
		h.ID, d.EventID, event, d.Body, now.UnixMilli(), now.UnixMilli(), state, h.ID, room)
	if err != nil {
		return d, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return d, fmt.Errorf("%d events are waiting for it already", room)
	}
	d.ID, err = res.LastInsertId()
	return d, err
}

// Run delivers events until ctx ends.
func (w *Webhooks) Run(ctx context.Context) {
	defer w.wg.Wait()
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		w.deliverDue(ctx)
		select {
		case <-ctx.Done():
			return
		case <-w.wake:
		case <-tick.C:
		}
	}
}

// deliverDue starts on what is due. Each webhook has its own goroutine, one at
// a time, so that a slow receiver holds up only itself.
func (w *Webhooks) deliverDue(ctx context.Context) {
	hooks, err := w.state.Webhooks()
	if err != nil {
		w.log.Error("webhooks: list", "error", err)
		return
	}
	for _, h := range hooks {
		w.mu.Lock()
		skip := w.busy[h.ID] || !h.Enabled
		if !skip {
			w.busy[h.ID] = true
		}
		w.mu.Unlock()
		if skip {
			continue
		}
		w.wg.Go(func() {
			more := w.deliverTo(ctx, h)
			w.mu.Lock()
			delete(w.busy, h.ID)
			w.mu.Unlock()
			if more {
				w.nudge()
			}
		})
	}
}

// deliverTo sends a few of a webhook's due deliveries, and reports whether it
// should look again: the webhook may have been changed meanwhile.
func (w *Webhooks) deliverTo(ctx context.Context, h Webhook) bool {
	due, err := w.state.deliveries(h.ID, `state = 'pending' AND next_at <= ? ORDER BY id LIMIT 10`, w.now().UnixMilli())
	if err != nil {
		w.log.Error("webhooks: read deliveries", "webhook", h.Name, "error", err)
		return false
	}
	for _, d := range due {
		if ctx.Err() != nil {
			return false
		}
		result, err := w.send(ctx, h, d)
		if ctx.Err() != nil {
			return false // the router is stopping; it is sent again at the next start
		}
		if !w.finish(h, d, result, err) {
			return false
		}
	}
	return len(due) > 0
}

// finish records how a try went. false means it could not be, in which case
// trying on would send the same event over and over.
func (w *Webhooks) finish(h Webhook, d WebhookDelivery, result string, sendErr error) bool {
	state, next := deliveryDone, w.now()
	if sendErr != nil {
		result = sendErr.Error()
		if d.Attempts < len(webhookRetries) {
			state, next = deliveryPending, next.Add(webhookRetries[d.Attempts])
		} else {
			state = deliveryFailed
		}
		w.log.Warn("webhooks: not delivered", "webhook", h.Name, "event", d.Type, "event_id", d.EventID, "try", d.Attempts+1, "gave_up", state == deliveryFailed, "error", result)
	}
	// One that is no longer pending was stopped by a pause; leave it so.
	_, err := w.state.db.execStat(`UPDATE webhook_deliveries SET attempts = attempts + 1, next_at = ?, state = ?, result = ? WHERE id = ? AND state = 'pending'`,
		next.UnixMilli(), state, result, d.ID)
	if err == nil {
		_, err = w.state.db.execStat(`DELETE FROM webhook_deliveries WHERE webhook_id = ? AND state <> 'pending' AND id NOT IN
			(SELECT id FROM webhook_deliveries WHERE webhook_id = ? AND state <> 'pending' ORDER BY id DESC LIMIT ?)`, h.ID, h.ID, keptDeliveries)
	}
	if err != nil {
		w.log.Error("webhooks: result not recorded", "webhook", h.Name, "event_id", d.EventID, "error", err)
	}
	return err == nil
}

// Test sends a webhook a test event now, once.
func (w *Webhooks) Test(ctx context.Context, h Webhook) (string, error) {
	d, err := w.queue(h, eventTest, "This is a test. Events will arrive here.", map[string]any{}, "testing")
	if err != nil {
		return "", err
	}
	result, sendErr := w.send(ctx, h, d)
	state, shown := deliveryDone, result
	if sendErr != nil {
		state, shown = deliveryFailed, sendErr.Error()
	}
	if _, err := w.state.db.execStat(`UPDATE webhook_deliveries SET attempts = 1, state = ?, result = ? WHERE id = ?`, state, shown, d.ID); err != nil {
		return "", err
	}
	return result, sendErr
}

// send makes one try. Its errors never contain the address.
func (w *Webhooks) send(ctx context.Context, h Webhook, d WebhookDelivery) (string, error) {
	body, err := formatWebhook(h.Format, d.Body)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.URL, bytes.NewReader(body))
	if err != nil {
		return "", errors.New("the address is not valid")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "llmesh")
	if h.Format == FormatJSON {
		at := strconv.FormatInt(w.now().Unix(), 10)
		req.Header.Set("webhook-id", d.EventID)
		req.Header.Set("webhook-timestamp", at)
		req.Header.Set("webhook-signature", signWebhook(h.Secret, d.EventID, at, body))
	}
	resp, err := w.client.Do(req)
	if err != nil {
		// url.Error repeats the address, which may hold a token.
		var ue *url.Error
		if errors.As(err, &ue) {
			if ue.Timeout() {
				return "", fmt.Errorf("no answer within %d seconds", int(webhookTimeout.Seconds()))
			}
			err = ue.Err
		}
		return "", err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10)) // so the connection can be used again
	switch {
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return "", fmt.Errorf("answered %d, a redirect, which is not followed", resp.StatusCode)
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return "", fmt.Errorf("answered %d", resp.StatusCode)
	}
	return fmt.Sprintf("answered %d", resp.StatusCode), nil
}

func signWebhook(secret, id, at string, body []byte) string {
	key, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	mac := hmac.New(sha256.New, key)
	fmt.Fprintf(mac, "%s.%s.%s", id, at, body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// formatWebhook turns an event into the body for a format. Names in it come from
// users and clients, so chat formats must not let one mention a whole channel.
func formatWebhook(format string, event []byte) ([]byte, error) {
	if format == FormatJSON {
		return event, nil
	}
	var e webhookBody
	if err := json.Unmarshal(event, &e); err != nil {
		return nil, err
	}
	text := e.Text
	if e.Router != "" {
		text = e.Router + ": " + text
	}
	if format == FormatDiscord {
		if r := []rune(text); len(r) > 2000 { // Discord refuses more
			text = string(r[:1999]) + "…"
		}
		return json.Marshal(map[string]any{"content": text, "allowed_mentions": map[string]any{"parse": []string{}}})
	}
	return json.Marshal(map[string]string{"text": strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(text)})
}
