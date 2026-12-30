package admin

import (
	"context"
	"net/http"
)

// AccountPage is the viewer's own account: how they sign in, where they are
// signed in, their teams, and the tokens their scripts use.
type AccountPage struct {
	basePage
	Auth           AuthSettings
	MySessions     []SessionInfo
	CurrentSession string // id hash of the session viewing the page
	MyTeams        []AccountTeam
	// The viewer's portal tokens, what they can give a new one, and the secret
	// of one just made, shown this once.
	PortalTokens     []PortalToken
	TokenPermissions []PermissionGroup
	NewPortalToken   string
}

// AccountTeam is one team the viewer belongs to.
type AccountTeam struct {
	ID, Name   string
	Maintainer bool
}

func (a *Admin) handleAccount(w http.ResponseWriter, r *http.Request) {
	a.renderAccount(w, r, ctxGetUser(r), "", "")
}

func (a *Admin) renderAccount(w http.ResponseWriter, r *http.Request, u User, flash, errMsg string) {
	a.renderAccountWith(w, r, u, flash, errMsg, "")
}

// renderAccountWith renders the Account page, with the secret of a portal
// token that was just created.
func (a *Admin) renderAccountWith(w http.ResponseWriter, r *http.Request, u User, flash, errMsg, newToken string) {
	if _, ok := r.Context().Value(ctxUser).(User); !ok {
		// A provider's callback is not behind requireAuth, so the request does
		// not say yet who is signed in and what they may do.
		r = a.withSubject(r.WithContext(context.WithValue(r.Context(), ctxUser, u)), u)
	}
	bp := a.newBasePage("account", u, r)
	bp.Flash, bp.Error = flash, errMsg
	page := AccountPage{
		basePage:         bp,
		Auth:             a.authSettings(r, u),
		TokenPermissions: a.tokenPermissionChoices(r),
		NewPortalToken:   newToken,
	}
	var err error
	if page.MySessions, err = a.state.Sessions(u.Username); err != nil {
		a.log.Error("admin: sessions query", "error", err)
	}
	if c, err := r.Cookie(sessionCookie); err == nil {
		page.CurrentSession = hashToken(c.Value)
	}
	if page.PortalTokens, err = a.state.PortalTokens(u.Username); err != nil {
		a.log.Error("admin: portal tokens query", "error", err)
	}
	teams, err := a.state.TeamsOf(u.Username)
	if err != nil {
		a.log.Error("admin: teams query", "error", err)
	}
	for _, id := range teams {
		row := AccountTeam{ID: id, Name: id}
		if t, ok := a.state.LookupTeam(id); ok {
			row.Name = t.Name
		}
		members, _ := a.state.TeamMembers(id)
		for _, m := range members {
			if m.Username == u.Username {
				row.Maintainer = m.Maintainer
			}
		}
		page.MyTeams = append(page.MyTeams, row)
	}
	a.render(w, "account", page)
}
