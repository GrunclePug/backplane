package server

import (
	"net/http"
	"strings"
	"time"

	"github.com/grunclepug/backplane/internal/views"
)

func (s *Server) handleSetupForm(w http.ResponseWriter, r *http.Request) {
	count, err := s.store.UserCount(r.Context())
	if err != nil {
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	if count > 0 {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	s.render(w, r, http.StatusOK, views.AuthPage("setup", "", s.version))
}

func (s *Server) handleSetupSubmit(w http.ResponseWriter, r *http.Request) {
	count, err := s.store.UserCount(r.Context())
	if err != nil {
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	if count > 0 {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.render(w, r, http.StatusBadRequest, views.AuthPage("setup", "Invalid form submission", s.version))
		return
	}
	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")
	confirm := r.FormValue("confirm_password")
	if username == "" {
		s.render(w, r, http.StatusBadRequest, views.AuthPage("setup", "Username is required", s.version))
		return
	}
	if len(password) < 8 {
		s.render(w, r, http.StatusBadRequest, views.AuthPage("setup", "Password must be at least 8 characters", s.version))
		return
	}
	if password != confirm {
		s.render(w, r, http.StatusBadRequest, views.AuthPage("setup", "Passwords do not match", s.version))
		return
	}

	user, err := s.store.CreateUser(r.Context(), username, password)
	if err != nil {
		s.render(w, r, http.StatusBadRequest, views.AuthPage("setup", err.Error(), s.version))
		return
	}
	_ = s.store.RecordAudit(r.Context(), user.Username, "setup_admin", "user", user.Username, "initial administrator created", "ok")

	if err := s.startSessionCookie(w, r, user.ID); err != nil {
		s.render(w, r, http.StatusInternalServerError, views.AuthPage("setup", "Could not start session", s.version))
		return
	}
	http.Redirect(w, r, "/racks", http.StatusSeeOther)
}

func (s *Server) handleLoginForm(w http.ResponseWriter, r *http.Request) {
	count, err := s.store.UserCount(r.Context())
	if err == nil && count == 0 {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		if _, err := s.store.GetSession(r.Context(), c.Value); err == nil {
			http.Redirect(w, r, "/racks", http.StatusSeeOther)
			return
		}
	}
	s.render(w, r, http.StatusOK, views.AuthPage("login", "", s.version))
}

func (s *Server) handleLoginSubmit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.render(w, r, http.StatusBadRequest, views.AuthPage("login", "Invalid form submission", s.version))
		return
	}
	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")

	user, err := s.store.AuthenticateUser(r.Context(), username, password)
	if err != nil {
		_ = s.store.RecordAudit(r.Context(), username, "login", "auth", username, "invalid credentials", "denied")
		s.render(w, r, http.StatusUnauthorized, views.AuthPage("login", "Invalid username or password", s.version))
		return
	}
	if err := s.startSessionCookie(w, r, user.ID); err != nil {
		s.render(w, r, http.StatusInternalServerError, views.AuthPage("login", "Could not create session", s.version))
		return
	}
	_ = s.store.RecordAudit(r.Context(), user.Username, "login", "auth", user.Username, r.RemoteAddr, "ok")
	http.Redirect(w, r, "/racks", http.StatusSeeOther)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	if c, err := r.Cookie(sessionCookieName); err == nil {
		_ = s.store.DeleteSession(r.Context(), c.Value)
	}
	_ = s.store.RecordAudit(r.Context(), sess.Username, "logout", "auth", sess.Username, "signed out", "ok")
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.cfg.SecureCookies,
	})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Server) startSessionCookie(w http.ResponseWriter, r *http.Request, userID int64) error {
	raw, err := s.store.CreateSession(r.Context(), userID, s.cfg.SessionTTL, r.UserAgent(), r.RemoteAddr)
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    raw,
		Path:     "/",
		Expires:  time.Now().UTC().Add(s.cfg.SessionTTL),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.cfg.SecureCookies,
	})
	return nil
}
