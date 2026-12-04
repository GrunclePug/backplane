package server

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/grunclepug/backplane/internal/store"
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

	user, err := s.store.CreateInitialUser(r.Context(), username, password)
	if errors.Is(err, store.ErrSetupComplete) {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	if err != nil {
		s.render(w, r, http.StatusBadRequest, views.AuthPage("setup", err.Error(), s.version))
		return
	}
	s.recordAuditBestEffort(r.Context(), user.Username, "setup_admin", "user", user.Username, "initial administrator created", "ok")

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
	ip := s.clientIP(r)
	allowed, shouldAudit := s.loginLimiter.Allow(ip)
	if !allowed {
		w.Header().Set("Retry-After", "300")
		s.render(w, r, http.StatusTooManyRequests, views.AuthPage("login", "Too many failed login attempts. Please wait a few minutes and try again.", s.version))
		return
	}

	if err := r.ParseForm(); err != nil {
		s.render(w, r, http.StatusBadRequest, views.AuthPage("login", "Invalid form submission", s.version))
		return
	}
	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")

	res, err := s.store.BeginLogin(r.Context(), username, password, s.cfg.SessionTTL, r.UserAgent(), r.RemoteAddr)
	if err != nil {
		if shouldAudit {
			s.recordAuditBestEffort(r.Context(), username, "login", "auth", username, "invalid credentials from "+ip, "denied")
		}
		s.render(w, r, http.StatusUnauthorized, views.AuthPage("login", "Invalid username or password", s.version))
		return
	}

	if res.Requires2FA {
		// Do NOT reset loginLimiter until Step 2 succeeds.
		s.set2FAChallengeCookie(w, res.ChallengeToken)
		http.Redirect(w, r, "/login/2fa", http.StatusSeeOther)
		return
	}

	s.loginLimiter.Reset(ip)
	s.setSessionCookie(w, res.SessionToken)
	s.recordAuditBestEffort(r.Context(), res.User.Username, "login", "auth", res.User.Username, ip, "ok")
	http.Redirect(w, r, "/racks", http.StatusSeeOther)
}

func (s *Server) handleLogin2FAForm(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	cookie, err := r.Cookie(challenge2FACookieName)
	if err != nil || cookie.Value == "" {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	_, username, err := s.store.PeekLoginChallenge(r.Context(), cookie.Value)
	if err != nil {
		s.clear2FAChallengeCookie(w)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	s.render(w, r, http.StatusOK, views.Auth2FAPage(username, "", s.version))
}

func (s *Server) handleLogin2FASubmit(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ip := s.clientIP(r)
	if allowed, _ := s.loginLimiter.Allow(ip); !allowed {
		w.Header().Set("Retry-After", "300")
		s.render(w, r, http.StatusTooManyRequests, views.AuthPage("login", "Too many failed login attempts. Please wait a few minutes and try again.", s.version))
		return
	}
	cookie, err := r.Cookie(challenge2FACookieName)
	if err != nil || cookie.Value == "" {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	ch, username, err := s.store.PeekLoginChallenge(r.Context(), cookie.Value)
	if err != nil {
		s.clear2FAChallengeCookie(w)
		s.render(w, r, http.StatusUnauthorized, views.AuthPage("login", "Verification challenge expired. Please sign in again.", s.version))
		return
	}
	userKey := fmt.Sprintf("user:%d", ch.UserID)
	if allowed, shouldAudit := s.totpLimiter.Allow(userKey); !allowed {
		if shouldAudit {
			s.recordAuditBestEffort(r.Context(), username, "login_2fa", "auth", username, "rate limited from "+ip, "denied")
		}
		w.Header().Set("Retry-After", "300")
		s.render(w, r, http.StatusTooManyRequests, views.Auth2FAPage(username, "Too many failed verification attempts. Please wait a few minutes and try again.", s.version))
		return
	}

	if err := r.ParseForm(); err != nil {
		s.render(w, r, http.StatusBadRequest, views.Auth2FAPage(username, "Invalid form submission", s.version))
		return
	}
	code := strings.TrimSpace(r.FormValue("code"))

	user, rawSession, method, err := s.store.CompleteLogin2FA(r.Context(), cookie.Value, code, s.cfg.SessionTTL, r.UserAgent(), r.RemoteAddr)
	if err != nil {
		s.recordAuditBestEffort(r.Context(), username, "login_2fa", "auth", username, err.Error()+" from "+ip, "denied")
		if errors.Is(err, store.ErrChallengeExpired) || errors.Is(err, store.ErrChallengeExhausted) {
			s.clear2FAChallengeCookie(w)
			s.render(w, r, http.StatusUnauthorized, views.AuthPage("login", "Verification challenge expired or exceeded attempts. Please sign in again.", s.version))
			return
		}
		s.render(w, r, http.StatusUnauthorized, views.Auth2FAPage(username, "Invalid verification or recovery code.", s.version))
		return
	}

	s.clear2FAChallengeCookie(w)
	s.loginLimiter.Reset(ip)
	s.totpLimiter.Reset(userKey)
	s.setSessionCookie(w, rawSession)
	s.recordAuditBestEffort(r.Context(), user.Username, "login", "auth", user.Username, fmt.Sprintf("%s via %s", ip, method), "ok")
	http.Redirect(w, r, "/racks", http.StatusSeeOther)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	if c, err := r.Cookie(sessionCookieName); err == nil {
		_ = s.store.DeleteSession(r.Context(), c.Value)
	}
	s.publishSessionRevoked(sess.UserID)
	s.recordAuditBestEffort(r.Context(), sess.Username, "logout", "auth", sess.Username, "signed out", "ok")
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

func (s *Server) buildAccountView(r *http.Request, freshCodes []string) (views.AccountViewData, error) {
	sess := currentSession(r)
	rawTok := ""
	if c, err := r.Cookie(sessionCookieName); err == nil {
		rawTok = c.Value
	}
	u, err := s.store.GetUserByID(r.Context(), sess.UserID)
	if err != nil {
		return views.AccountViewData{}, err
	}
	unused, err := s.store.CountUnusedRecoveryCodes(r.Context(), sess.UserID)
	if err != nil {
		return views.AccountViewData{}, err
	}
	pendingSecret, err := s.store.GetPendingTOTPEnrollment(r.Context(), sess.UserID, rawTok)
	if err != nil {
		return views.AccountViewData{}, err
	}
	sessions, err := s.store.ListUserSessions(r.Context(), sess.UserID, rawTok)
	if err != nil {
		return views.AccountViewData{}, err
	}
	otpURI := ""
	qrSize := 0
	qrPath := ""
	if pendingSecret != "" {
		otpURI = store.BuildOTPAuthURI("backplane", u.Username, pendingSecret)
		if qr, qErr := store.EncodeQR([]byte(otpURI)); qErr == nil {
			qrSize, qrPath = qr.SVGPath(4)
		}
	}
	return views.AccountViewData{
		TOTPEnabled:         u.TOTPEnabled,
		UnusedRecoveryCodes: unused,
		PendingSecret:       pendingSecret,
		PendingOTPAuthURI:   otpURI,
		PendingQRSize:       qrSize,
		PendingQRPath:       qrPath,
		FreshRecoveryCodes:  freshCodes,
		Sessions:            sessions,
		NextURL:             safeRelativeNext(r.URL.Query().Get("next")),
	}, nil
}

func (s *Server) handleAccountPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	data, err := s.buildAccountView(r, nil)
	if err != nil {
		http.Error(w, "load account: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, http.StatusOK, views.AccountPage(s.pageMeta(r, "Account", "account"), data))
}

func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	rawTok := sessionCookieValue(r)
	userKey := fmt.Sprintf("user:%d", sess.UserID)
	if allowed, _ := s.passwordLimiter.Allow(userKey); !allowed {
		w.Header().Set("Retry-After", "300")
		s.recordAuditBestEffort(r.Context(), sess.Username, "change_password", "user", sess.Username, "rate limited", "denied")
		redirectWithMsg(w, r, "/account", "err", "Too many failed verification attempts. Wait a few minutes and try again.")
		return
	}
	if err := r.ParseForm(); err != nil {
		redirectWithMsg(w, r, "/account", "err", "Invalid form submission")
		return
	}
	current := r.FormValue("current_password")
	nextPass := r.FormValue("new_password")
	confirm := r.FormValue("confirm_password")

	if len(nextPass) < 8 {
		redirectWithMsg(w, r, "/account", "err", "New password must be at least 8 characters")
		return
	}
	if nextPass != confirm {
		redirectWithMsg(w, r, "/account", "err", "New passwords do not match")
		return
	}
	newRaw, err := s.store.ChangePasswordAndRotate(r.Context(), sess.UserID, rawTok, current, nextPass, s.cfg.SessionTTL, r.UserAgent(), r.RemoteAddr)
	if err != nil {
		s.recordAuditBestEffort(r.Context(), sess.Username, "change_password", "user", sess.Username, "failed verification", "denied")
		redirectWithMsg(w, r, "/account", "err", err.Error())
		return
	}
	s.passwordLimiter.Reset(userKey)
	s.setSessionCookie(w, newRaw)
	s.publishSessionRevoked(sess.UserID)
	s.recordAuditBestEffort(r.Context(), sess.Username, "change_password", "user", sess.Username, "password updated and other sessions revoked", "ok")
	redirectWithMsg(w, r, "/account", "ok", "Password updated and other sessions signed out")
}

func (s *Server) handleElevateSession(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	sess := currentSession(r)
	rawTok := sessionCookieValue(r)
	if err := r.ParseForm(); err != nil {
		redirectWithMsg(w, r, "/account#elevate", "err", "Invalid form submission")
		return
	}
	userKey := fmt.Sprintf("user:%d", sess.UserID)
	if allowed, _ := s.totpLimiter.Allow(userKey); !allowed {
		w.Header().Set("Retry-After", "300")
		s.recordAuditBestEffort(r.Context(), sess.Username, "elevate_session", "auth", sess.Username, "rate limited", "denied")
		redirectWithMsg(w, r, "/account#elevate", "err", "Too many failed verification attempts. Wait a few minutes and try again.")
		return
	}

	password := r.FormValue("password")
	totpCode := r.FormValue("totp_code")
	nextURL := safeRelativeNext(r.FormValue("next"))
	if nextURL == "" {
		nextURL = "/account"
	}

	newRaw, _, err := s.store.ElevateSession(r.Context(), sess.UserID, rawTok, password, totpCode, s.cfg.SessionTTL, r.UserAgent(), r.RemoteAddr)
	if err != nil {
		s.recordAuditBestEffort(r.Context(), sess.Username, "elevate_session", "auth", sess.Username, err.Error(), "denied")
		redirectWithMsg(w, r, "/account#elevate", "err", "Re-authentication failed: "+err.Error())
		return
	}

	s.totpLimiter.Reset(userKey)
	s.setSessionCookie(w, newRaw)
	s.recordAuditBestEffort(r.Context(), sess.Username, "elevate_session", "auth", sess.Username, "15m elevated window granted", "ok")
	redirectWithMsg(w, r, nextURL, "ok", "Elevated mode unlocked for 15 minutes")
}

func (s *Server) handleLockSession(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	rawTok := sessionCookieValue(r)
	_ = r.ParseForm()
	nextURL := safeRelativeNext(r.FormValue("next"))
	if nextURL == "" {
		nextURL = "/account"
	}
	locked, err := s.store.LockSession(r.Context(), rawTok)
	if err != nil {
		redirectWithMsg(w, r, nextURL, "err", "Could not lock elevated mode: "+err.Error())
		return
	}
	if !locked {
		redirectWithMsg(w, r, nextURL, "err", "Session changed concurrently; refresh and verify elevated mode is locked")
		return
	}
	s.recordAuditBestEffort(r.Context(), sess.Username, "lock_session", "auth", sess.Username, "elevated mode locked", "ok")
	redirectWithMsg(w, r, nextURL, "ok", "Elevated mode locked")
}

func (s *Server) handleTOTPStart(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	sess := currentSession(r)
	rawTok := sessionCookieValue(r)
	userKey := fmt.Sprintf("user:%d", sess.UserID)
	if allowed, _ := s.passwordLimiter.Allow(userKey); !allowed {
		w.Header().Set("Retry-After", "300")
		s.recordAuditBestEffort(r.Context(), sess.Username, "totp_enroll_start", "user", sess.Username, "rate limited", "denied")
		redirectWithMsg(w, r, "/account#totp", "err", "Too many failed verification attempts. Wait a few minutes and try again.")
		return
	}
	if err := r.ParseForm(); err != nil {
		redirectWithMsg(w, r, "/account#totp", "err", "Invalid form submission")
		return
	}
	if _, err := s.store.StartTOTPEnrollment(r.Context(), sess.UserID, r.FormValue("current_password"), rawTok, r.RemoteAddr, r.UserAgent()); err != nil {
		s.recordAuditBestEffort(r.Context(), sess.Username, "totp_enroll_start", "user", sess.Username, err.Error(), "denied")
		redirectWithMsg(w, r, "/account#totp", "err", "Could not start 2FA setup: "+err.Error())
		return
	}
	s.passwordLimiter.Reset(userKey)
	redirectWithMsg(w, r, "/account#totp", "ok", "Add the secret to your authenticator app and enter a 6-digit code to confirm")
}

func (s *Server) handleTOTPCancel(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	_ = s.store.CancelTOTPEnrollment(r.Context(), sess.UserID, sessionCookieValue(r))
	redirectWithMsg(w, r, "/account#totp", "ok", "Cancelled 2FA setup")
}

func (s *Server) handleTOTPConfirm(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	sess := currentSession(r)
	rawTok := sessionCookieValue(r)
	userKey := fmt.Sprintf("user:%d", sess.UserID)
	if allowed, _ := s.totpLimiter.Allow(userKey); !allowed {
		w.Header().Set("Retry-After", "300")
		redirectWithMsg(w, r, "/account#totp", "err", "Too many failed attempts. Wait a few minutes and try again.")
		return
	}
	if err := r.ParseForm(); err != nil {
		redirectWithMsg(w, r, "/account#totp", "err", "Invalid form submission")
		return
	}

	newRaw, recoveryCodes, err := s.store.ConfirmTOTPEnrollment(r.Context(), sess.UserID, rawTok, r.FormValue("code"), s.cfg.SessionTTL, r.UserAgent(), r.RemoteAddr)
	if err != nil {
		s.recordAuditBestEffort(r.Context(), sess.Username, "totp_enroll_confirm", "user", sess.Username, err.Error(), "denied")
		redirectWithMsg(w, r, "/account#totp", "err", "Could not confirm 2FA: "+err.Error())
		return
	}

	s.totpLimiter.Reset(userKey)
	s.setSessionCookie(w, newRaw)
	s.publishSessionRevoked(sess.UserID)
	s.recordAuditBestEffort(r.Context(), sess.Username, "totp_enabled", "user", sess.Username, "2FA enabled and other sessions revoked", "ok")

	// Render directly with Cache-Control: no-store so the 8 recovery codes are displayed once without URL leakage.
	sessions, _ := s.store.ListUserSessions(r.Context(), sess.UserID, newRaw)
	meta := s.pageMeta(r, "Account", "account")
	meta.TOTPEnabled = true
	meta.ElevatedUntil = nil
	meta.Flash = "Two-factor authentication enabled. Save your recovery codes below."
	s.render(w, r, http.StatusOK, views.AccountPage(meta, views.AccountViewData{
		TOTPEnabled:         true,
		UnusedRecoveryCodes: len(recoveryCodes),
		FreshRecoveryCodes:  recoveryCodes,
		Sessions:            sessions,
	}))
}

func (s *Server) handleTOTPDisable(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	sess := currentSession(r)
	rawTok := sessionCookieValue(r)
	userKey := fmt.Sprintf("user:%d", sess.UserID)
	if allowed, _ := s.totpLimiter.Allow(userKey); !allowed {
		w.Header().Set("Retry-After", "300")
		redirectWithMsg(w, r, "/account#totp", "err", "Too many failed attempts. Wait a few minutes and try again.")
		return
	}
	if err := r.ParseForm(); err != nil {
		redirectWithMsg(w, r, "/account#totp", "err", "Invalid form submission")
		return
	}
	newRaw, err := s.store.DisableTOTP(r.Context(), sess.UserID, rawTok, r.FormValue("current_password"), r.FormValue("code"), s.cfg.SessionTTL, r.UserAgent(), r.RemoteAddr)
	if err != nil {
		s.recordAuditBestEffort(r.Context(), sess.Username, "totp_disable", "user", sess.Username, err.Error(), "denied")
		redirectWithMsg(w, r, "/account#totp", "err", "Could not disable 2FA: "+err.Error())
		return
	}
	s.totpLimiter.Reset(userKey)
	s.setSessionCookie(w, newRaw)
	s.publishSessionRevoked(sess.UserID)
	s.recordAuditBestEffort(r.Context(), sess.Username, "totp_disabled", "user", sess.Username, "2FA disabled and other sessions revoked", "ok")
	redirectWithMsg(w, r, "/account#totp", "ok", "Two-factor authentication disabled")
}

func (s *Server) handleRecoveryRegenerate(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	sess := currentSession(r)
	rawTok := sessionCookieValue(r)
	userKey := fmt.Sprintf("user:%d", sess.UserID)
	if allowed, _ := s.totpLimiter.Allow(userKey); !allowed {
		w.Header().Set("Retry-After", "300")
		redirectWithMsg(w, r, "/account#totp", "err", "Too many failed attempts. Wait a few minutes and try again.")
		return
	}
	if err := r.ParseForm(); err != nil {
		redirectWithMsg(w, r, "/account#totp", "err", "Invalid form submission")
		return
	}
	newRaw, codes, err := s.store.RegenerateRecoveryCodes(r.Context(), sess.UserID, rawTok, r.FormValue("current_password"), r.FormValue("code"), s.cfg.SessionTTL, r.UserAgent(), r.RemoteAddr)
	if err != nil {
		s.recordAuditBestEffort(r.Context(), sess.Username, "recovery_regen", "user", sess.Username, err.Error(), "denied")
		redirectWithMsg(w, r, "/account#totp", "err", "Could not regenerate recovery codes: "+err.Error())
		return
	}
	s.totpLimiter.Reset(userKey)
	s.setSessionCookie(w, newRaw)
	s.publishSessionRevoked(sess.UserID)
	s.recordAuditBestEffort(r.Context(), sess.Username, "recovery_regen", "user", sess.Username, "recovery codes regenerated and other sessions revoked", "ok")

	sessions, _ := s.store.ListUserSessions(r.Context(), sess.UserID, newRaw)
	meta := s.pageMeta(r, "Account", "account")
	meta.TOTPEnabled = true
	meta.ElevatedUntil = nil
	meta.Flash = "Generated 8 new single-use recovery codes. Save them below."
	s.render(w, r, http.StatusOK, views.AccountPage(meta, views.AccountViewData{
		TOTPEnabled:         true,
		UnusedRecoveryCodes: len(codes),
		FreshRecoveryCodes:  codes,
		Sessions:            sessions,
	}))
}

func (s *Server) handleRevokeSession(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	if err := r.ParseForm(); err != nil {
		redirectWithMsg(w, r, "/account", "err", "Invalid form submission")
		return
	}
	targetHash := strings.TrimSpace(r.FormValue("token_hash"))
	if targetHash == "" || targetHash == sess.TokenHash {
		redirectWithMsg(w, r, "/account", "err", "Use Sign out to end your current session")
		return
	}
	deleted, err := s.store.RevokeUserSession(r.Context(), sess.UserID, targetHash)
	if err != nil {
		redirectWithMsg(w, r, "/account", "err", err.Error())
		return
	}
	if deleted {
		s.publishSessionRevoked(sess.UserID)
		s.recordAuditBestEffort(r.Context(), sess.Username, "revoke_session", "auth", sess.Username, "revoked session", "ok")
	}
	redirectWithMsg(w, r, "/account", "ok", "Session revoked")
}

func (s *Server) handleRevokeOtherSessions(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	n, err := s.store.RevokeOtherSessions(r.Context(), sess.UserID, sessionCookieValue(r))
	if err != nil {
		redirectWithMsg(w, r, "/account", "err", err.Error())
		return
	}
	s.publishSessionRevoked(sess.UserID)
	s.recordAuditBestEffort(r.Context(), sess.Username, "revoke_other_sessions", "auth", sess.Username, fmt.Sprintf("revoked %d session(s)", n), "ok")
	redirectWithMsg(w, r, "/account", "ok", fmt.Sprintf("Signed out %d other session(s)", n))
}

func (s *Server) publishSessionRevoked(userID int64) {
	if s.broker != nil && userID > 0 {
		s.broker.Publish(fmt.Sprintf("session-revoked:%d", userID), "revoked")
	}
}

func (s *Server) startSessionCookie(w http.ResponseWriter, r *http.Request, userID int64) error {
	raw, err := s.store.CreateSession(r.Context(), userID, s.cfg.SessionTTL, r.UserAgent(), r.RemoteAddr)
	if err != nil {
		return err
	}
	s.setSessionCookie(w, raw)
	return nil
}

func (s *Server) setSessionCookie(w http.ResponseWriter, raw string) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    raw,
		Path:     "/",
		Expires:  time.Now().UTC().Add(s.cfg.SessionTTL),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.cfg.SecureCookies,
	})
}

func (s *Server) set2FAChallengeCookie(w http.ResponseWriter, raw string) {
	http.SetCookie(w, &http.Cookie{
		Name:     challenge2FACookieName,
		Value:    raw,
		Path:     "/login",
		MaxAge:   300,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.cfg.SecureCookies,
	})
}

func (s *Server) clear2FAChallengeCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     challenge2FACookieName,
		Value:    "",
		Path:     "/login",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.cfg.SecureCookies,
	})
}

func sessionCookieValue(r *http.Request) string {
	if c, err := r.Cookie(sessionCookieName); err == nil {
		return c.Value
	}
	return ""
}

func safeRelativeNext(raw string) string {
	u := strings.TrimSpace(raw)
	if u == "" || !strings.HasPrefix(u, "/") || strings.HasPrefix(u, "//") || strings.Contains(u, `\`) {
		return ""
	}
	for _, r := range u {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	parsed, err := url.Parse(u)
	if err != nil || parsed.Scheme != "" || parsed.Host != "" {
		return ""
	}
	if !strings.HasPrefix(parsed.Path, "/") || strings.HasPrefix(parsed.Path, "//") {
		return ""
	}
	return u
}
