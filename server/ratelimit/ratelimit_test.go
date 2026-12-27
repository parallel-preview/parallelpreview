package ratelimit

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// prodLike is cmd/control's rules: sign-in and box internal endpoints by IP, verified credentials by account and
// conversation, everything else by IP.
func prodLike(accounts map[string]string, logs *[]string) Config {
	cfg := Config{
		IP: []Rule{
			{Prefix: "/v1/auth/", PerMinute: 30, Burst: 10},
			{Prefix: "/v1/internal/boxes/", PerMinute: 12000, Burst: 2000},
			{PerMinute: 600, Burst: 200},
		},
		Account:      Rule{PerMinute: 6000, Burst: 2000},
		Conversation: Rule{PerMinute: 600, Burst: 200},
		Accounts: func(token string) (string, bool) {
			a, ok := accounts[token]
			return a, ok
		},
		AgentHeader: "X-Psbx-Agent",
	}
	if logs != nil {
		cfg.Logf = func(format string, args ...any) { *logs = append(*logs, fmt.Sprintf(format, args...)) }
	}
	return cfg
}

func clock(l *Limiter) *time.Time {
	now := time.Unix(1_700_000_000, 0)
	l.now = func() time.Time { return now }
	return &now
}

func TestAllowBurstThenRefill(t *testing.T) {
	l := New(Config{IP: []Rule{{Prefix: "/v1/auth", PerMinute: 60, Burst: 2}, {PerMinute: 600, Burst: 3}}})
	now := clock(l)
	auth := Request{IP: "1.1.1.1", Path: "/v1/auth/github"}
	for i := 0; i < 2; i++ {
		if !l.Allow(auth) {
			t.Fatalf("auth call %d should pass", i)
		}
	}
	if l.Allow(auth) {
		t.Fatal("third auth call within the same second should be limited")
	}
	if !l.Allow(Request{IP: "1.1.1.1", Path: "/v1/boxes"}) {
		t.Fatal("other prefix has its own bucket")
	}
	if !l.Allow(Request{IP: "2.2.2.2", Path: "/v1/auth/github"}) {
		t.Fatal("another ip has its own bucket")
	}
	*now = now.Add(time.Second)
	if !l.Allow(auth) {
		t.Fatal("one token should have refilled after a second at 60/min")
	}
}

// One machine (one IP) running forty AI conversations, 1,200 requests a minute in total, all with the same API key.
// Counting by IP (600/min per IP) would deny more than half; charging verified credentials to the account and
// conversation denies none.
func TestOneMachineManyConversationsIsNotLimitedByIP(t *testing.T) {
	l := New(prodLike(map[string]string{"psbx_key": "tenant-a"}, nil))
	now := clock(l)
	denied := 0
	for tick := 0; tick < 10*60*20; tick++ { // ten minutes, one request every 50ms = 1,200 a minute
		agent := fmt.Sprintf("agent-%02d", tick%40)
		if !l.Allow(Request{IP: "198.51.100.45", Path: "/v1/boxes/b1/sync", Token: "psbx_key", Agent: agent}) {
			denied++
		}
		*now = now.Add(50 * time.Millisecond)
	}
	if denied != 0 {
		t.Fatalf("one account, forty conversations, 1,200/min in total: denied %d times", denied)
	}

	// The same volume with an unverified (or missing) token counts by IP, and 600/min holds.
	l = New(prodLike(nil, nil))
	now = clock(l)
	allowed := 0
	for tick := 0; tick < 10*60*20; tick++ {
		if l.Allow(Request{IP: "198.51.100.45", Path: "/v1/boxes/b1/sync", Token: fmt.Sprintf("psbx_guess%d", tick), Agent: "a"}) {
			allowed++
		}
		*now = now.Add(50 * time.Millisecond)
	}
	if max := 200 + 600*10; allowed > max {
		t.Fatalf("unverified tokens should count by IP: at most %d in ten minutes, allowed %d", max, allowed)
	}
}

func TestConversationAndAccountLimits(t *testing.T) {
	l := New(prodLike(map[string]string{"psbx_key": "tenant-a", "psbx_other": "tenant-b"}, nil))
	now := clock(l)
	call := func(token, agent string) bool {
		return l.Allow(Request{IP: "203.0.113.9", Path: "/mcp", Token: token, Agent: agent})
	}
	// A conversation bursting past 200 is denied, while other conversations of the same account and other accounts
	// still pass.
	for i := 0; i < 200; i++ {
		if !call("psbx_key", "busy") {
			t.Fatalf("conversation call %d is within the allowance", i+1)
		}
	}
	if call("psbx_key", "busy") {
		t.Fatal("a conversation past its burst limit should be denied")
	}
	if !call("psbx_key", "quiet") || !call("psbx_other", "busy") {
		t.Fatal("other conversations and other accounts have their own allowance")
	}
	// Requests without a conversation id (app, scripts) share the credential's own allowance.
	for i := 0; i < 200; i++ {
		call("psbx_key", "")
	}
	if call("psbx_key", "") {
		t.Fatal("requests without a conversation id should share the credential's allowance")
	}
	if !call("psbx_key", "quiet") {
		t.Fatal("requests with a conversation id should not be affected by the ones without")
	}

	// Account total: switching conversation ids doesn't get past 6,000 a minute (burst at most 2,000).
	l = New(prodLike(map[string]string{"psbx_key": "tenant-a"}, nil))
	now = clock(l)
	allowed := 0
	for i := 0; i < 5*60*200; i++ { // five minutes, 12,000 a minute, a new conversation id each time
		if call("psbx_key", fmt.Sprintf("a%d", i)) {
			allowed++
		}
		*now = now.Add(5 * time.Millisecond)
	}
	if max := 2000 + 6000*5; allowed > max || allowed < 6000*5 {
		t.Fatalf("account total over five minutes should allow %d to %d, allowed %d", 6000*5, max, allowed)
	}
}

func TestPrefixRulesStayPerIPEvenWithAVerifiedToken(t *testing.T) {
	l := New(prodLike(map[string]string{"psbx_key": "tenant-a"}, nil))
	clock(l)
	for i := 0; i < 10; i++ {
		l.Allow(Request{IP: "203.0.113.9", Path: "/v1/auth/apple/callback", Token: "psbx_key", Agent: fmt.Sprintf("a%d", i)})
	}
	if l.Allow(Request{IP: "203.0.113.9", Path: "/v1/auth/apple/callback", Token: "psbx_key", Agent: "fresh"}) {
		t.Fatal("sign-in endpoints should count by IP whatever the request carries")
	}
	if !l.Allow(Request{IP: "203.0.113.9", Path: "/v1/boxes", Token: "psbx_key", Agent: "fresh"}) {
		t.Fatal("other requests from the same IP should not be affected by the sign-in endpoints")
	}
}

func TestClientIPUsesLastForwardedHop(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "10.0.0.5:4444"
	if got := ClientIP(r); got != "10.0.0.5" {
		t.Fatalf("remote addr: %s", got)
	}
	r.Header.Set("X-Forwarded-For", "6.6.6.6, 203.0.113.9")
	if got := ClientIP(r); got != "203.0.113.9" {
		t.Fatalf("xff last hop: %s", got)
	}
}

func TestMiddlewareReturns429(t *testing.T) {
	gin.SetMode(gin.TestMode)
	l := New(Config{IP: []Rule{{PerMinute: 60, Burst: 1}}})
	r := gin.New()
	r.Use(l.Middleware())
	r.GET("/x", func(c *gin.Context) { c.Status(http.StatusOK) })
	for i, want := range []int{200, 429} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		req.Header.Set("X-Forwarded-For", "203.0.113.9")
		r.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("call %d: got %d want %d", i, w.Code, want)
		}
	}
}

// Middleware reads Bearer and X-Psbx-Agent: same IP and same verified key, but each conversation has its own share.
// A minute with denials writes one log line with the rule, account, conversation, IP and route template, never the
// token itself.
func TestMiddlewareCountsPerConversationAndLogsDenials(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var logs []string
	cfg := prodLike(map[string]string{"psbx_secret_key": "tenant-a"}, &logs)
	cfg.Conversation = Rule{PerMinute: 60, Burst: 2}
	l := New(cfg)
	now := clock(l)
	r := gin.New()
	r.Use(l.Middleware())
	r.POST("/v1/boxes/:id/sync", func(c *gin.Context) { c.Status(http.StatusOK) })
	call := func(agent string) int {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/boxes/b1/sync", nil)
		req.Header.Set("X-Forwarded-For", "198.51.100.45")
		req.Header.Set("Authorization", "Bearer psbx_secret_key")
		req.Header.Set("X-Psbx-Agent", agent)
		r.ServeHTTP(w, req)
		return w.Code
	}
	for i, want := range []int{200, 200, 429, 429} {
		if got := call("conv-1"); got != want {
			t.Fatalf("conv-1 call %d: got %d want %d", i+1, got, want)
		}
	}
	if got := call("conv-2"); got != 200 {
		t.Fatalf("another conversation on the same machine: %d", got)
	}
	if len(logs) != 0 {
		t.Fatalf("nothing should be written before a minute passes: %v", logs)
	}
	*now = now.Add(61 * time.Second)
	call("conv-2")
	if len(logs) != 1 {
		t.Fatalf("one line should be written after a minute: %v", logs)
	}
	line := logs[0]
	for _, want := range []string{"denied 2, allowed 2", "scope=conversation", "key=account:tenant-a|agent:conv-1", "ip=198.51.100.45", "paths=/v1/boxes/:id/sync:2"} {
		if !strings.Contains(line, want) {
			t.Fatalf("log is missing %q: %s", want, line)
		}
	}
	if strings.Contains(line, "psbx_secret_key") {
		t.Fatalf("log must not contain the token: %s", line)
	}
	l.Flush()
	if len(logs) != 1 {
		t.Fatalf("nothing more should be written without new denials: %v", logs)
	}
}

// Each control task has its own in-memory buckets. When the ALB alternates one IP's requests between two tasks, each
// enforces the rule on its own, so together they allow at most twice the rule. The limiter protects each task's own
// load, and two tasks have twice the capacity anyway; sign-in goes through GitHub OAuth and sessions and API keys are
// high-entropy random values, so there's no guessing surface that needs a shared cross-task counter. The same holds
// for account and conversation allowances.
func TestEachTaskEnforcesTheRuleOnItsOwnShare(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	rule := Rule{PerMinute: 60, Burst: 10}
	tasks := []*Limiter{New(Config{IP: []Rule{rule}}), New(Config{IP: []Rule{rule}})}
	for _, l := range tasks {
		l.now = func() time.Time { return now }
	}
	// One request every 100ms for ten minutes (600 a minute, far over the rule), alternating between the two tasks.
	allowed := make([]int, len(tasks))
	for i := 0; i < 6000; i++ {
		if tasks[i%2].Allow(Request{IP: "203.0.113.9", Path: "/v1/boxes"}) {
			allowed[i%2]++
		}
		now = now.Add(100 * time.Millisecond)
	}
	perTask := rule.Burst + rule.PerMinute*10
	for i, n := range allowed {
		if n > perTask || n < rule.PerMinute*10 {
			t.Fatalf("task %d allowed %d, want between %d and %d (its own share follows the rule)", i+1, n, rule.PerMinute*10, perTask)
		}
	}
	if total := allowed[0] + allowed[1]; total > 2*perTask {
		t.Fatalf("two tasks together should allow at most twice one task, %d; allowed %d", 2*perTask, total)
	}
}
