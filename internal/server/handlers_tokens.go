package server

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

// handleCreateAPIToken makes a token and shows it on the page it answers with. Like a change to the
// PIN, it takes the password or a two-factor code: an open session alone can't leave a way in behind.
func (s *Server) handleCreateAPIToken(w http.ResponseWriter, r *http.Request) {
	const back = "/account#api-tokens"
	w.Header().Set("Cache-Control", "no-store")
	sess := currentSession(r)
	if err := r.ParseForm(); err != nil {
		redirectWithMsg(w, r, back, "err", "The form didn't arrive complete. Try again.")
		return
	}
	name, scope := strings.TrimSpace(r.FormValue("name")), r.FormValue("scope")
	days, err := strconv.Atoi(r.FormValue("days"))
	if err != nil || days < 1 || days > 365 {
		redirectWithMsg(w, r, back, "err", "Choose how long the token works.")
		return
	}
	reset, ok := s.allowCredential(w, r, sess, back)
	if !ok {
		return
	}
	token, err := s.store.CreateAPIToken(r.Context(), sess.UserID, name, scope, time.Duration(days)*24*time.Hour, r.FormValue("credential"))
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			reset() // the name is taken, which only shows once the password or code was right
		}
		s.recordAuditBestEffort(r.Context(), sess.Username, "create_api_token", "api_token", name, err.Error(), "denied")
		redirectWithMsg(w, r, back, "err", "Could not make the token: "+err.Error())
		return
	}
	reset()
	s.recordAuditBestEffort(r.Context(), sess.Username, "create_api_token", "api_token", name, fmt.Sprintf("scope %s for %d days", scope, days), "ok")
	s.renderAccount(w, r, sessionCookieValue(r), "", func(d *views.AccountViewData) {
		d.FreshTokenName, d.FreshToken = name, token
	})
}

func (s *Server) handleRevokeAPIToken(w http.ResponseWriter, r *http.Request) {
	const back = "/account#api-tokens"
	sess := currentSession(r)
	id, err := parseID(r.FormValue("id"))
	if err != nil {
		redirectWithMsg(w, r, back, "err", "The form didn't arrive complete. Try again.")
		return
	}
	name, err := s.store.RevokeAPIToken(r.Context(), sess.UserID, id)
	if errors.Is(err, store.ErrNotFound) {
		redirectWithMsg(w, r, back, "ok", "That token was already gone")
		return
	}
	if err != nil {
		redirectWithMsg(w, r, back, "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), sess.Username, "revoke_api_token", "api_token", name, "", "ok")
	redirectWithMsg(w, r, back, "ok", "Token "+name+" revoked")
}
