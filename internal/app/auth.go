package app

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"sync"
	"time"
)

// Role of an authenticated session.
type Role string

const (
	RoleUser  Role = "user"
	RoleAdmin Role = "admin"
)

func randomToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand never fails on supported platforms
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// Authenticator checks passwords in constant time.
type Authenticator struct {
	user, admin [32]byte
}

func NewAuthenticator(userPw, adminPw string) *Authenticator {
	return &Authenticator{user: sha256.Sum256([]byte(userPw)), admin: sha256.Sum256([]byte(adminPw))}
}

// Check returns the role matching the password, or "".
func (a *Authenticator) Check(pw string) Role {
	h := sha256.Sum256([]byte(pw))
	isUser := subtle.ConstantTimeCompare(h[:], a.user[:])
	isAdmin := subtle.ConstantTimeCompare(h[:], a.admin[:])
	switch {
	case isAdmin == 1:
		return RoleAdmin
	case isUser == 1:
		return RoleUser
	}
	return ""
}

// Session is server-side session state.
type Session struct {
	ID       string // public, non-secret identifier (job ownership)
	Role     Role
	CSRF     string
	Created  time.Time
	LastSeen time.Time
}

// Sessions is an in-memory session store keyed by SHA-256 of the cookie token.
type Sessions struct {
	mu   sync.Mutex
	m    map[[32]byte]*Session
	ttl  time.Duration
	idle time.Duration
	max  int
	// onExpire is called (outside the lock) with expired session IDs.
	onExpire func(id string)
}

func NewSessions(ttl, idle time.Duration, onExpire func(string)) *Sessions {
	return &Sessions{m: map[[32]byte]*Session{}, ttl: ttl, idle: idle, max: 1000, onExpire: onExpire}
}

// Create returns a new cookie token and its session.
func (s *Sessions) Create(role Role) (string, *Session) {
	tok := randomToken()
	now := time.Now()
	sess := &Session{ID: randomToken()[:16], Role: role, CSRF: randomToken(), Created: now, LastSeen: now}
	var evicted []string
	s.mu.Lock()
	if len(s.m) >= s.max {
		// evict the oldest session
		var oldK [32]byte
		var old *Session
		for k, v := range s.m {
			if old == nil || v.LastSeen.Before(old.LastSeen) {
				oldK, old = k, v
			}
		}
		delete(s.m, oldK)
		evicted = append(evicted, old.ID)
	}
	s.m[sha256.Sum256([]byte(tok))] = sess
	s.mu.Unlock()
	for _, id := range evicted {
		s.onExpire(id)
	}
	return tok, sess
}

// Get returns a valid session for the token and refreshes its idle timer.
func (s *Sessions) Get(tok string) *Session {
	if tok == "" || len(tok) > 100 {
		return nil
	}
	k := sha256.Sum256([]byte(tok))
	now := time.Now()
	s.mu.Lock()
	sess, ok := s.m[k]
	if ok && (now.Sub(sess.Created) > s.ttl || now.Sub(sess.LastSeen) > s.idle) {
		delete(s.m, k)
		ok = false
		defer s.onExpire(sess.ID)
	}
	if ok {
		sess.LastSeen = now
	}
	s.mu.Unlock()
	if !ok {
		return nil
	}
	cp := *sess
	return &cp
}

// Delete removes a session.
func (s *Sessions) Delete(tok string) {
	k := sha256.Sum256([]byte(tok))
	s.mu.Lock()
	sess, ok := s.m[k]
	delete(s.m, k)
	s.mu.Unlock()
	if ok {
		s.onExpire(sess.ID)
	}
}

// Sweep drops expired sessions.
func (s *Sessions) Sweep() {
	now := time.Now()
	var ids []string
	s.mu.Lock()
	for k, v := range s.m {
		if now.Sub(v.Created) > s.ttl || now.Sub(v.LastSeen) > s.idle {
			delete(s.m, k)
			ids = append(ids, v.ID)
		}
	}
	s.mu.Unlock()
	for _, id := range ids {
		s.onExpire(id)
	}
}

// LoginLimiter throttles failed logins per client IP and globally.
type LoginLimiter struct {
	mu        sync.Mutex
	perIP     map[string]*ipState
	window    time.Time
	globalCnt int
}

type ipState struct {
	fails   int
	blocked time.Time
	last    time.Time
}

const (
	freeAttempts    = 5
	maxBlock        = 15 * time.Minute
	globalPerMinute = 60
)

func NewLoginLimiter() *LoginLimiter { return &LoginLimiter{perIP: map[string]*ipState{}} }

// Allowed reports whether ip may attempt a login now, and if not, for how long it must wait.
func (l *LoginLimiter) Allowed(ip string) (bool, time.Duration) {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.window) > time.Minute {
		l.window, l.globalCnt = now, 0
	}
	if l.globalCnt >= globalPerMinute {
		return false, time.Minute - now.Sub(l.window)
	}
	if st, ok := l.perIP[ip]; ok && now.Before(st.blocked) {
		return false, st.blocked.Sub(now)
	}
	return true, 0
}

// Fail records a failed attempt.
func (l *LoginLimiter) Fail(ip string) {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.globalCnt++
	st, ok := l.perIP[ip]
	if !ok {
		if len(l.perIP) > 10000 {
			l.sweepLocked(now)
		}
		st = &ipState{}
		l.perIP[ip] = st
	}
	if now.Sub(st.last) > time.Hour {
		st.fails = 0
	}
	st.fails++
	st.last = now
	if st.fails >= freeAttempts {
		d := time.Duration(1<<min(st.fails-freeAttempts, 10)) * 30 * time.Second
		st.blocked = now.Add(min(d, maxBlock))
	}
}

// Success clears the failure count of ip.
func (l *LoginLimiter) Success(ip string) {
	l.mu.Lock()
	delete(l.perIP, ip)
	l.mu.Unlock()
}

func (l *LoginLimiter) Sweep() {
	l.mu.Lock()
	l.sweepLocked(time.Now())
	l.mu.Unlock()
}

func (l *LoginLimiter) sweepLocked(now time.Time) {
	for k, v := range l.perIP {
		if now.Sub(v.last) > time.Hour && now.After(v.blocked) {
			delete(l.perIP, k)
		}
	}
}
