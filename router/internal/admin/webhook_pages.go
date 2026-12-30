package admin

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// WebhookRow is a webhook on the Settings page, without its secrets.
type WebhookRow struct {
	ID          int64 // 0 for the form that adds one
	Name        string
	Destination string
	Format      string
	Enabled     bool
	Events      []WebhookChoice
	Deliveries  []WebhookDelivery
	Waiting     bool // something is yet to be delivered
	Failed      bool // the latest finished delivery was given up on
}

// WebhookChoice is an event's checkbox.
type WebhookChoice struct {
	WebhookEvent
	On bool
}

const shownDeliveries = 10

func (a *Admin) webhookRows() ([]WebhookRow, error) {
	hooks, err := a.state.Webhooks()
	if err != nil {
		return nil, err
	}
	rows := make([]WebhookRow, 0, len(hooks))
	for _, h := range hooks {
		row := WebhookRow{ID: h.ID, Name: h.Name, Destination: h.Destination(), Format: h.Format, Enabled: h.Enabled}
		for _, e := range webhookEvents {
			row.Events = append(row.Events, WebhookChoice{e, h.Wants(e.Name)})
		}
		if row.Deliveries, err = a.state.WebhookDeliveries(h.ID, shownDeliveries); err != nil {
			return nil, err
		}
		finished := false
		for _, d := range row.Deliveries {
			row.Waiting = row.Waiting || d.State == deliveryPending
			if !finished && d.State != deliveryPending {
				finished, row.Failed = true, d.State == deliveryFailed
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func newWebhookForm() WebhookRow {
	row := WebhookRow{Format: FormatJSON, Enabled: true}
	for _, e := range webhookEvents {
		row.Events = append(row.Events, WebhookChoice{e, e.Usual})
	}
	return row
}

// handleWebhookSave adds a webhook, or changes the one the form names.
func (a *Admin) handleWebhookSave(w http.ResponseWriter, r *http.Request) {
	u := ctxGetUser(r)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	fail := func(msg string) { a.renderSettings(w, r, u, "", "Webhook not saved: "+msg+".") }
	h := Webhook{Secret: newWebhookSecret(), Enabled: true}
	verb := "webhook.create"
	if v := r.PostFormValue("id"); v != "" {
		id, _ := strconv.ParseInt(v, 10, 64)
		old, ok, err := a.state.Webhook(id)
		if err != nil || !ok {
			fail("it no longer exists")
			return
		}
		h, verb = old, "webhook.update"
	}
	h.Name, h.Format, h.Events = r.PostFormValue("name"), r.PostFormValue("format"), r.PostForm["event"]
	if v := r.PostFormValue("url"); v != "" || h.ID == 0 {
		h.URL = v
	}
	id, err := a.state.SaveWebhook(h)
	if err != nil {
		msg := err.Error()
		if hooks, _ := a.state.Webhooks(); h.ID == 0 && h.Format == FormatJSON {
			for _, old := range hooks {
				if old.Name == strings.TrimSpace(h.Name) {
					if hint := unseenSecret(old.CreatedAt, "open it below and make a new signing secret"); hint != "" {
						msg += "." + strings.TrimSuffix(hint, ".")
					}
				}
			}
		}
		atFieldOf(w, err)
		fail(msg)
		return
	}
	a.audit(r, verb, h.Name+" "+h.Destination())
	if verb == "webhook.update" {
		a.renderSettings(w, r, u, "Webhook "+h.Name+" saved.", "")
		return
	}
	a.renderSettingsWith(w, r, u, "Webhook "+h.Name+" added. Send it a test to check the address.", "", func(p *SettingsPage) {
		p.OpenWebhook = id
		if h.Format == FormatJSON {
			p.NewWebhookSecret = h.Secret
		}
	})
}

// handleWebhookAction does one of the things the buttons beside a webhook do.
func (a *Admin) handleWebhookAction(w http.ResponseWriter, r *http.Request) {
	u := ctxGetUser(r)
	id, _ := strconv.ParseInt(r.PostFormValue("id"), 10, 64)
	h, ok, err := a.state.Webhook(id)
	if err != nil || !ok {
		a.renderSettings(w, r, u, "", "That webhook no longer exists.")
		return
	}
	action, said, errMsg, secret := r.PostFormValue("action"), "", "", ""
	switch action {
	case "test":
		// The answer is reported even if whoever asked has stopped waiting.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), webhookTimeout+time.Second)
		defer cancel()
		var result string
		if result, err = a.webhooks.Test(ctx, h); err != nil {
			errMsg = "The test did not reach " + h.Name + ": " + err.Error() + "."
			err = nil
		} else {
			said = "Test delivered to " + h.Name + ": it " + result + "."
		}
	case "pause", "resume":
		h.Enabled = action == "resume"
		_, err = a.state.SaveWebhook(h)
		said = "Webhook " + h.Name + map[bool]string{true: " resumed.", false: " paused. It misses events until it is resumed."}[h.Enabled]
	case "secret":
		h.Secret = newWebhookSecret()
		_, err = a.state.SaveWebhook(h)
		said, secret = "New signing secret for "+h.Name+". The old one no longer works.", h.Secret
	case "delete":
		err = a.state.DeleteWebhook(h.ID)
		said = "Webhook " + h.Name + " deleted."
	default:
		http.Error(w, "unknown action", http.StatusBadRequest)
		return
	}
	if err != nil {
		a.renderSettings(w, r, u, "", "Webhook not changed: "+err.Error()+".")
		return
	}
	a.audit(r, "webhook."+action, h.Name+" "+h.Destination())
	a.renderSettingsWith(w, r, u, said, errMsg, func(p *SettingsPage) { p.OpenWebhook, p.NewWebhookSecret = h.ID, secret })
}

// RunWebhooks delivers events and watches for them until ctx ends.
func (a *Admin) RunWebhooks(ctx context.Context) {
	watcher := newWebhookWatcher(a.webhooks, func() map[string][]string {
		out := map[string][]string{}
		for _, c := range a.hub.Clients() {
			name := c.Owner + "/" + c.Name
			out[name] = slices.AppendSeq(out[name], maps.Keys(c.Models))
		}
		return out
	})
	go watcher.run(ctx)
	a.webhooks.Run(ctx)
}
