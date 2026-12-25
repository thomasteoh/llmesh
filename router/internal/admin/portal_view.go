package admin

import (
	"net/http"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"llmesh/pkg/types"
	"llmesh/router/internal/authz"
	"llmesh/router/internal/hub"
)

// View data shared by the Dashboard and Clients pages: how much context a
// model takes, and which models the viewer can reach.

// contextWindow is a model's context limits, formatted for display. The zero
// value means nothing reported a size, which the pages show as "unknown".
// Sizes are written out in full: "128K" is used for both 128,000 and 131,072,
// and someone setting a limit in a client needs to know which.
type contextWindow struct {
	Size string // the largest configured window
	// Min is the smallest configured window, set only when workers differ.
	Min string
	// Trained is the length the model was trained for, set only when it is
	// larger than the configured window: the room left to raise it.
	Trained string
}

// contextRange accumulates the sizes different workers report for one model.
type contextRange struct{ min, max, train int }

func (c *contextRange) add(size, train int) {
	if size > 0 && (c.min == 0 || size < c.min) {
		c.min = size
	}
	c.max = max(c.max, size)
	c.train = max(c.train, train)
}

func (c contextRange) view() contextWindow {
	var v contextWindow
	if c.max > 0 {
		v.Size = groupDigits(c.max)
	}
	if c.min < c.max {
		v.Min = groupDigits(c.min)
	}
	if c.train > c.max {
		v.Trained = groupDigits(c.train)
	}
	return v
}

// groupDigits writes n with thousands separators.
func groupDigits(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// setModelContexts fills in the context limits and connection counts on a client token's model rows
// from what its connections report.
func setModelContexts(rows []ClientModelRow, conns []hub.ConnectedClientInfo) {
	for i := range rows {
		var c contextRange
		for _, ci := range conns {
			if slices.Contains(ci.Models, rows[i].Name) {
				rows[i].Conns++
			}
			c.add(ci.ModelContextSizes[rows[i].Name], ci.ModelContextTrainSizes[rows[i].Name])
		}
		rows[i].Context = c.view()
	}
}

// ModelViewRow is one served model as the Dashboard lists it for the viewer.
type ModelViewRow struct {
	Name       string
	Context    contextWindow
	Modalities []string // empty = the workers did not say
	Aliases    []string
	// State is what a request from the viewer would meet: "ready" (a slot is
	// free), "busy" (it would queue), "unshared" (no worker serving it accepts
	// the viewer), or "denied" (a policy refuses it). The last two are shown
	// only to people who run the fleet.
	State string
	// Free and Slots count only the capacity the viewer may use.
	Free, Slots int
}

// dashboardModels is the Dashboard's view of what is served.
type dashboardModels struct {
	Models      []ModelViewRow
	AliasChains []AliasChainRow
}

// dashboardModels lists the served models and the aliases reaching them, as
// the viewer's own API keys would find them. Someone who runs the fleet or its
// aliases sees every model, with the ones closed to them marked; anyone else
// sees only what a request of theirs could reach. No client is named, so the
// list can be shown to people who may not see clients.
func (a *Admin) dashboardModels(r *http.Request) dashboardModels {
	seesAll := a.canDo(r, "alias.manage") || a.canDo(r, "fleet.view")
	allowed := a.modelDecider(r)
	capacity := a.modelCapacity(ctxGetUser(r).Username)

	// AliasTargets is a shared cache, so a narrowed view is built, not edited.
	targets := a.state.AliasTargets()
	if !seesAll {
		mine := make(map[string][]types.AliasTarget)
		for alias, ts := range targets {
			for _, t := range ts {
				if allowed(t.Model) {
					mine[alias] = append(mine[alias], t)
				}
			}
		}
		targets = mine
	}
	aliases := make(map[string][]string)
	for alias, ts := range targets {
		for _, t := range ts {
			aliases[t.Model] = append(aliases[t.Model], alias)
		}
	}

	infos := a.hub.ActiveModelInfos()
	sort.Slice(infos, func(i, j int) bool { return infos[i].Name < infos[j].Name })
	var out dashboardModels
	live := make([]string, 0, len(infos))
	for _, info := range infos {
		ok, c := allowed(info.Name), capacity[info.Name]
		if (!ok || c == nil) && !seesAll {
			continue
		}
		live = append(live, info.Name)
		row := ModelViewRow{Name: info.Name, Modalities: info.Modalities, Aliases: aliases[info.Name]}
		sort.Strings(row.Aliases)
		var fleet contextRange
		fleet.add(info.ContextSize, info.ContextTrain)
		row.Context = fleet.view()
		switch {
		case !ok:
			row.State = "denied"
		case c == nil:
			row.State = "unshared"
		default:
			// Only the workers this viewer can reach: a bigger window on
			// someone's private machine is not one they can fill.
			row.Context = c.context.view()
			row.Free, row.Slots = c.free, c.slots
			row.State = "busy"
			if c.free > 0 {
				row.State = "ready"
			}
		}
		out.Models = append(out.Models, row)
	}
	out.AliasChains = aliasChainRows(targets, live)
	for i := range out.AliasChains {
		out.AliasChains[i].Tags = a.state.aliasTags(out.AliasChains[i].Alias)
	}
	return out
}

// modelDecider answers whether the viewer's API keys may use a model, by the
// same policies and model attributes the inference API consults.
func (a *Admin) modelDecider(r *http.Request) func(model string) bool {
	e := a.state.Authz()
	subj := a.subject(r)
	ctx := authz.Context{Time: time.Now(), Endpoint: "/v1/chat/completions", Priority: "normal", CredentialKind: "key"}
	if ip, err := netip.ParseAddr(a.clientIP(r)); err == nil {
		ctx.SourceIP = ip
	}
	memo := make(map[string]bool)
	return func(model string) bool {
		if e == nil {
			return false
		}
		if ok, done := memo[model]; done {
			return ok
		}
		attrs := a.hub.ModelAttrs(model)
		for k, v := range a.state.ModelAttrs(model) {
			attrs[k] = v
		}
		memo[model] = e.Decide(authz.Request{Subject: subj, Action: "model.use",
			Resource: authz.Resource{Type: "model", ID: model, Attrs: attrs}, Context: ctx}).Allowed
		return memo[model]
	}
}

// viewerCapacity is what one person can reach of one model.
type viewerCapacity struct {
	free, slots int
	context     contextRange
}

// modelCapacity adds up, per model, the slots a request owned by username
// could take, following the scheduler's sharing rules. Models that no
// connected worker would serve to them are absent.
func (a *Admin) modelCapacity(username string) map[string]*viewerCapacity {
	// Clients with no room are absent from AvailableClientList, so read as 0.
	room, localBusy := make(map[string]int), make(map[string]bool)
	for _, c := range a.hub.AvailableClientList() {
		room[c.ID] = c.MaxConcurrent - c.InFlight
		localBusy[c.ID] = c.LocalBusy > 0
	}
	out := make(map[string]*viewerCapacity)
	for _, t := range a.state.ClientTokensFor("", true) {
		conns := a.hub.ConnectedClientsByToken(t.TokenHash)
		if len(conns) == 0 {
			continue
		}
		pair := a.state.PairClient(username, t.Owner, t.TokenHash)
		if !pair.Allowed {
			continue
		}
		for _, ci := range conns {
			// What sharing leaves this person: jobs from others count against
			// the reserved-slot limit, their own against the per-person cap.
			mine, ownerBusy := 0, localBusy[ci.ID]
			others, running := make(map[string]int), make(map[string]int)
			for _, j := range a.hub.JobRefsOn(ci.ID) {
				running[j.Model]++
				if j.Owner == username {
					mine++
				}
				if a.state.PairClient(j.Owner, t.Owner, t.TokenHash).OwnerSide {
					ownerBusy = true
				} else {
					others[j.Model]++
				}
			}
			for _, m := range ci.Models {
				slots, free := ci.MaxConcurrent, room[ci.ID]
				if n := ci.ModelSlots[m]; n > 0 && n < slots {
					slots, free = n, min(free, n-running[m])
				}
				if time.Now().Before(ci.LimitedUntil[m]) {
					free = 0
				}
				if !pair.OwnerSide {
					slots -= pair.ReservedFor(m)
					free = min(free, slots-others[m])
					if n := pair.PerRequesterMax; n > 0 {
						slots = min(slots, n)
						free = min(free, n-mine)
					}
					if pair.IdleOnly && ownerBusy {
						free = 0
					}
				}
				if slots <= 0 {
					continue
				}
				c := out[m]
				if c == nil {
					c = &viewerCapacity{}
					out[m] = c
				}
				c.slots += slots
				c.free += max(free, 0)
				c.context.add(ci.ModelContextSizes[m], ci.ModelContextTrainSizes[m])
			}
		}
	}
	return out
}

// canSetKeyPriority reports whether the viewer may choose the priority of at
// least one key they could create, so the form can leave the choice out for
// people who would only be refused.
func (a *Admin) canSetKeyPriority(r *http.Request) bool {
	owners := a.ownerScope(r, "key.limits")
	return owners == nil || len(owners) > 0
}

// Device names the browser and system a session was started from, short enough
// to recognise in a list; the full user agent goes in a tooltip.
func (s SessionInfo) Device() string {
	find := func(names [][2]string) string {
		for _, n := range names {
			if strings.Contains(s.UserAgent, n[0]) {
				return n[1]
			}
		}
		return ""
	}
	// Order matters: Edge and Opera also say Chrome, and Chrome says Safari.
	browser := find([][2]string{{"Edg", "Edge"}, {"OPR/", "Opera"}, {"Firefox/", "Firefox"},
		{"FxiOS", "Firefox"}, {"CriOS", "Chrome"}, {"Chrome/", "Chrome"}, {"Safari/", "Safari"}})
	system := find([][2]string{{"iPhone", "iPhone"}, {"iPad", "iPad"}, {"Android", "Android"},
		{"Windows", "Windows"}, {"Mac OS X", "macOS"}, {"CrOS", "ChromeOS"}, {"Linux", "Linux"}})
	switch {
	case browser != "" && system != "":
		return browser + " on " + system
	case browser+system != "":
		return browser + system
	case len(s.UserAgent) > 40:
		return s.UserAgent[:40] + "…"
	}
	return s.UserAgent
}
