package admin

import (
	"testing"
	"time"
)

// TestTemplatesRenderAgainstRealStructs executes the two model-heavy pages with
// the page structs the handlers actually pass, rather than the map fixtures
// TestTemplatesRender uses.
//
// The distinction matters: html/template resolves a missing map key to nil and
// renders it, but a missing struct field is an execution error. So a template
// referring to a field that has been renamed or removed passes the map-based
// test and fails only in the browser. These pages carry the most field churn,
// so they are the ones worth pinning to the real types.
func TestTemplatesRenderAgainstRealStructs(t *testing.T) {
	bp := basePage{
		Page: "clients", Username: "alice", Can: allCaps(true), RoleBadge: "admin", CSRFToken: "csrf",
		RouterVersion: "v1.2.3", Name: "llmesh", Host: "llm.example.com",
	}
	now := time.Now()

	t.Run("clients", func(t *testing.T) {
		conn := ConnectedClientRow{
			ID: "conn-1", Name: "gpu-box", Version: "v1.2.3",
			InFlight: 1, MaxConcurrent: 4,
			Jobs: []InFlightJobRow{{
				ID: "job-1", Model: "llama3", Owner: "alice", APIKeyLabel: "prod",
				Priority: "high", Attempts: 2, Phase: "generating", CanCancel: true,
				CSRFToken: "csrf", StatsStr: " · 12 tok",
				DispatchedAtISO: now.Format(time.RFC3339), EnqueuedAt: "1m ago",
			}},
		}
		// Two connections, so the models sub-row renders its "Served by" column.
		conn2 := ConnectedClientRow{
			ID: "conn-2", Name: "gpu-box-2", Version: "v1.2.3",
			InFlight: 0, MaxConcurrent: 2,
		}
		row := ClientTokenRow{
			Status: "connected", StatusClass: "ok", StatusLabel: "● connected",
			CSRFToken:   "csrf",
			Connections: []ConnectedClientRow{conn, conn2},
			Models: []ClientModelRow{
				{Name: "llama3", Live: true, ServedBy: "gpu-box, gpu-box-2", OwnerSlots: 2,
					Requests: 40, GenTPS: "38.5 tok/s", PromptTPS: "1.2k tok/s", AvgTTFT: "410 ms"},
				{Name: "qwen", Live: true, ServedBy: "gpu-box", Requests: 2},
			},
			Perf: &ClientPerfRow{
				Requests: 42, GenTPS: "38.4 tok/s", AvgTTFT: "412 ms", WindowDesc: "24h", Est: true,
			},
			SharingMode: "idle", SharingWith: "team:research, user:bob", PerRequesterMax: 2,
			ReservedDefault: 1, CanShare: true, CanRevoke: true,
		}
		row.Owner = "team:research"
		// An offline token whose only model rows come from a slot limit and past
		// traffic exercises the not-served branch and the single-connection
		// layout, where the "Served by" column is suppressed.
		offline := ClientTokenRow{
			Status: "offline", StatusClass: "warn", StatusLabel: "○ offline",
			LastSeen: "3m ago", CSRFToken: "csrf",
			Models: []ClientModelRow{{Name: "retired-model", OwnerSlots: 1, Requests: 3}},
		}
		router := ClientTokenRow{
			Status: "connected", StatusClass: "ok", StatusLabel: "● connected",
			IsRouter: true, CSRFToken: "csrf", SharingMode: "private",
		}
		tokens := []ClientTokenRow{row, offline, router}

		adminPage := ClientTokensPage{
			basePage: bp,
			Groups:   []ClientUserGroup{{Username: "alice", HasLive: true, Tokens: tokens}},
			NewToken: "ct-alice-secret",
			Users:    []string{"alice", "bob"},
		}
		renderPage(t, "clients", adminPage)

		memberBase := bp
		memberBase.Can, memberBase.RoleBadge = allCaps(false), ""
		renderPage(t, "clients", ClientTokensPage{basePage: memberBase, Groups: adminPage.Groups})
	})

	// The settings page grew a section per sign-in method, each rendered only
	// in some states. Every combination is executed here, since the template is
	// the only place several of these fields are read.
	t.Run("settings", func(t *testing.T) {
		sb := bp
		sb.Page = "settings"
		users := []UserRow{
			{User: User{Username: "alice", Role: "admin"}, IsSelf: true},
			{User: User{Username: "bob", Role: "member", Disabled: true}},
		}
		base := SettingsPage{
			basePage: sb,
			Users:    users,
			Currency: "AUD",
			Webhooks: []WebhookRow{{ID: 1, Name: "ops", Failed: true}}, NewWebhook: newWebhookForm(), NewWebhookSecret: "whsec_x", OpenWebhook: 1,
			Pricing: []ModelPricingRow{{Model: "llama3", InputRate: "1", OutputRate: "2", Basis: "estimated", Live: true, Configured: true}},
		}

		// One provider card per real provider, so adding a provider puts it
		// through this page's every state without anyone remembering to.
		configuredProviders := func(linked, hasSecret bool) []OAuthProviderSettings {
			out := make([]OAuthProviderSettings, 0, len(oauthProviderOrder))
			for _, key := range oauthProviderOrder {
				p := oauthProviders[key]
				label := ""
				if linked {
					label = "someone@" + key
				}
				out = append(out, OAuthProviderSettings{
					Key: key, Name: p.name, Enabled: true, ClientID: "cid",
					HasSecret: hasSecret, Configured: true,
					CallbackURL: "https://llm.example.com/portal/auth/" + key + "/callback",
					Scope:       p.scope, ConsoleHint: oauthConsoleHints[key],
					Linked: linked, Label: label,
				})
			}
			return out
		}
		unconfiguredProviders := func() []OAuthProviderSettings {
			out := make([]OAuthProviderSettings, 0, len(oauthProviderOrder))
			for _, key := range oauthProviderOrder {
				p := oauthProviders[key]
				out = append(out, OAuthProviderSettings{
					Key: key, Name: p.name, Scope: p.scope,
					CallbackURL: "https://llm.example.com/portal/auth/" + key + "/callback",
					ConsoleHint: oauthConsoleHints[key],
				})
			}
			return out
		}

		fullyConfigured := AuthSettings{
			Providers:   configuredProviders(true, true),
			SMTPEnabled: true, SMTPHost: "smtp.example.com", SMTPPort: 587,
			SMTPUsername: "llmesh", SMTPHasPassword: true, SMTPFrom: "llmesh@example.com",
			SMTPSecurity: "starttls", SMTPConfigured: true,
			Email: "alice@example.com", EmailVerified: true,
		}
		// Configured but with nothing linked and an address still unverified,
		// which is what a user sees between claiming one and confirming it.
		pending := fullyConfigured
		pending.Providers = configuredProviders(false, false)
		pending.EmailVerified = false
		pending.SMTPHasPassword = false
		// Nothing configured at all: the page must fall back to the password
		// card alone and never reach a sign-in-method field.
		off := AuthSettings{Providers: unconfiguredProviders(), SMTPSecurity: "starttls"}
		// And a router with no providers compiled in at all, which is what the
		// page sees if the provider list is ever empty.
		none := AuthSettings{SMTPSecurity: "starttls"}

		for name, auth := range map[string]AuthSettings{
			"configured": fullyConfigured, "pending": pending, "off": off, "none": none,
		} {
			page := base
			page.Auth = auth
			t.Run(name, func(t *testing.T) { renderPage(t, "settings", page) })
			ab := bp
			ab.Page = "account"
			t.Run(name+"/account", func(t *testing.T) {
				renderPage(t, "account", AccountPage{
					basePage: ab, Auth: auth, CurrentSession: "h1",
					MySessions:       []SessionInfo{{IDHash: "h1"}, {IDHash: "h2"}},
					MyTeams:          []AccountTeam{{ID: "research", Name: "Research"}},
					PortalTokens:     []PortalToken{{Name: "ci"}, {Name: "bad", Unreadable: true}},
					TokenPermissions: permissionGroups(), NewPortalToken: "pt-x",
				})
			})

			member := page
			member.Can, member.RoleBadge = allCaps(false), ""
			t.Run(name+"/member", func(t *testing.T) { renderPage(t, "settings", member) })
		}
	})

	t.Run("login", func(t *testing.T) {
		all := make([]loginProvider, 0, len(oauthProviderOrder))
		for _, key := range oauthProviderOrder {
			all = append(all, loginProvider{Key: key, Name: oauthProviders[key].name, Path: oauthStartPath(key)})
		}
		pages := []loginPage{
			{},
			{Error: "Invalid credentials."},
			{Notice: "Check your mail.", Providers: all, EmailEnabled: true, EmailSubmitted: "a@b.com"},
			{Providers: all},
			{EmailEnabled: true},
			// A provider with no mark of its own must still render.
			{Providers: []loginProvider{{Key: "nonesuch", Name: "Nonesuch", Path: "/portal/auth/nonesuch"}}},
		}
		// And each provider alone, since only one button is drawn at a time in
		// the common case.
		for _, p := range all {
			pages = append(pages, loginPage{Providers: []loginProvider{p}})
		}
		for _, p := range pages {
			renderStandalonePage(t, "login", p)
		}
	})

	t.Run("magic-confirm", func(t *testing.T) {
		renderStandalonePage(t, "magic-confirm", magicConfirmPage{Token: "tok"})
	})

	t.Run("dashboard", func(t *testing.T) {
		db := bp
		db.Page = "dashboard"
		page := DashboardPage{
			basePage:        db,
			dashboardCounts: dashboardCounts{TotalRequests: 1234, ActiveClients: 2, APIKeyCount: 3, SeesAllUsage: true},
			Models: []ModelViewRow{
				{Name: "llama3", Context: contextWindow{Size: "32,768", Min: "8,192", Trained: "131,072"},
					Modalities: []string{"text", "vision"}, Aliases: []string{"fast"}, State: "ready", Free: 1, Slots: 2},
				{Name: "qwen", State: "busy", Slots: 1}, {Name: "mine", State: "unshared"}, {Name: "gpt", State: "denied"},
			},
			Clients: []ClientRow{
				{Name: "alice/gpu-box", StatusClass: "ok", StatusLabel: "● connected",
					Models: "llama3, qwen", Version: "v1.2.3"},
				{Name: "alice/mini", StatusClass: "warn", StatusLabel: "○ offline", LastSeen: "3m ago"},
			},
			QueueItems: []QueuedJobRow{{
				ID: "q-1", Model: "llama3", Owner: "alice", APIKeyLabel: "prod",
				Priority: "high", EnqueuedAt: "2s ago", EnqueuedAtISO: now.Format(time.RFC3339),
				WordCount: 12, CanCancel: true,
			}},
		}
		renderPage(t, "dashboard", page)

		ab := bp
		ab.Page = "aliases"
		renderPage(t, "aliases", AliasesPage{
			basePage: ab, CanManageAliases: true, Models: page.Models, FormError: "Not added",
			AliasChains: []AliasChainRow{{
				Alias: "fast",
				Targets: []AliasTargetRow{
					{Model: "llama3", Order: "1st", Live: true, Shared: true, CanDown: true},
					{Model: "qwen", Order: "2nd", Tier: 1, CanUp: true},
				},
			}},
		})
	})
}
