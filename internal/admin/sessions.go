package admin

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"aisense/internal/config"
)

const sessionCookie = "aisense_session"
const sessionLifetime = 12 * time.Hour
const authMapLimit = 4096

type adminSession struct {
	binding        [32]byte
	expires        time.Time
	pending        string
	pendingExpires time.Time
}

func authBinding(c config.AdminCfg) [32]byte {
	b, _ := json.Marshal([]string{c.Username, c.Password, c.TOTPSecret})
	return sha256.Sum256(b)
}

// authThrottleDelay returns how long a client must wait before another
// login/2FA attempt is accepted, growing exponentially with consecutive
// failures (capped at 30s) so password and TOTP brute force are impractical.
// Call with authMu held.
func (s *Server) authThrottleDelay(now time.Time) time.Duration {
	if s.authFailures <= 0 {
		return 0
	}
	shift := s.authFailures - 1
	if shift > 6 {
		shift = 6
	}
	delay := 500 * time.Millisecond * time.Duration(uint64(1)<<uint(shift))
	if delay > 30*time.Second {
		delay = 30 * time.Second
	}
	remaining := delay - now.Sub(s.authFailedAt)
	if remaining < 0 {
		return 0
	}
	return remaining
}

// recordAuthFailureLocked and recordAuthSuccessLocked track consecutive
// credential/TOTP failures used by authThrottleDelay. Call with authMu held.
func (s *Server) recordAuthFailureLocked(now time.Time) {
	s.authFailures++
	s.authFailedAt = now
}

func (s *Server) recordAuthSuccessLocked() {
	s.authFailures = 0
}

// authenticate checks either an active admin session cookie or throttled HTTP
// BasicAuth on /admin/api/* (when TOTP is not enabled). Failed BasicAuth
// attempts share the same exponential backoff as /admin/api/login so BasicAuth
// cannot be used to bypass login brute-force protection.
func (s *Server) authenticate(r *http.Request) (bool, time.Duration) {
	if _, ok := s.session(r); ok {
		return true, 0
	}
	cfg := s.Cfg.Get().Server.Admin
	username, password, ok := r.BasicAuth()
	if !ok || cfg.TOTPSecret != "" || !strings.HasPrefix(r.URL.Path, "/admin/api/") {
		return false, 0
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	now := time.Now()
	if wait := s.authThrottleDelay(now); wait > 0 {
		return false, wait
	}
	if !credentialsMatch(cfg, username, password) {
		s.recordAuthFailureLocked(now)
		return false, 0
	}
	s.recordAuthSuccessLocked()
	return true, 0
}

func credentialsMatch(c config.AdminCfg, username, password string) bool {
	u, cu := sha256.Sum256([]byte(username)), sha256.Sum256([]byte(c.Username))
	usernameOK := subtle.ConstantTimeCompare(u[:], cu[:])
	// passwordMatches runs unconditionally (not short-circuited on a username
	// mismatch) so a wrong username can't be distinguished from a wrong
	// password by response time.
	passwordOK := passwordMatches(c.Password, password)
	return c.Username != "" && c.Password != "" && usernameOK == 1 && passwordOK
}

// passwordMatches checks candidate against the admin's stored password,
// which is either HashPassword's output (current format) or a legacy
// plaintext value from before password hashing was added. A legacy match is
// migrated to a hash by the caller (see login()); passwordMatches itself only
// verifies.
func passwordMatches(stored, candidate string) bool {
	if isHashedPassword(stored) {
		return verifyHashedPassword(stored, candidate)
	}
	p, cp := sha256.Sum256([]byte(candidate)), sha256.Sum256([]byte(stored))
	return subtle.ConstantTimeCompare(p[:], cp[:]) == 1
}

type persistedAdminSession struct {
	TokenHash string    `json:"token_hash"`
	Binding   string    `json:"binding"`
	Expires   time.Time `json:"expires"`
}

func sessionTokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (s *Server) sessionsPath() string {
	if s == nil || s.Cfg == nil {
		return ""
	}
	cfgPath := strings.TrimSpace(s.Cfg.Path())
	if cfgPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(cfgPath), "admin-sessions.json")
}

func (s *Server) ensureSessionsLoadedLocked(now time.Time, binding [32]byte) {
	if s.sessionsLoaded {
		return
	}
	s.sessionsLoaded = true
	if s.sessions == nil {
		s.sessions = make(map[string]*adminSession)
	}
	if s.persistedSessions == nil {
		s.persistedSessions = make(map[string]*adminSession)
	}
	path := s.sessionsPath()
	if path == "" {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var records []persistedAdminSession
	if json.Unmarshal(raw, &records) != nil {
		return
	}
	expectedBinding := hex.EncodeToString(binding[:])
	for _, rec := range records {
		if rec.TokenHash == "" || rec.Binding != expectedBinding || !now.Before(rec.Expires) {
			continue
		}
		if len(s.persistedSessions) >= authMapLimit {
			break
		}
		s.persistedSessions[rec.TokenHash] = &adminSession{binding: binding, expires: rec.Expires}
	}
}

func (s *Server) persistSessionsLocked(now time.Time, binding [32]byte) {
	path := s.sessionsPath()
	if path == "" {
		return
	}
	merged := make(map[string]*adminSession, len(s.persistedSessions)+len(s.sessions))
	for h, v := range s.persistedSessions {
		if v != nil && now.Before(v.expires) && v.binding == binding {
			merged[h] = &adminSession{binding: v.binding, expires: v.expires}
		} else {
			delete(s.persistedSessions, h)
		}
	}
	for rawToken, v := range s.sessions {
		if v != nil && now.Before(v.expires) && v.binding == binding {
			h := sessionTokenHash(rawToken)
			merged[h] = &adminSession{binding: v.binding, expires: v.expires}
			s.persistedSessions[h] = merged[h]
		}
	}
	bindingHex := hex.EncodeToString(binding[:])
	out := make([]persistedAdminSession, 0, len(merged))
	for h, v := range merged {
		if len(out) >= authMapLimit {
			break
		}
		out = append(out, persistedAdminSession{
			TokenHash: h,
			Binding:   bindingHex,
			Expires:   v.expires,
		})
	}
	data, err := json.Marshal(out)
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	tmp, err := os.CreateTemp(filepath.Dir(path), "admin-sessions-*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	_ = os.Chmod(tmpPath, 0o600)
	if os.Rename(tmpPath, path) != nil {
		_ = os.Remove(tmpPath)
	}
}

func (s *Server) session(r *http.Request) (string, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return "", false
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	now := time.Now()
	binding := authBinding(s.Cfg.Get().Server.Admin)
	s.ensureSessionsLoadedLocked(now, binding)
	v := s.sessions[c.Value]
	if v == nil {
		if pv := s.persistedSessions[sessionTokenHash(c.Value)]; pv != nil && now.Before(pv.expires) && pv.binding == binding {
			if len(s.sessions) < authMapLimit {
				s.sessions[c.Value] = &adminSession{binding: pv.binding, expires: pv.expires}
				v = s.sessions[c.Value]
			} else {
				v = pv
			}
		}
	}
	if v == nil {
		return "", false
	}
	if !now.Before(v.expires) || v.binding != binding {
		delete(s.sessions, c.Value)
		if h := sessionTokenHash(c.Value); s.persistedSessions[h] != nil {
			delete(s.persistedSessions, h)
			s.persistSessionsLocked(now, binding)
		}
		return "", false
	}
	return c.Value, true
}

func requestIsHTTPS(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	if proto := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0]); strings.EqualFold(proto, "https") {
		return true
	}
	return false
}

func sameOrigin(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	scheme := "http"
	if requestIsHTTPS(r) {
		scheme = "https"
	}
	if u.Scheme != scheme {
		return false
	}
	if strings.EqualFold(u.Host, r.Host) {
		return true
	}
	if fhost := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Host"), ",")[0]); fhost != "" && strings.EqualFold(u.Host, fhost) {
		return true
	}
	return false
}

func (s *Server) authJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		s.writeJSON(w, 415, map[string]string{"error": "application/json required"})
		return false
	}
	if !sameOrigin(r) {
		s.writeJSON(w, 403, map[string]string{"error": "same-origin request required"})
		return false
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	if d.Decode(v) != nil || d.Decode(new(any)) != io.EOF {
		s.writeJSON(w, 400, map[string]string{"error": "invalid JSON"})
		return false
	}
	return true
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var in struct{ Username, Password, Code string }
	if !s.authJSON(w, r, &in) {
		return
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	now := time.Now()
	if wait := s.authThrottleDelay(now); wait > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		s.writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many attempts; try again shortly"})
		return
	}
	c := s.Cfg.Get().Server.Admin
	if !credentialsMatch(c, in.Username, in.Password) {
		s.recordAuthFailureLocked(now)
		s.unauthorized(w, true)
		return
	}
	if !isHashedPassword(c.Password) {
		// Self-healing migration: this plaintext password just verified, so
		// replace it with its hash now. Refresh c (and so the binding below)
		// to the post-migration config so the session this login is about to
		// create matches every later authBinding check, rather than being
		// invalidated by the migration that just happened under it.
		legacy := c.Password
		if hash, err := HashPassword(in.Password); err == nil {
			if updateErr := s.Cfg.Update(func(next *config.Config) error {
				if next.Server.Admin.Password != legacy {
					return errors.New("admin password changed concurrently")
				}
				next.Server.Admin.Password = hash
				return nil
			}); updateErr == nil {
				c = s.Cfg.Get().Server.Admin
			}
		}
	}
	binding := authBinding(c)
	s.ensureSessionsLoadedLocked(now, binding)
	for k, v := range s.sessions {
		if !now.Before(v.expires) || v.binding != binding {
			delete(s.sessions, k)
		}
	}
	for h, v := range s.persistedSessions {
		if !now.Before(v.expires) || v.binding != binding {
			delete(s.persistedSessions, h)
		}
	}
	if len(s.sessions) >= authMapLimit || len(s.persistedSessions) >= authMapLimit {
		s.writeJSON(w, 503, map[string]string{"error": "session capacity reached"})
		return
	}
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		s.writeJSON(w, 500, map[string]string{"error": "session creation failed"})
		return
	}
	if c.TOTPSecret != "" {
		err := s.Cfg.Update(func(next *config.Config) error {
			a := &next.Server.Admin
			if authBinding(*a) != authBinding(c) {
				return errors.New("credentials changed")
			}
			counter, ok := verifyTOTPCounter(a.TOTPSecret, in.Code, now, a.TOTPLastCounter)
			if !ok {
				return errors.New("invalid code")
			}
			a.TOTPLastCounter = counter
			return nil
		})
		if err != nil {
			s.recordAuthFailureLocked(now)
			s.unauthorized(w, true)
			return
		}
	}
	s.recordAuthSuccessLocked()
	key := hex.EncodeToString(token[:])
	if old, err := r.Cookie(sessionCookie); err == nil {
		delete(s.sessions, old.Value)
		delete(s.persistedSessions, sessionTokenHash(old.Value))
	}
	entry := &adminSession{binding: binding, expires: now.Add(sessionLifetime)}
	s.sessions[key] = entry
	s.persistedSessions[sessionTokenHash(key)] = &adminSession{binding: binding, expires: entry.expires}
	s.persistSessionsLocked(now, binding)
	cookiePath := s.basePath() + "/"
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: key, Path: cookiePath, HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: requestIsHTTPS(r), Expires: now.Add(sessionLifetime), MaxAge: int(sessionLifetime.Seconds())})
	s.writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	s.authMu.Lock()
	now := time.Now()
	binding := authBinding(s.Cfg.Get().Server.Admin)
	s.ensureSessionsLoadedLocked(now, binding)
	if c, err := r.Cookie(sessionCookie); err == nil {
		delete(s.sessions, c.Value)
		delete(s.persistedSessions, sessionTokenHash(c.Value))
	}
	s.persistSessionsLocked(now, binding)
	s.authMu.Unlock()
	cookiePath := s.basePath() + "/"
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: cookiePath, HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: requestIsHTTPS(r), MaxAge: -1, Expires: time.Unix(1, 0)})
	s.writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) twoFactor(w http.ResponseWriter, r *http.Request, path string) {
	key, ok := s.session(r)
	if !ok {
		s.unauthorized(w, true)
		return
	}
	if path == "2fa" && r.Method == http.MethodGet {
		s.writeJSON(w, 200, map[string]bool{"enabled": s.Cfg.Get().Server.Admin.TOTPSecret != ""})
		return
	}
	if r.Method != http.MethodPost || (path != "2fa/setup" && path != "2fa/enable" && path != "2fa/disable") {
		http.NotFound(w, r)
		return
	}
	var in struct{ Password, Code string }
	if !s.authJSON(w, r, &in) {
		return
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	c := s.Cfg.Get().Server.Admin
	v := s.sessions[key]
	now := time.Now()
	if v == nil || v.binding != authBinding(c) || !now.Before(v.expires) {
		s.unauthorized(w, true)
		return
	}
	if wait := s.authThrottleDelay(now); wait > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		s.writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many attempts; try again shortly"})
		return
	}
	if path != "2fa/enable" && !credentialsMatch(c, c.Username, in.Password) {
		s.recordAuthFailureLocked(now)
		// The session is valid; reserve 401 for expired/missing sessions so the
		// UI can display a password error without redirecting away from the form.
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "incorrect current password"})
		return
	}
	if path == "2fa/setup" {
		if c.TOTPSecret != "" {
			s.writeJSON(w, 409, map[string]string{"error": "2FA already enabled"})
			return
		}
		secret, err := GenerateTOTPSecret()
		if err != nil {
			s.writeJSON(w, 500, map[string]string{"error": "secret generation failed"})
			return
		}
		v.pending, v.pendingExpires = secret, now.Add(10*time.Minute)
		s.writeJSON(w, 200, map[string]string{"secret": secret, "url": TOTPAuthURL(secret, c.Username)})
		return
	}
	err := s.Cfg.Update(func(next *config.Config) error {
		a := &next.Server.Admin
		if authBinding(*a) != v.binding {
			return errors.New("credentials changed")
		}
		if path == "2fa/enable" {
			if a.TOTPSecret != "" || v.pending == "" || !now.Before(v.pendingExpires) {
				return errors.New("setup expired or unavailable")
			}
			counter, valid := verifyTOTPCounter(v.pending, in.Code, now, -1)
			if !valid {
				return errors.New("invalid code")
			}
			a.TOTPSecret, a.TOTPLastCounter = v.pending, counter
		} else {
			if _, valid := verifyTOTPCounter(a.TOTPSecret, in.Code, now, a.TOTPLastCounter); !valid {
				return errors.New("invalid code")
			}
			a.TOTPSecret, a.TOTPLastCounter = "", 0
		}
		return nil
	})
	if err != nil {
		s.recordAuthFailureLocked(now)
		s.writeJSON(w, 400, map[string]string{"error": "invalid code or setup expired"})
		return
	}
	s.recordAuthSuccessLocked()
	// Enabling/disabling changes the binding and revokes every session.
	clear(s.sessions)
	clear(s.persistedSessions)
	s.persistSessionsLocked(now, authBinding(s.Cfg.Get().Server.Admin))
	s.writeJSON(w, 200, map[string]bool{"ok": true})
}
