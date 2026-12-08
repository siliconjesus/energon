package hub

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

const (
	cookieName     = "energon_session"
	flowCookieName = "energon_login"
	sessionLife    = 7 * 24 * time.Hour
)

// Session is who is using the UI. It lives in an HMAC-signed cookie.
type Session struct {
	User  string `json:"u"`
	Name  string `json:"n"`
	Admin bool   `json:"a"`
	Via   string `json:"v"` // "oidc", "password" (break-glass) or "open" (no login configured)
	Exp   int64  `json:"e"`
}

// OIDCConfig points the hub at an OpenID Connect provider such as Keycloak.
type OIDCConfig struct {
	Issuer       string // e.g. https://sso.example/realms/lab
	ClientID     string
	ClientSecret string
	BaseURL      string // the hub's own public URL, e.g. https://energon.example
	UserGroup    string // members may submit jobs and cancel their own
	AdminGroup   string // members may also manage workers and any job
	GroupsClaim  string // ID-token claim with group names (Keycloak: "groups")
}

type uiAuth struct {
	password string // break-glass shared password ("" = none)
	secret   []byte
	secure   bool // mark cookies Secure (the hub is served over HTTPS)
	oidc     *oidcAuth
}

func newUIAuth(password string, oc *OIDCConfig) *uiAuth {
	a := &uiAuth{password: password}
	if s := os.Getenv("ENERGON_SECRET"); s != "" {
		a.secret = []byte(s)
	} else {
		a.secret = make([]byte, 32)
		_, _ = rand.Read(a.secret)
	}
	if oc != nil && oc.Issuer != "" {
		a.oidc = &oidcAuth{cfg: *oc}
		a.secure = strings.HasPrefix(oc.BaseURL, "https://")
	}
	return a
}

// open means no login is configured at all: everyone is an admin.
func (a *uiAuth) open() bool { return a.password == "" && a.oidc == nil }

func (a *uiAuth) mac(payload string) string {
	m := hmac.New(sha256.New, a.secret)
	m.Write([]byte(payload))
	return hex.EncodeToString(m.Sum(nil))
}

// seal signs a value for a cookie; unseal checks and decodes it.
func (a *uiAuth) seal(purpose string, v any) string {
	b, _ := json.Marshal(v)
	p := base64.RawURLEncoding.EncodeToString(b)
	return p + "." + a.mac(purpose+":"+p)
}

func (a *uiAuth) unseal(purpose, s string, v any) bool {
	p, sig, ok := strings.Cut(s, ".")
	if !ok || !hmac.Equal([]byte(sig), []byte(a.mac(purpose+":"+p))) {
		return false
	}
	b, err := base64.RawURLEncoding.DecodeString(p)
	return err == nil && json.Unmarshal(b, v) == nil
}

func (a *uiAuth) session(r *http.Request) (Session, bool) {
	if a.open() {
		return Session{User: "anonymous", Name: "anonymous", Admin: true, Via: "open"}, true
	}
	c, err := r.Cookie(cookieName)
	if err != nil {
		return Session{}, false
	}
	var s Session
	if !a.unseal("session", c.Value, &s) || time.Now().Unix() > s.Exp {
		return Session{}, false
	}
	return s, true
}

func (a *uiAuth) setSession(w http.ResponseWriter, s Session) {
	s.Exp = time.Now().Add(sessionLife).Unix()
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: a.seal("session", s), Path: "/", HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: a.secure, Expires: time.Unix(s.Exp, 0)})
}

func (a *uiAuth) clearSession(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: a.secure})
}

func (a *uiAuth) checkPassword(pw string) bool {
	return a.password != "" && subtle.ConstantTimeCompare([]byte(pw), []byte(a.password)) == 1
}

// --- OIDC ---------------------------------------------------------------

type oidcAuth struct {
	cfg OIDCConfig

	mu         sync.Mutex
	verifier   *oidc.IDTokenVerifier
	oauth      *oauth2.Config
	endSession string
}

// flow is what the hub remembers between sending the browser to the
// provider and the provider sending it back.
type flow struct {
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
	Next     string `json:"x"`
	Exp      int64  `json:"e"`
}

// setup discovers the provider on first use, so the hub starts even while
// the provider is down, and retries on the next login if it was.
func (o *oidcAuth) setup(ctx context.Context) (*oauth2.Config, *oidc.IDTokenVerifier, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.oauth != nil {
		return o.oauth, o.verifier, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	p, err := oidc.NewProvider(ctx, o.cfg.Issuer)
	if err != nil {
		return nil, nil, fmt.Errorf("OIDC discovery at %s: %w", o.cfg.Issuer, err)
	}
	var extra struct {
		EndSession string `json:"end_session_endpoint"`
	}
	_ = p.Claims(&extra)
	o.endSession = extra.EndSession
	o.verifier = p.Verifier(&oidc.Config{ClientID: o.cfg.ClientID})
	o.oauth = &oauth2.Config{
		ClientID: o.cfg.ClientID, ClientSecret: o.cfg.ClientSecret, Endpoint: p.Endpoint(),
		RedirectURL: strings.TrimRight(o.cfg.BaseURL, "/") + "/auth/callback",
		Scopes:      []string{oidc.ScopeOpenID, "profile", "email"},
	}
	log.Printf("OIDC: using %s", o.cfg.Issuer)
	return o.oauth, o.verifier, nil
}

func randomString() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// safeNext keeps post-login redirects on this site.
func safeNext(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.HasPrefix(next, "/\\") {
		return "/"
	}
	return next
}

func (s *Server) authStart(w http.ResponseWriter, r *http.Request) {
	o := s.auth.oidc
	if o == nil {
		http.NotFound(w, r)
		return
	}
	cfg, _, err := o.setup(r.Context())
	if err != nil {
		log.Print(err)
		s.render(w, r, "login", map[string]any{"Title": "Log in", "Error": "The sign-in service is not reachable right now."})
		return
	}
	f := flow{State: randomString(), Nonce: randomString(), Verifier: oauth2.GenerateVerifier(),
		Next: safeNext(r.URL.Query().Get("next")), Exp: time.Now().Add(10 * time.Minute).Unix()}
	http.SetCookie(w, &http.Cookie{Name: flowCookieName, Value: s.auth.seal("flow", f), Path: "/auth/",
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: s.auth.secure, MaxAge: 600})
	http.Redirect(w, r, cfg.AuthCodeURL(f.State, oidc.Nonce(f.Nonce), oauth2.S256ChallengeOption(f.Verifier)), http.StatusFound)
}

func (s *Server) authCallback(w http.ResponseWriter, r *http.Request) {
	o := s.auth.oidc
	if o == nil {
		http.NotFound(w, r)
		return
	}
	fail := func(msg string, err error) {
		if err != nil {
			log.Printf("OIDC login: %s: %v", msg, err)
		}
		w.WriteHeader(http.StatusForbidden)
		s.render(w, r, "login", map[string]any{"Title": "Log in", "Error": msg})
	}
	if e := r.URL.Query().Get("error"); e != "" {
		fail("Sign-in was not completed ("+e+").", nil)
		return
	}
	var f flow
	c, err := r.Cookie(flowCookieName)
	if err != nil || !s.auth.unseal("flow", c.Value, &f) || time.Now().Unix() > f.Exp {
		fail("The sign-in took too long or came from another browser. Please try again.", err)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: flowCookieName, Value: "", Path: "/auth/", MaxAge: -1})
	if subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("state")), []byte(f.State)) != 1 {
		fail("Sign-in state did not match. Please try again.", nil)
		return
	}
	cfg, verifier, err := o.setup(r.Context())
	if err != nil {
		fail("The sign-in service is not reachable right now.", err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	tok, err := cfg.Exchange(ctx, r.URL.Query().Get("code"), oauth2.VerifierOption(f.Verifier))
	if err != nil {
		fail("Sign-in failed.", err)
		return
	}
	raw, _ := tok.Extra("id_token").(string)
	idt, err := verifier.Verify(ctx, raw)
	if err != nil {
		fail("Sign-in failed.", err)
		return
	}
	if subtle.ConstantTimeCompare([]byte(idt.Nonce), []byte(f.Nonce)) != 1 {
		fail("Sign-in failed.", errors.New("nonce mismatch"))
		return
	}
	var claims map[string]any
	if err := idt.Claims(&claims); err != nil {
		fail("Sign-in failed.", err)
		return
	}
	sess, ok := o.sessionFromClaims(claims)
	if !ok {
		fail(fmt.Sprintf("%s is not in the %s or %s group.", sess.User, o.cfg.UserGroup, o.cfg.AdminGroup), nil)
		return
	}
	log.Printf("login: %s (admin=%v)", sess.User, sess.Admin)
	s.auth.setSession(w, sess)
	http.Redirect(w, r, safeNext(f.Next), http.StatusSeeOther)
}

// sessionFromClaims maps ID-token claims to a session; ok is false when the
// person is in neither group.
func (o *oidcAuth) sessionFromClaims(c map[string]any) (Session, bool) {
	str := func(k string) string { v, _ := c[k].(string); return v }
	s := Session{User: str("preferred_username"), Name: str("name"), Via: "oidc"}
	if s.User == "" {
		s.User = str("sub")
	}
	if s.Name == "" {
		s.Name = s.User
	}
	var groups []string
	if list, ok := c[o.cfg.GroupsClaim].([]any); ok {
		for _, g := range list {
			if gs, ok := g.(string); ok {
				// Keycloak sends "/energon-users" when "full group path" is on.
				gs = strings.TrimPrefix(gs, "/")
				groups = append(groups, gs, gs[strings.LastIndex(gs, "/")+1:])
			}
		}
	}
	s.Admin = slices.Contains(groups, o.cfg.AdminGroup)
	return s, s.Admin || slices.Contains(groups, o.cfg.UserGroup)
}

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	if s.auth.open() {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	data := map[string]any{"Title": "Log in", "Next": safeNext(r.URL.Query().Get("next"))}
	if r.URL.Query().Has("bad") {
		data["Error"] = "Wrong password"
	}
	s.render(w, r, "login", data)
}

func (s *Server) loginPost(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	if s.auth.checkPassword(r.FormValue("password")) {
		log.Printf("login: break-glass password from %s", r.RemoteAddr)
		s.auth.setSession(w, Session{User: "admin", Name: "admin (password)", Admin: true, Via: "password"})
		http.Redirect(w, r, safeNext(r.FormValue("next")), http.StatusSeeOther)
		return
	}
	time.Sleep(time.Second)
	http.Redirect(w, r, "/login?bad", http.StatusSeeOther)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	sess, _ := s.auth.session(r)
	s.auth.clearSession(w)
	if o := s.auth.oidc; o != nil && sess.Via == "oidc" {
		o.mu.Lock()
		end := o.endSession
		o.mu.Unlock()
		if end != "" {
			q := url.Values{"client_id": {o.cfg.ClientID},
				"post_logout_redirect_uri": {strings.TrimRight(o.cfg.BaseURL, "/") + "/login"}}
			http.Redirect(w, r, end+"?"+q.Encode(), http.StatusSeeOther)
			return
		}
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}
