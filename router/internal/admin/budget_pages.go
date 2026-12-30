package admin

import (
	"net/http"
	"strings"
)

// BudgetView is a budget as the pages show and edit it.
type BudgetView struct {
	ID       string // unique on the page, for the editor's element ids
	Name     string // whose budget, for screen readers
	Action   string // where the editor posts
	Field    string // the hidden field naming the subject, and its value
	Value    string
	CSRF     string
	CanEdit  bool
	Meters   []BudgetMeter // one per limit that is set
	Currency string
	// The limits as the editor's fields hold them; blank is none.
	DayTokens, MonthTokens, DayCost, MonthCost string
}

// BudgetMeter is one limit and what has been used of it.
type BudgetMeter struct {
	Kind, Period string // "tokens" or a currency, "today" or "this month"
	Limit        string
	// Used is blank when the viewer may not see this owner's usage.
	Used    string
	Percent int // of the limit, at most 100
	Reached bool
}

// budgetViewer builds the views for one page, reading budgets and rates once.
// owner is whose usage it is, for deciding whether to show it.
func (a *Admin) budgetViewer(r *http.Request, csrf string) func(v BudgetView, budgetSubject, usageSubject, owner string) BudgetView {
	budgets, err := a.state.cachedBudgets()
	if err != nil {
		a.log.Error("admin: read budgets", "error", err)
	}
	pricing, err := a.state.cachedPricing()
	if err != nil {
		a.log.Error("admin: read pricing", "error", err)
	}
	currency := a.state.CostCurrency()
	return func(v BudgetView, budgetSubject, usageSubject, owner string) BudgetView {
		b := budgets[budgetSubject]
		v.CSRF, v.Currency = csrf, currency
		v.DayTokens, v.MonthTokens = formatTokens(b.DayTokens), formatTokens(b.MonthTokens)
		v.DayCost, v.MonthCost = formatAmount(b.DayCost), formatAmount(b.MonthCost)
		if b.Empty() {
			return v
		}
		used, showUsed := a.state.spend(usageSubject, pricing), a.can(r, "usage.view", ownedResource("usage", "", owner))
		tokens := func(n int64) string { return groupDigits(int(n)) }
		add := func(limit *int64, n int64, kind, period string, format func(int64) string) {
			if limit == nil {
				return
			}
			m := BudgetMeter{Kind: kind, Period: period, Limit: format(*limit), Reached: n >= *limit}
			if showUsed {
				m.Used, m.Percent = format(n), 100
				if !m.Reached {
					m.Percent = int(float64(n) / float64(*limit) * 100)
				}
			}
			v.Meters = append(v.Meters, m)
		}
		add(b.DayTokens, used.DayTokens, "tokens", "today", tokens)
		add(b.MonthTokens, used.MonthTokens, "tokens", "this month", tokens)
		add(b.DayCost, used.DayCost, currency, "today", FormatMoney)
		add(b.MonthCost, used.MonthCost, currency, "this month", FormatMoney)
		return v
	}
}

// keyBudgetViews are the budgets of the keys on the API keys page, by key hash.
func (a *Admin) keyBudgetViews(r *http.Request, csrf string, keys []APIKey) map[string]BudgetView {
	view := a.budgetViewer(r, csrf)
	out := make(map[string]BudgetView, len(keys))
	for _, k := range keys {
		out[k.KeyHash] = view(BudgetView{
			ID: "key-" + k.KeyHash, Name: k.Label, Action: "/portal/api-keys/budget", Field: "key_hash", Value: k.KeyHash,
			CanEdit: a.can(r, "key.manage", ownedResource("key", k.KeyHash, k.Owner)),
		}, keyBudgetSubject(k.KeyHash), keyUsageSubject(k.Owner, k.Label), k.Owner)
	}
	return out
}

// ownerBudgetView is the budget of a user or team, edited where they are.
func ownerBudgetView(owner, name, action string, canEdit bool) BudgetView {
	return BudgetView{ID: "owner-" + owner, Name: name, Action: action, Field: "owner", Value: owner, CanEdit: canEdit}
}

// budgetFromForm reads the four limits, or says which one is wrong.
func budgetFromForm(w http.ResponseWriter, r *http.Request) (b Budget, errMsg string) {
	for _, f := range []struct {
		name  string
		into  **int64
		parse func(string) (*int64, error)
	}{
		{"day_tokens", &b.DayTokens, parseTokens}, {"month_tokens", &b.MonthTokens, parseTokens},
		{"day_cost", &b.DayCost, parseAmount}, {"month_cost", &b.MonthCost, parseAmount},
	} {
		n, err := f.parse(r.PostFormValue(f.name))
		if err != nil {
			atField(w, f.name)
			return Budget{}, "Budget not changed: " + err.Error() + "."
		}
		*f.into = n
	}
	return b, ""
}

// handleKeyBudget sets an API key's budget. Whoever manages the key may: it
// guards against a runaway program, not against the key's owner, whom only an
// owner budget holds.
func (a *Admin) handleKeyBudget(w http.ResponseWriter, r *http.Request) {
	u := ctxGetUser(r)
	k, ok := a.state.LookupAPIKeyByHash(r.PostFormValue("key_hash"))
	if !ok || !a.can(r, "key.manage", ownedResource("key", k.KeyHash, k.Owner)) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	b, msg := budgetFromForm(w, r)
	if msg == "" {
		if err := a.state.SetKeyBudget(k.KeyHash, b); err != nil {
			msg = "Could not save the budget: " + err.Error()
		}
	}
	flash := ""
	if msg == "" {
		a.auditKeyChange(r, "api_key.budget", k.KeyHash, " "+b.String())
		flash = "Budget of " + k.Label + " saved."
	}
	a.renderAPIKeysWith(w, r, u, func(p *APIKeysPage) { p.Flash, p.Error = flash, msg })
}

// handleOwnerBudget sets the budget of a user or a team. The route requires
// budget.manage, which members and team maintainers do not have, so nobody
// lifts a limit that was placed on them.
func (a *Admin) handleOwnerBudget(w http.ResponseWriter, r *http.Request) {
	u := ctxGetUser(r)
	owner := r.PostFormValue("owner")
	isTeam := strings.HasPrefix(owner, "team:")
	b, msg := budgetFromForm(w, r)
	if msg == "" && !isTeam {
		msg = a.userChangeRefused(r, owner)
	}
	if msg == "" {
		if err := a.state.SetOwnerBudget(owner, b); err != nil {
			msg = "Could not save the budget: " + err.Error()
		}
	}
	flash := ""
	if msg == "" {
		a.audit(r, "owner.budget", owner+": "+b.String())
		flash = "Budget of " + owner + " saved."
	}
	if isTeam {
		a.renderTeams(w, r, u, flash, msg)
		return
	}
	a.renderSettings(w, r, u, flash, msg)
}
