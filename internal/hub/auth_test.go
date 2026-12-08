package hub

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSessionFromClaims(t *testing.T) {
	o := &oidcAuth{cfg: OIDCConfig{UserGroup: "energon-users", AdminGroup: "energon-admins", GroupsClaim: "groups"}}
	cases := []struct {
		groups      []any
		ok, isAdmin bool
	}{
		{[]any{"energon-users"}, true, false},
		{[]any{"/energon-admins"}, true, true},        // Keycloak full path
		{[]any{"/family/energon-users"}, true, false}, // nested group
		{[]any{"labadmins", "/other"}, false, false},  // not in either group
		{nil, false, false},
	}
	for _, c := range cases {
		s, ok := o.sessionFromClaims(map[string]any{"preferred_username": "alice", "name": "Alice", "groups": c.groups})
		if ok != c.ok || s.Admin != c.isAdmin || s.User != "alice" || s.Via != "oidc" {
			t.Errorf("groups %v: ok=%v admin=%v user=%q; want ok=%v admin=%v", c.groups, ok, s.Admin, s.User, c.ok, c.isAdmin)
		}
	}
}

func TestSessionCookieTamper(t *testing.T) {
	a := newUIAuth("pw", nil)
	rec := httptest.NewRecorder()
	a.setSession(rec, Session{User: "bob", Name: "Bob", Via: "password"})
	c := rec.Result().Cookies()[0]
	req := func(v string) *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		r.AddCookie(&http.Cookie{Name: cookieName, Value: v})
		return r
	}
	if s, ok := a.session(req(c.Value)); !ok || s.User != "bob" || s.Admin {
		t.Fatalf("valid cookie: %+v %v", s, ok)
	}
	// Flip the payload to claim admin, keep the old signature.
	payload, sig, _ := strings.Cut(c.Value, ".")
	forged := a.seal("session", Session{User: "bob", Admin: true, Exp: 1 << 40})
	fp, _, _ := strings.Cut(forged, ".")
	if _, ok := a.session(req(fp + "." + sig)); ok {
		t.Fatal("forged payload accepted")
	}
	if _, ok := a.session(req(payload + ".00")); ok {
		t.Fatal("bad signature accepted")
	}
	// A flow cookie must not work as a session (purpose separation).
	if _, ok := a.session(req(a.seal("flow", Session{User: "x", Exp: 1 << 40}))); ok {
		t.Fatal("cookie sealed for another purpose accepted")
	}
	if _, ok := newUIAuth("pw", nil).session(req(c.Value)); ok {
		t.Fatal("cookie from another secret accepted")
	}
}

func TestSafeNext(t *testing.T) {
	for in, want := range map[string]string{"/jobs/3": "/jobs/3", "": "/", "//evil.example": "/", "https://evil.example": "/", `/\evil`: "/"} {
		if got := safeNext(in); got != want {
			t.Errorf("safeNext(%q) = %q; want %q", in, got, want)
		}
	}
}

func TestCanManage(t *testing.T) {
	j := Job{Owner: "alice"}
	if !canManage(Session{User: "alice"}, j) || canManage(Session{User: "bob"}, j) || !canManage(Session{User: "bob", Admin: true}, j) {
		t.Fatal("ownership rules wrong")
	}
	if canManage(Session{User: ""}, Job{Owner: ""}) {
		t.Fatal("empty user matched empty owner")
	}
}
