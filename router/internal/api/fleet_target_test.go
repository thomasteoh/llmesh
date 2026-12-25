package api

import (
	"testing"

	"llmesh/pkg/types"
)

func TestFleetTarget(t *testing.T) {
	client := func(owner, name string, models ...string) fleetClient {
		c := fleetClient{requester: "alice", pairing: types.Pairing{Allowed: true},
			ClientSummary: types.ClientSummary{Owner: owner, Name: name, Token: owner + ":" + name, MaxConcurrent: 1, Models: map[string]bool{}}}
		for _, m := range models {
			c.Models[m] = true
		}
		return c
	}
	f := fleet{clients: []fleetClient{
		client("alice", "gpu", "m"), client("alice", "gpu", "m2"), client("bob", "gpu", "m"),
		client("bob", "mac", "m"), client("bob", "box", "m"), client("carol", "box", "m"),
		client("bob", "x@y", "m@v1"),
	}}
	aliases := map[string][]string{"fast": {"m"}, "fast@mac": {"m"}}
	for _, tc := range []struct {
		name, model, token string
		clients            int
		fails              bool
	}{
		{name: "m", model: "m", clients: 7},
		{name: "m@bob/gpu", model: "m", token: "bob:gpu", clients: 1},
		{name: "m@gpu", model: "m", token: "alice:gpu", clients: 2}, // own first, both connections
		{name: "m@mac", model: "m", token: "bob:mac", clients: 1},
		{name: "fast@bob/mac", model: "fast", token: "bob:mac", clients: 1},
		{name: "any@mac", model: "any", token: "bob:mac", clients: 1},
		{name: "m@box", fails: true},
		{name: "m@nowhere", model: "m@nowhere", clients: 7},
		{name: "@mac", model: "@mac", clients: 7},
		{name: "m@v1", model: "m@v1", clients: 7},         // a model's own name
		{name: "fast@mac", model: "fast@mac", clients: 7}, // an alias's own name
		{name: "m@v1@x@y", model: "m@v1", token: "bob:x@y", clients: 1},
	} {
		model, got, token, err := f.target(tc.name, aliases)
		if tc.fails {
			if err == nil {
				t.Errorf("%s: accepted as %s on %s", tc.name, model, token)
			}
			continue
		}
		if err != nil || model != tc.model || token != tc.token || len(got.clients) != tc.clients {
			t.Errorf("%s: got %q on %q (%d clients), %v", tc.name, model, token, len(got.clients), err)
		}
	}
}
