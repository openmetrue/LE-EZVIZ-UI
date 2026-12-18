package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

const sessionTTL = 365 * 24 * time.Hour

func sessionValue(expiry time.Time) string {
	exp := fmt.Sprintf("%d", expiry.Unix())
	mac := hmac.New(sha256.New, []byte(cfgCopy().SessionSecret))
	mac.Write([]byte(exp))
	return exp + "." + hex.EncodeToString(mac.Sum(nil))
}

func validSession(r *http.Request) bool {
	if cfgCopy().SessionSecret == "" {
		return false // no account bound yet; nothing is authorized
	}
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	parts := strings.SplitN(c.Value, ".", 2)
	if len(parts) != 2 {
		return false
	}
	var exp int64
	if _, err := fmt.Sscanf(parts[0], "%d", &exp); err != nil || time.Now().Unix() > exp {
		return false
	}
	expected := sessionValue(time.Unix(exp, 0))
	return hmac.Equal([]byte(c.Value), []byte(expected))
}

func setSession(w http.ResponseWriter) {
	exp := time.Now().Add(sessionTTL)
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    sessionValue(exp),
		Path:     *basePath + "/",
		MaxAge:   int(sessionTTL / time.Second),
		Expires:  exp,
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	})
}

func clearSession(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: *basePath + "/", MaxAge: -1})
}

var (
	loginMu    sync.Mutex
	loginFails = map[string][]time.Time{}
)

func loginAllowed(ip string) bool {
	loginMu.Lock()
	defer loginMu.Unlock()
	cutoff := time.Now().Add(-10 * time.Minute)
	var recent []time.Time
	for _, t := range loginFails[ip] {
		if t.After(cutoff) {
			recent = append(recent, t)
		}
	}
	if len(recent) == 0 {
		delete(loginFails, ip)
	} else {
		loginFails[ip] = recent
	}
	// Distributed guessing can add many keys; drop stale IPs wholesale so
	// the map cannot grow without bound.
	if len(loginFails) > 4096 {
		for k, v := range loginFails {
			expired := true
			for _, t := range v {
				if t.After(cutoff) {
					expired = false
					break
				}
			}
			if expired {
				delete(loginFails, k)
			}
		}
	}
	return len(recent) < 5
}

func loginFailed(ip string) {
	loginMu.Lock()
	defer loginMu.Unlock()
	loginFails[ip] = append(loginFails[ip], time.Now())
}

// ezvizLoginOK authenticates the site login with the stored EZVIZ account:
// there is no separate site password. The entered pair is compared through
// SHA-256 digests (length- and content-independent compare) and is never
// logged or stored anywhere.
func ezvizLoginOK(email, password string) bool {
	c := cfgCopy()
	if !hasEzvizCreds(c) {
		return false
	}
	gotEmail := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(email))))
	wantEmail := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(c.Email))))
	gotPw := sha256.Sum256([]byte(password))
	wantPw := sha256.Sum256([]byte(c.Password))
	return hmac.Equal(gotEmail[:], wantEmail[:]) && hmac.Equal(gotPw[:], wantPw[:])
}

func clientIP(r *http.Request) string {
	if ip := r.Header.Get("X-Real-IP"); ip != "" {
		return ip
	}
	return r.RemoteAddr
}

func securityHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	// Pages use inline scripts/styles; keep everything else same-origin and
	// unframeable. media-src must allow blob: — the Live player attaches a
	// MediaSource blob to <video>. form-action 'self' blunts phishing-style
	// form redirects.
	w.Header().Set("Content-Security-Policy",
		"default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; "+
			"img-src 'self' data:; media-src 'self' blob:; connect-src 'self'; "+
			"frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
}

func auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !validSession(r) {
			http.Redirect(w, r, *basePath+"/login", http.StatusSeeOther)
			return
		}
		// Persist and slide the cookie on real page views, not API polls.
		if r.Method == http.MethodGet && !strings.HasPrefix(r.URL.Path, *basePath+"/api/") {
			setSession(w)
		}
		next(w, r)
	}
}
