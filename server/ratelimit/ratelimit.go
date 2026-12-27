// Package ratelimit is control's ingress rate limiter: in-memory token buckets, counted separately by each control
// task.
//
// Who a request is charged to:
//   - With a verified credential (API key, OAuth-issued key, member-service token; one Config.Accounts recognizes) it
//     is charged to the account, and both shares must have room: one per conversation (the adapter's X-Psbx-Agent, or
//     the credential's own share when absent) and one for the whole account.
//     Dozens of AI conversations on one dev machine all leave from the same IP; counting by IP would make the whole
//     machine share one allowance and block all its sessions together.
//   - Without a credential, or with one not yet verified, it is counted by IP: sign-in and sign-up endpoints, and
//     requests with made-up tokens trying to dodge the limit, land here.
//   - Prefixed rules (sign-in endpoints, box internal endpoints) always count by IP, whatever the request carries.
//
// Behind the ALB, the client IP is the last X-Forwarded-For entry (the one the ALB appends; earlier entries the client
// set itself don't count).
// Denied requests are summarized in the log once a minute (rule, account/conversation/IP, paths, denied and allowed
// counts); see Flush.
package ratelimit

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

type Rule struct {
	Prefix    string
	PerMinute int
	Burst     int
}

// Config: IP rules are matched by prefix, first match wins; an empty Prefix is the default, used only for requests
// without a verified credential. Requests with a verified credential (Accounts recognizes the token) skip the
// default rule and are charged to the Account and Conversation shares instead.
type Config struct {
	IP           []Rule
	Account      Rule
	Conversation Rule
	// Accounts returns the account a recently verified token belongs to; nil means everything counts by IP.
	Accounts func(token string) (account string, ok bool)
	// AgentHeader is the header the adapter uses for the conversation id (X-Psbx-Agent).
	AgentHeader string
	Logf        func(format string, args ...any)
}

type bucket struct {
	tokens float64
	last   time.Time
}

// tally is one bucket's count for this minute: allowed, denied, which paths were denied, and the last source IP.
type tally struct {
	scope   string
	allowed int
	denied  int
	paths   map[string]int
	ip      string
}

type Limiter struct {
	cfg       Config
	now       func() time.Time
	mu        sync.Mutex
	buckets   map[string]*bucket
	lastSweep time.Time
	window    time.Time
	tallies   map[string]*tally
}

func New(cfg Config) *Limiter {
	if cfg.Logf == nil {
		cfg.Logf = log.Printf
	}
	return &Limiter{cfg: cfg, now: time.Now, buckets: map[string]*bucket{}, tallies: map[string]*tally{}}
}

// Request is what the limiter looks at; Route is gin's route template (/v1/boxes/:id/sync), used only for logging.
type Request struct {
	IP, Path, Route, Token, Agent string
}

func (l *Limiter) prefixRule(path string) (Rule, bool) {
	for _, r := range l.cfg.IP {
		if r.Prefix != "" && strings.HasPrefix(path, r.Prefix) {
			return r, true
		}
	}
	return Rule{}, false
}

func (l *Limiter) defaultRule() (Rule, bool) {
	for _, r := range l.cfg.IP {
		if r.Prefix == "" {
			return r, true
		}
	}
	return Rule{}, false
}

// Allow charges every share this request owes; if any share has no room, the request is denied (and no share is
// charged).
func (l *Limiter) Allow(req Request) bool {
	// Accounts has its own lock, so ask it before taking l.mu.
	account, verified := "", false
	if req.Token != "" && l.cfg.Accounts != nil {
		account, verified = l.cfg.Accounts(req.Token)
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sweepLocked(now)
	l.rollLocked(now)
	if r, ok := l.prefixRule(req.Path); ok {
		return l.takeLocked(now, req, []charge{{"ip " + r.Prefix, r.Prefix + "|ip:" + req.IP, r}})
	}
	if verified {
		conv := req.Agent
		if conv == "" {
			conv = "key:" + tokenTag(req.Token)
		} else {
			conv = "agent:" + conv
		}
		return l.takeLocked(now, req, []charge{
			{"account", "account:" + account, l.cfg.Account},
			{"conversation", "account:" + account + "|" + conv, l.cfg.Conversation},
		})
	}
	if r, ok := l.defaultRule(); ok {
		return l.takeLocked(now, req, []charge{{"ip", "|ip:" + req.IP, r}})
	}
	return true
}

// AllowKey is for callers that limit by their own key (e.g. one share per account for /v1/ai/complete): rules are
// picked as for IPs, with key in place of the IP.
func (l *Limiter) AllowKey(key, path string) bool {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sweepLocked(now)
	l.rollLocked(now)
	req := Request{IP: key, Path: path}
	if r, ok := l.prefixRule(path); ok {
		return l.takeLocked(now, req, []charge{{"key " + r.Prefix, r.Prefix + "|key:" + key, r}})
	}
	if r, ok := l.defaultRule(); ok {
		return l.takeLocked(now, req, []charge{{"key", "|key:" + key, r}})
	}
	return true
}

type charge struct {
	scope string
	id    string
	rule  Rule
}

// takeLocked allows only if every share has room, then takes one from each. On denial it records only the shares
// that had no room (the ones responsible for the denial).
func (l *Limiter) takeLocked(now time.Time, req Request, charges []charge) bool {
	buckets := make([]*bucket, len(charges))
	short := make([]bool, len(charges))
	ok := true
	for i, c := range charges {
		if c.rule.PerMinute <= 0 {
			continue
		}
		b := l.buckets[c.id]
		if b == nil {
			b = &bucket{tokens: float64(c.rule.Burst), last: now}
			l.buckets[c.id] = b
		}
		b.tokens = min(b.tokens+now.Sub(b.last).Seconds()*float64(c.rule.PerMinute)/60, float64(c.rule.Burst))
		b.last = now
		buckets[i] = b
		if b.tokens < 1 {
			short[i], ok = true, false
		}
	}
	for i, c := range charges {
		if !ok && !short[i] {
			continue
		}
		t := l.tallies[c.id]
		if t == nil {
			t = &tally{scope: c.scope, paths: map[string]int{}}
			l.tallies[c.id] = t
		}
		t.ip = req.IP
		if !ok {
			t.denied++
			route := req.Route
			if route == "" {
				route = req.Path
			}
			t.paths[route]++
			continue
		}
		t.allowed++
		if buckets[i] != nil {
			buckets[i].tokens--
		}
	}
	return ok
}

func (l *Limiter) sweepLocked(now time.Time) {
	if now.Sub(l.lastSweep) <= time.Minute {
		return
	}
	for k, b := range l.buckets {
		if now.Sub(b.last) > 10*time.Minute {
			delete(l.buckets, k)
		}
	}
	l.lastSweep = now
}

// rollLocked writes out the previous minute's counts once a minute has passed.
func (l *Limiter) rollLocked(now time.Time) {
	if l.window.IsZero() {
		l.window = now
		return
	}
	if now.Sub(l.window) < time.Minute {
		return
	}
	l.flushLocked()
	l.window = now
}

// Flush writes out the denials accumulated so far. cmd/control calls it every minute so the previous minute is
// written even when no new request arrives.
func (l *Limiter) Flush() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.flushLocked()
	l.window = l.now()
}

// flushReportMax is the most lines written per minute; the rest are folded into one line.
const flushReportMax = 20

func (l *Limiter) flushLocked() {
	type row struct {
		id string
		t  *tally
	}
	var rows []row
	for id, t := range l.tallies {
		if t.denied > 0 {
			rows = append(rows, row{id, t})
		}
	}
	l.tallies = map[string]*tally{}
	if len(rows) == 0 {
		return
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].t.denied != rows[j].t.denied {
			return rows[i].t.denied > rows[j].t.denied
		}
		return rows[i].id < rows[j].id
	})
	for i, r := range rows {
		if i == flushReportMax {
			l.cfg.Logf("[ratelimit] %d more shares also had denied requests (only the top %d are listed)", len(rows)-flushReportMax, flushReportMax)
			break
		}
		l.cfg.Logf("[ratelimit] denied %d, allowed %d scope=%s key=%s ip=%s paths=%s",
			r.t.denied, r.t.allowed, r.t.scope, strings.TrimPrefix(r.id, "|"), r.t.ip, topPaths(r.t.paths, 5))
	}
}

func topPaths(paths map[string]int, n int) string {
	type kv struct {
		path  string
		count int
	}
	var list []kv
	for p, c := range paths {
		list = append(list, kv{p, c})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].count != list[j].count {
			return list[i].count > list[j].count
		}
		return list[i].path < list[j].path
	})
	var out []string
	for i, e := range list {
		if i == n {
			out = append(out, fmt.Sprintf("…+%d", len(list)-n))
			break
		}
		out = append(out, fmt.Sprintf("%s:%d", e.path, e.count))
	}
	return strings.Join(out, ",")
}

// tokenTag is the credential tag used in logs and bucket keys (first 8 hex chars of SHA-256), never the token itself.
func tokenTag(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:4])
}

// ClientIP returns the last X-Forwarded-For entry, or RemoteAddr if there is none.
func ClientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		parts := strings.Split(xff, ",")
		if ip := strings.TrimSpace(parts[len(parts)-1]); ip != "" {
			return ip
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// cleanAgent follows the same rule as boxes.CleanAgentID: letters, digits, - and _, at most 64 chars. Anything else
// counts as absent (charged to the credential's share).
func cleanAgent(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || len(v) > 64 {
		return ""
	}
	for _, r := range v {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return ""
		}
	}
	return v
}

// bearer reads the header the same way as boxes.BearerToken (this package doesn't depend on boxes).
func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "Bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

func (l *Limiter) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		req := Request{IP: ClientIP(c.Request), Path: c.Request.URL.Path, Route: c.FullPath(), Token: bearer(c.Request)}
		if l.cfg.AgentHeader != "" {
			req.Agent = cleanAgent(c.GetHeader(l.cfg.AgentHeader))
		}
		if !l.Allow(req) {
			c.Header("Retry-After", "1")
			c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "rate_limited"})
			return
		}
		c.Next()
	}
}
