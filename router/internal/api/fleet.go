package api

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"llmesh/pkg/types"
)

// FleetSource describes the connected clients. Satisfied by *hub.Hub.
type FleetSource interface {
	// Clients lists every registered client, busy ones included.
	Clients() []types.ClientSummary
	// JobRefsOn lists what is running on a client.
	JobRefsOn(clientID string) []types.JobRef
}

// PairingPolicy decides whether a requester may run on a client and on what
// terms. The scheduler asks the same policy at dispatch, so what this package
// reports as usable is what the scheduler will use.
type PairingPolicy interface {
	Pair(reqOwner string, client types.ClientSummary) types.Pairing
}

// fleetClient is a client one requester may use, and on what terms.
type fleetClient struct {
	types.ClientSummary
	pairing types.Pairing
	// requester is whose view this is.
	requester string
}

// serves reports whether the requester can ever get model from this client:
// it has the model, and does not reserve every slot of it for others.
func (c fleetClient) serves(model string) bool {
	return c.Models[model] && (c.pairing.OwnerSide || c.pairing.ReservedFor(model) < c.SlotsFor(model))
}

// fleet is the connected clients as one requester sees them: clients that
// would never take their requests are absent, so nothing built from it lists,
// counts on, or waits for a machine the requester cannot use.
type fleet struct {
	clients []fleetClient
	source  FleetSource
	policy  PairingPolicy
}

func (h *Handler) fleetFor(owner string) fleet {
	f := fleet{source: h.Fleet, policy: h.Pairing}
	if h.Fleet == nil {
		return f
	}
	for _, c := range h.Fleet.Clients() {
		p := types.Pairing{Allowed: true, OwnerSide: owner == c.Owner, Reserved: c.OwnerSlots}
		if h.Pairing != nil {
			p = h.Pairing.Pair(owner, c)
		}
		if p.Allowed {
			f.clients = append(f.clients, fleetClient{ClientSummary: c, pairing: p, requester: owner})
		}
	}
	return f
}

// models lists the concrete models the requester can reach, sorted.
func (f fleet) models() []string {
	seen := map[string]bool{}
	for _, c := range f.clients {
		for m := range c.Models {
			if c.serves(m) {
				seen[m] = true
			}
		}
	}
	out := make([]string, 0, len(seen))
	for m := range seen {
		out = append(out, m)
	}
	sort.Strings(out)
	return out
}

// candidates lists the concrete models a requested name could run on: every
// reachable model for "any", an alias's targets, or the name itself. Alias
// targets are included whether or not they are served right now.
func (f fleet) candidates(name string, aliases map[string][]string) []string {
	if name == "any" {
		return f.models()
	}
	if targets, ok := aliases[name]; ok {
		return slices.Clone(targets)
	}
	return []string{name}
}

// target splits a requested name of the form "model@client", which pins the
// request to one client, into the model, the fleet narrowed to that client and
// the client's token hash. The client is "owner/name", or a bare name when it
// is the requester's own or no other usable client has it.
//
// A name that is itself a model or alias is never split, and neither is one
// whose client part matches nothing the requester can use: it comes back
// unchanged, to be refused like any unknown model, which does not reveal
// whether someone else's client exists.
func (f fleet) target(name string, aliases map[string][]string) (model string, narrowed fleet, token string, err error) {
	if _, isAlias := aliases[name]; isAlias || !strings.Contains(name, "@") || f.serves([]string{name}) {
		return name, f, "", nil
	}
	// Model, owner and client names may all contain "@", so try each.
	for i, r := range name {
		if r != '@' || i == 0 {
			continue
		}
		selector := name[i+1:]
		// One token may hold several connections; they are one client here.
		byToken := map[string][]fleetClient{}
		var full, own string
		for _, c := range f.clients {
			switch selector {
			case c.Owner + "/" + c.Name:
				full = c.Token
			case c.Name:
				if c.Owner == c.requester {
					own = c.Token
				}
			default:
				continue
			}
			byToken[c.Token] = append(byToken[c.Token], c)
		}
		token = full
		if token == "" {
			token = own
		}
		if token == "" && len(byToken) > 1 {
			return "", f, "", fmt.Errorf("more than one client is named %q: use %q", selector, name[:i]+"@owner/"+selector)
		}
		for t := range byToken {
			if token == "" {
				token = t
			}
		}
		if token != "" {
			f.clients = byToken[token]
			return name[:i], f, token, nil
		}
	}
	return name, f, "", nil
}

// serving calls fn for each client and model pair that could serve one of the
// given concrete models.
func (f fleet) serving(models []string, fn func(c fleetClient, model string)) {
	for _, c := range f.clients {
		for _, m := range models {
			if c.serves(m) {
				fn(c, m)
			}
		}
	}
}

func (f fleet) serves(models []string) bool {
	found := false
	f.serving(models, func(fleetClient, string) { found = true })
	return found
}

// contextLimit is the largest context window reported for any of the models,
// or 0 when none is known. unknown is whether a client serving one of them has
// not reported a window, and so might take more.
func (f fleet) contextLimit(models []string) (largest int, unknown bool) {
	f.serving(models, func(c fleetClient, m string) {
		n := c.ModelContextSizes[m]
		largest = max(largest, n)
		unknown = unknown || n == 0
	})
	return largest, unknown
}

// takesInput reports whether some client serving one of the models may accept
// the input modalities. A client that has not said what it accepts counts, so
// that backends which never report it keep working.
func (f fleet) takesInput(models, modalities []string) bool {
	ok := false
	f.serving(models, func(c fleetClient, m string) {
		ok = ok || types.ModalitiesCompatible(c.ModelModalities[m], modalities)
	})
	return ok
}

// takesNative reports whether some client takes format verbatim for one of
// the models.
func (f fleet) takesNative(models []string, format string) bool {
	ok := false
	f.serving(models, func(c fleetClient, m string) {
		ok = ok || slices.Contains(c.ModelNative[m], format)
	})
	return ok
}

// slots reports, per reachable model, how many slots the requester could take
// now and the most they could ever hold, by the scheduler's rules.
func (f fleet) slots() []types.ModelSlots {
	byModel := map[string]*types.ModelSlots{}
	for _, c := range f.clients {
		var jobs []types.JobRef
		ownerBusy, mine := c.LocalBusy > 0, 0
		if !c.pairing.OwnerSide || len(c.ModelSlots) > 0 {
			jobs = f.source.JobRefsOn(c.ID)
		}
		running := map[string]int{}
		// others[model] is the jobs counted against the reserved slots.
		others := map[string]int{}
		for _, j := range jobs {
			running[j.Model]++
			ownerSide := j.Owner == c.Owner
			if f.policy != nil {
				ownerSide = f.policy.Pair(j.Owner, c.ClientSummary).OwnerSide
			}
			if ownerSide {
				ownerBusy = true
			} else {
				others[j.Model]++
			}
			if j.Owner == c.requester {
				mine++
			}
		}
		for m := range c.Models {
			if !c.serves(m) {
				continue
			}
			s := byModel[m]
			if s == nil {
				s = &types.ModelSlots{Model: m}
				byModel[m] = s
			}
			s.ContextSize = max(s.ContextSize, c.ModelContextSizes[m])
			total := c.SlotsFor(m)
			free := max(0, c.MaxConcurrent-c.InFlight)
			if total < c.MaxConcurrent {
				free = min(free, total-running[m])
			}
			if c.Draining || c.Limited(m) {
				free = 0
			}
			if !c.pairing.OwnerSide {
				total -= c.pairing.ReservedFor(m)
				free = min(free, total-others[m])
				if most := c.pairing.PerRequesterMax; most > 0 {
					total = min(total, most)
					free = min(free, most-mine)
				}
				if c.pairing.IdleOnly && ownerBusy {
					free = 0
				}
			}
			s.TotalSlots += total
			s.AvailableSlots += max(0, free)
		}
	}
	out := make([]types.ModelSlots, 0, len(byModel))
	for _, s := range byModel {
		out = append(out, *s)
	}
	return out
}
