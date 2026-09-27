package console

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SessionCookie is the console's session cookie.
const SessionCookie = "lantern_session"

// CSRFHeader must be "1" on every mutating /api request. Browsers do not
// let another origin set custom headers without a CORS preflight, which
// this server never grants.
const CSRFHeader = "X-Lantern-Console"

// sessionMACLabel separates session MACs from any other use of the key.
const sessionMACLabel = "lantern-console-session\x00"

// signSession returns "<unix expiry>.<base64url HMAC-SHA256(key, expiry)>".
// The key is the API key, so rotating it invalidates every session.
func signSession(key string, expires time.Time) string {
	exp := strconv.FormatInt(expires.Unix(), 10)
	return exp + "." + base64.RawURLEncoding.EncodeToString(sessionMAC(key, exp))
}

func sessionMAC(key, exp string) []byte {
	m := hmac.New(sha256.New, []byte(key))
	m.Write([]byte(sessionMACLabel + exp))
	return m.Sum(nil)
}

// verifySession checks a cookie value against key at now.
func verifySession(key, value string, now time.Time) bool {
	exp, sig, ok := strings.Cut(value, ".")
	if !ok || key == "" {
		return false
	}
	unix, err := strconv.ParseInt(exp, 10, 64)
	if err != nil || !now.Before(time.Unix(unix, 0)) {
		return false
	}
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil {
		return false
	}
	return hmac.Equal(got, sessionMAC(key, exp))
}

// keyMatches compares a presented key with the current one in constant time.
func keyMatches(presented, key string) bool {
	if key == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(presented), []byte(key)) == 1
}

// rateLimiter allows at most n events per window (a sliding window). The
// console has one key and listens on loopback, so one global limit on
// sign-in attempts is enough to make guessing pointless.
type rateLimiter struct {
	mu     sync.Mutex
	n      int
	window time.Duration
	events []time.Time
}

func newRateLimiter(n int, window time.Duration) *rateLimiter {
	return &rateLimiter{n: n, window: window}
}

// allow records an attempt at now and reports whether it is within the
// limit, or when to retry.
func (l *rateLimiter) allow(now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	cut := 0
	for cut < len(l.events) && !now.Before(l.events[cut].Add(l.window)) {
		cut++
	}
	l.events = l.events[cut:]
	if len(l.events) >= l.n {
		return false, l.events[0].Add(l.window).Sub(now)
	}
	l.events = append(l.events, now)
	return true, 0
}
