package hub

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const cookieName = "energon_session"

// uiAuth is a single shared password with an HMAC-signed session cookie.
// Set ENERGON_SECRET to keep sessions across hub restarts.
type uiAuth struct {
	password string
	secret   []byte
}

func newUIAuth(password string) *uiAuth {
	a := &uiAuth{password: password}
	if s := os.Getenv("ENERGON_SECRET"); s != "" {
		a.secret = []byte(s)
	} else {
		a.secret = make([]byte, 32)
		_, _ = rand.Read(a.secret)
	}
	return a
}

func (a *uiAuth) sign(exp int64) string {
	m := hmac.New(sha256.New, a.secret)
	m.Write([]byte("energon-ui:" + strconv.FormatInt(exp, 10)))
	return strconv.FormatInt(exp, 10) + "." + hex.EncodeToString(m.Sum(nil))
}

func (a *uiAuth) ok(r *http.Request) bool {
	if a.password == "" {
		return true
	}
	c, err := r.Cookie(cookieName)
	if err != nil {
		return false
	}
	expS, _, found := strings.Cut(c.Value, ".")
	exp, err := strconv.ParseInt(expS, 10, 64)
	if !found || err != nil || time.Now().Unix() > exp {
		return false
	}
	return hmac.Equal([]byte(c.Value), []byte(a.sign(exp)))
}

func (a *uiAuth) setCookie(w http.ResponseWriter, r *http.Request) {
	exp := time.Now().Add(30 * 24 * time.Hour).Unix()
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: a.sign(exp), Path: "/", HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
		Expires: time.Unix(exp, 0),
	})
}
