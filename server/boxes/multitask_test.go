package boxes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/parallel-preview/parallelpreview/server/leader"
)

// multitask_test.go — prod runs two or more control tasks at once (each with its own connection pool, one shared database):
// a handback must close the relay connections on every task whichever task it hits, viewer counts span tasks, only one task claims a given box,
// and the host pool and reaper run only on the leader.

func dialHello(t *testing.T, url string, header http.Header) (*websocket.Conn, map[string]any) {
	t.Helper()
	conn, resp, err := websocket.DefaultDialer.Dial(url, header)
	if err != nil {
		t.Fatalf("dial %s: %v %v", url, err, resp)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	// The first message is status (takeover data is sent first, without waiting for the box's screen), then hello.
	for i := 0; ; i++ {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("hello: %v", err)
		}
		var hello map[string]any
		if err := json.Unmarshal(msg, &hello); err != nil {
			t.Fatalf("hello: %s %v", msg, err)
		}
		if i == 0 && hello["type"] == "status" {
			continue
		}
		if hello["type"] != "hello" {
			t.Fatalf("after status must come hello: %s", msg)
		}
		return conn, hello
	}
}

// readUntilClosed reads until the connection is closed and returns the text messages received and the close code; -1 if not closed within `within`.
func readUntilClosed(conn *websocket.Conn, within time.Duration) ([]string, int) {
	_ = conn.SetReadDeadline(time.Now().Add(within))
	var texts []string
	for {
		kind, msg, err := conn.ReadMessage()
		if err != nil {
			var ce *websocket.CloseError
			if errors.As(err, &ce) {
				return texts, ce.Code
			}
			return texts, -1
		}
		if kind == websocket.TextMessage {
			texts = append(texts, string(msg))
		}
	}
}

func (h *harness) boxdViewers() int {
	h.boxd.mu.Lock()
	defer h.boxd.mu.Unlock()
	return h.boxd.viewers
}

func (h *harness) boxdClaims() int {
	h.boxd.mu.Lock()
	defer h.boxd.mu.Unlock()
	return h.boxd.claims
}

// The person is connected to the screen and input through task A and the handback hits task B: A's connections must close within 3 seconds (4412), nobody is watching on the boxd side, and the AI gets the box back.
func TestRelayClosesStreamsAcrossTasks(t *testing.T) {
	a := newHarness(t)
	b := a.task()
	ctx := context.Background()
	tenant, key := seedTenant(t, a.pool, "tenant-relay", PlanPro, 4001)
	a.spare()
	box, err := a.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || box.Status != StatusReady {
		t.Fatalf("start: %+v %v", box, err)
	}
	a.boxd.mu.Lock()
	a.boxd.holdScreencast = true
	a.boxd.mu.Unlock()
	tk, err := a.svc.RequestTakeover(ctx, box, "please log in", false)
	if err != nil {
		t.Fatal(err)
	}
	tokenURL := a.svc.TakeoverURL(box, tk)
	token := tokenURL[strings.Index(tokenURL, "?t=")+3:]
	srvA, srvB := httptest.NewServer(a.rest), httptest.NewServer(b.rest)
	defer srvA.Close()
	defer srvB.Close()
	wsA, wsB := "ws"+strings.TrimPrefix(srvA.URL, "http"), "ws"+strings.TrimPrefix(srvB.URL, "http")
	bearer := http.Header{"Authorization": {"Bearer " + key}}

	screenA, hello := dialHello(t, wsA+"/v1/boxes/"+box.ID+"/screencast?t="+token, nil)
	defer screenA.Close()
	if hello["viewers"] != float64(1) {
		t.Fatalf("first person watching: viewers must be 1: %v", hello["viewers"])
	}
	inputA, _, err := websocket.DefaultDialer.Dial(wsA+"/v1/boxes/"+box.ID+"/input?t="+token, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer inputA.Close()
	// The same tenant watches the same box from task B: the viewer count must include the connection on task A.
	screenB, hello := dialHello(t, wsB+"/v1/boxes/"+box.ID+"/screencast", bearer)
	defer screenB.Close()
	if hello["viewers"] != float64(2) {
		t.Fatalf("one connection on each task: viewers must be 2: %v", hello["viewers"])
	}
	if code, body := b.call(b.rest, "GET", "/v1/takeovers", key, nil, nil); code != 200 || !strings.Contains(body, `"viewers":2`) {
		t.Fatalf("task B's takeover list must also count 2 watching: %d %s", code, body)
	}
	var ue *UserError
	if _, err := a.svc.Exec(ctx, box, ExecRequest{Cmd: "true"}); !errors.As(err, &ue) || ue.Status != 423 {
		t.Fatalf("while someone watches the screen the AI must get 423: %v", err)
	}

	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	go a.relay.Run(runCtx)
	go b.relay.Run(runCtx)
	// The agent's sandbox_takeover waits on task B: when it wakes, the relayed screen connections must already be closed so its first operation does not get 423.
	woke := make(chan int, 1)
	go func() {
		if _, err := b.svc.WaitTakeover(ctx, tk.ID, nil); err != nil {
			t.Errorf("wait: %v", err)
		}
		n, err := b.store.CountViewers(ctx, []string{box.ID}, viewerFresh)
		if err != nil {
			t.Error(err)
		}
		woke <- n[box.ID]
	}()

	returnedAt := time.Now()
	if code, body := b.call(b.rest, "POST", "/v1/takeovers/"+tk.ID+"/return", token, []byte(`{"note":"done"}`), nil); code != 200 {
		t.Fatalf("return on task B: %d %s", code, body)
	}
	texts, code := readUntilClosed(screenA, 3*time.Second)
	if code != closeReturned || !strings.Contains(strings.Join(texts, "\n"), `"type":"takeover_returned"`) {
		t.Fatalf("task A's screen must get takeover_returned and close with 4412: code=%d %v", code, texts)
	}
	if elapsed := time.Since(returnedAt); elapsed > 3*time.Second {
		t.Fatalf("closed %s after the handback, must be within 3 seconds", elapsed)
	}
	if _, code := readUntilClosed(inputA, 3*time.Second); code != closeReturned {
		t.Fatalf("task A's input connection must also close with 4412, so keyboard and mouse can no longer reach the box after the handback: %d", code)
	}
	if _, code := readUntilClosed(screenB, 3*time.Second); code != closeReturned {
		t.Fatalf("other screens connected before the handback must close too: %d", code)
	}
	select {
	case n := <-woke:
		if n != 0 {
			t.Fatalf("when the agent woke, %d screen connections were still open", n)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("sandbox_takeover did not wake after the handback")
	}

	// Once the relay disconnects nobody is watching on the boxd side, and the AI gets the box back.
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, err := a.svc.Exec(ctx, box, ExecRequest{Cmd: "true"})
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after the handback the AI still cannot get the box back: %v (boxd viewers=%d)", err, a.boxdViewers())
		}
		time.Sleep(50 * time.Millisecond)
	}
	var rows int
	for deadline = time.Now().Add(3 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if err := a.pool.QueryRow(`SELECT count(*) FROM relay_viewers`).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		if rows == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after the connections close relay_viewers must be empty, %d rows left", rows)
		}
	}

	// A screen connected after the handback is not part of that takeover; Sweep must not close it.
	later, _ := dialHello(t, wsB+"/v1/boxes/"+box.ID+"/screencast", bearer)
	if _, code := readUntilClosed(later, 2500*time.Millisecond); code != -1 {
		t.Fatalf("a screen connected after the handback must not be closed: %d", code)
	}
	later.Close()
}

// Screen connection rows a killed task had no chance to delete: they do not count as watching, and a live task cleans them up after a while.
func TestRelaySweepDropsViewersOfDeadTasks(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-stale", PlanPro, 4003)
	h.spare()
	box, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO relay_viewers (id, box_id, seen_at) VALUES ('gone', $1, now() - interval '2 minutes')`,
		`INSERT INTO relay_viewers (id, box_id, seen_at) VALUES ('quiet', $1, now() - interval '10 seconds')`,
		`INSERT INTO relay_viewers (id, box_id) VALUES ('live', $1)`,
	} {
		if _, err := h.pool.Exec(q, box.ID); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := h.store.CountViewers(ctx, []string{box.ID}, viewerFresh); err != nil || n[box.ID] != 1 {
		t.Fatalf("only the row still being renewed counts as watching: %v %v", n, err)
	}
	if err := h.relay.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	var left []string
	rows, err := h.pool.Query(`SELECT id FROM relay_viewers ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		_ = rows.Scan(&id)
		left = append(left, id)
	}
	if strings.Join(left, ",") != "live,quiet" {
		t.Fatalf("rows not renewed for over a minute must be deleted: %v", left)
	}
}

// While sandbox_start on task A claims a spare, task B's reaper (or a boxd check-in, or a heartbeat asking for a re-claim) also tries to finish claiming the same box:
// B sees A holding the claim and backs off; it must not call boxd /claim a second time (the real boxd answers 409, and B would then reclaim a perfectly good box).
func TestClaimIsExclusiveAcrossTasks(t *testing.T) {
	a := newHarness(t)
	b := a.task()
	ctx := context.Background()
	tenant, _ := seedTenant(t, a.pool, "tenant-claim", PlanPro, 4002)
	spare := a.spare()
	gate := make(chan struct{})
	a.boxd.mu.Lock()
	a.boxd.claimGate = gate
	a.boxd.mu.Unlock()
	type result struct {
		box *Box
		err error
	}
	started := make(chan result, 1)
	go func() {
		bx, err := a.svc.Start(ctx, tenant, StartRequest{})
		started <- result{bx, err}
	}()
	for deadline := time.Now().Add(5 * time.Second); a.boxdClaims() == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("task A's claim never reached boxd")
		}
	}
	fresh, err := b.store.Get(ctx, spare.ID)
	if err != nil || fresh.Status != StatusClaimed || !fresh.Reported() || fresh.ReadyAt != nil {
		t.Fatalf("this is exactly the state the reaper re-claims: %+v %v", fresh, err)
	}
	if err := b.svc.claimOnBox(ctx, fresh); err != nil {
		t.Fatalf("another task is claiming, so back off right away: %v", err)
	}
	if n := a.boxdClaims(); n != 1 {
		t.Fatalf("task B must not call /claim again; boxd was called %d times", n)
	}
	close(gate)
	res := <-started
	if res.err != nil || res.box.Status != StatusReady || res.box.ID != spare.ID {
		t.Fatalf("task A's sandbox_start must succeed: %+v %v", res.box, res.err)
	}
	lease := func() *time.Time {
		t.Helper()
		var until *time.Time
		if err := a.pool.QueryRow(`SELECT claim_lease_until FROM boxes WHERE id = $1`, spare.ID).Scan(&until); err != nil {
			t.Fatal(err)
		}
		return until
	}
	if l := lease(); l != nil {
		t.Fatalf("the claim lease must be released after claiming: %v", l)
	}

	// The task holding the lease died without releasing it: once it expires another task can take over the claim.
	if _, err := a.pool.Exec(`UPDATE boxes SET claim_lease_until = now() - interval '1 second' WHERE id = $1`, spare.ID); err != nil {
		t.Fatal(err)
	}
	ready, _ := b.store.Get(ctx, spare.ID)
	if err := b.svc.claimOnBox(ctx, ready); err != nil || a.boxdClaims() != 2 || lease() != nil {
		t.Fatalf("an expired lease must be taken over: %v claims=%d lease=%v", err, a.boxdClaims(), lease())
	}
	// A lease that has not expired blocks other tasks.
	if _, err := a.pool.Exec(`UPDATE boxes SET claim_lease_until = now() + interval '1 minute' WHERE id = $1`, spare.ID); err != nil {
		t.Fatal(err)
	}
	if err := b.svc.claimOnBox(ctx, ready); err != nil || a.boxdClaims() != 2 {
		t.Fatalf("cannot claim before the lease expires: %v claims=%d", err, a.boxdClaims())
	}

	// Releasing a lease only releases one's own: if one's own expired and another task took it, the other task's lease must not be released.
	if _, err := a.pool.Exec(`UPDATE boxes SET claim_lease_until = NULL WHERE id = $1`, spare.ID); err != nil {
		t.Fatal(err)
	}
	mine, err := a.store.AcquireClaim(ctx, spare.ID, time.Millisecond)
	if err != nil || mine == nil {
		t.Fatalf("acquire: %v %v", mine, err)
	}
	time.Sleep(20 * time.Millisecond)
	theirs, err := b.store.AcquireClaim(ctx, spare.ID, time.Minute)
	if err != nil || theirs == nil {
		t.Fatalf("after expiry another task must be able to take it: %v %v", theirs, err)
	}
	if err := a.store.ReleaseClaim(ctx, spare.ID, *mine); err != nil {
		t.Fatal(err)
	}
	if l := lease(); l == nil || !l.Equal(*theirs) {
		t.Fatalf("an old lease must not release another task's new lease: %v want %v", l, theirs)
	}
}

// After acquiring the claim lease, reread the box. If the snapshot in hand is from a previous claim (the previous tenant's claim failed and the box went back to spare, then the next tenant claimed the same one),
// boxd /claim must not be called with the previous tenant's token and settings; if the box goes back to spare and is claimed by someone else mid-claim, it must not be marked ready even if boxd succeeded
// (the row belongs to the next tenant while boxd holds the previous tenant's token and secrets).
func TestClaimRereadsBoxUnderLease(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	first, _ := seedTenant(t, h.pool, "tenant-first", PlanPro, 4101)
	second, _ := seedTenant(t, h.pool, "tenant-second", PlanPro, 4102)
	claimSpare := func(p Principal, want string) *Box {
		t.Helper()
		b, err := h.store.ClaimSpare(ctx, ClaimParams{TenantID: p.TenantID, BoxToken: NewBoxToken(), Services: []ServiceSpec{}, SecretNames: []string{}, Toolchains: []string{}})
		if err != nil || b.ID != want {
			t.Fatalf("claim spare %s: %+v %v", want, b, err)
		}
		return b
	}
	release := func(id string) {
		t.Helper()
		if err := h.store.Release(ctx, id, h.signer.BootToken(id)); err != nil {
			t.Fatal(err)
		}
	}
	expectClaimedBy := func(id string, want *Box) {
		t.Helper()
		cur, err := h.store.Get(ctx, id)
		if err != nil || cur.Status != StatusClaimed || cur.TenantID != want.TenantID || cur.BoxToken != want.BoxToken || cur.ReadyAt != nil {
			t.Fatalf("the box must still be %s's claim and not ready yet: %+v %v", want.TenantID, cur, err)
		}
	}
	boxdClaim := func() *ClaimRequest {
		h.boxd.mu.Lock()
		defer h.boxd.mu.Unlock()
		return h.boxd.claim
	}

	spare := h.spare()
	stale := claimSpare(first, spare.ID)
	release(spare.ID)
	current := claimSpare(second, spare.ID)
	if err := h.svc.claimOnBox(ctx, stale); !errors.Is(err, errClaimSuperseded) {
		t.Fatalf("the box was claimed by someone else by the time the lease was acquired; the old snapshot must back off: %v", err)
	}
	if n := h.boxdClaims(); n != 0 {
		t.Fatalf("/claim must not be called with the previous tenant's settings; boxd was called %d times: %+v", n, boxdClaim())
	}
	expectClaimedBy(spare.ID, current)
	var until *time.Time
	if err := h.pool.QueryRow(`SELECT claim_lease_until FROM boxes WHERE id = $1`, spare.ID).Scan(&until); err != nil || until != nil {
		t.Fatalf("backing off must also release the lease: %v %v", until, err)
	}
	// The snapshot is the current claim: claim as usual, and boxd receives this tenant's settings.
	if err := h.svc.claimOnBox(ctx, current); err != nil {
		t.Fatal(err)
	}
	if got := boxdClaim(); got == nil || got.TenantID != second.TenantID || got.BoxToken != current.BoxToken {
		t.Fatalf("boxd must receive the current claim: %+v", got)
	}
	if cur, _ := h.store.Get(ctx, spare.ID); cur.Status != StatusReady {
		t.Fatalf("a successful claim must mark it ready: %s", cur.Status)
	}

	// While the claim is still running inside boxd, this box goes back to spare and the next tenant claims it.
	other := h.spare()
	gate := make(chan struct{})
	h.boxd.mu.Lock()
	h.boxd.claimGate = gate
	h.boxd.mu.Unlock()
	inFlight := claimSpare(first, other.ID)
	done := make(chan error, 1)
	go func() { done <- h.svc.claimOnBox(ctx, inFlight) }()
	for deadline := time.Now().Add(5 * time.Second); h.boxdClaims() < 2; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the claim never reached boxd")
		}
	}
	release(other.ID)
	next := claimSpare(second, other.ID)
	close(gate)
	if err := <-done; !errors.Is(err, errClaimSuperseded) {
		t.Fatalf("the box changed hands mid-claim, so it must not be marked ready: %v", err)
	}
	expectClaimedBy(other.ID, next)
}

// When a re-claim (ClaimReported) fails and the box must be reclaimed, only that claim's box is reclaimed: while boxd is still processing this claim, the box goes back to spare and the next tenant claims the same one;
// when boxd then answers 4xx, the box the next tenant just claimed must not be reclaimed (reclaiming is conditioned on the box_token used for the claim).
func TestClaimFailureKeepsNextTenantsBox(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	first, _ := seedTenant(t, h.pool, "tenant-claim-first", PlanPro, 4201)
	second, _ := seedTenant(t, h.pool, "tenant-claim-second", PlanPro, 4202)
	spare := h.spare()
	claimFor := func(p Principal) *Box {
		t.Helper()
		b, err := h.store.ClaimSpare(ctx, ClaimParams{TenantID: p.TenantID, BoxToken: NewBoxToken(), Services: []ServiceSpec{}, SecretNames: []string{}, Toolchains: []string{}})
		if err != nil || b.ID != spare.ID {
			t.Fatalf("claim spare for %s: %+v %v", p.TenantID, b, err)
		}
		return b
	}
	stale := claimFor(first)
	var next *Box
	h.boxd.mu.Lock()
	h.boxd.rejectAll = true
	h.boxd.onClaim = func() {
		if err := h.store.Release(ctx, spare.ID, h.signer.BootToken(spare.ID)); err != nil {
			t.Error(err)
		}
		next = claimFor(second)
	}
	h.boxd.mu.Unlock()
	h.svc.claimReported(ctx, stale)
	h.boxd.mu.Lock()
	h.boxd.rejectAll, h.boxd.onClaim = false, nil
	h.boxd.mu.Unlock()
	if next == nil {
		t.Fatal("the box did not change hands mid-claim")
	}
	cur, _ := h.store.Get(ctx, spare.ID)
	if cur.Status != StatusClaimed || cur.TenantID != second.TenantID || cur.BoxToken != next.BoxToken || contains(h.ec2.terminated, spare.InstanceID) {
		t.Fatalf("a failed earlier claim must not reclaim the box the next tenant claimed: %s tenant=%s %q terminated=%v", cur.Status, cur.TenantID, cur.StatusReason, h.ec2.terminated)
	}

	// If the box is still this claim's (token unchanged), a failed claim reclaims it as usual
	h.boxd.mu.Lock()
	h.boxd.rejectAll = true
	h.boxd.mu.Unlock()
	h.svc.claimReported(ctx, cur)
	if gone, _ := h.store.Get(ctx, spare.ID); gone.Status != StatusTerminated || !strings.Contains(gone.StatusReason, "claim failed") || !contains(h.ec2.terminated, spare.InstanceID) {
		t.Fatalf("a box whose claim failed must be reclaimed: %s %q terminated=%v", gone.Status, gone.StatusReason, h.ec2.terminated)
	}
}

// One task's Sweep stalls for over a minute and its still-connected screen rows are deleted as expired by another task: once that task's Sweep recovers it must restore the rows,
// otherwise the viewer count is too low and on handback the agent is woken while the screen is still connected, so its first operation gets 423. Once the connection closes the rows must not come back.
func TestRelaySweepRestoresViewerDeletedAsStale(t *testing.T) {
	a := newHarness(t)
	b := a.task()
	ctx := context.Background()
	tenant, key := seedTenant(t, a.pool, "tenant-restore", PlanPro, 4004)
	a.spare()
	box, err := a.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || box.Status != StatusReady {
		t.Fatalf("start: %+v %v", box, err)
	}
	a.boxd.mu.Lock()
	a.boxd.holdScreencast = true
	a.boxd.mu.Unlock()
	srv := httptest.NewServer(a.rest)
	defer srv.Close()
	screen, _ := dialHello(t, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/boxes/"+box.ID+"/screencast", http.Header{"Authorization": {"Bearer " + key}})
	defer screen.Close()
	streams := func() int {
		a.relay.mu.Lock()
		defer a.relay.mu.Unlock()
		return len(a.relay.streams)
	}
	rows := func() int {
		t.Helper()
		var n int
		if err := a.pool.QueryRow(`SELECT count(*) FROM relay_viewers WHERE box_id = $1`, box.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for deadline := time.Now().Add(3 * time.Second); streams() != 1; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the screen connection was not registered with task A's relay")
		}
	}

	// task A's Sweep stalls: the row's seen_at stays two minutes old, and task B's Sweep deletes it as expired.
	if _, err := a.pool.Exec(`UPDATE relay_viewers SET seen_at = now() - interval '2 minutes' WHERE box_id = $1`, box.ID); err != nil {
		t.Fatal(err)
	}
	if err := b.relay.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if n := rows(); n != 0 {
		t.Fatalf("an expired row must be deleted by another task: %d", n)
	}
	// task A's Sweep recovers: the still-connected screen is restored and counts as watching again.
	if err := a.relay.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if n, err := b.store.CountViewers(ctx, []string{box.ID}, viewerFresh); err != nil || n[box.ID] != 1 {
		t.Fatalf("a still-connected screen must be restored and count as watching: %v %v", n, err)
	}

	// The connection closes: unregister and delete the row; later Sweeps no longer restore it.
	screen.Close()
	for deadline := time.Now().Add(3 * time.Second); streams() != 0 || rows() != 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("after the connection closes it must be unregistered and its row deleted: streams=%d rows=%d", streams(), rows())
		}
	}
	if err := a.relay.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if n := rows(); n != 0 {
		t.Fatalf("a closed connection must not be restored: %d", n)
	}
}

func fastElector(h *harness, name string) *leader.Elector {
	e := leader.New(h.pool, name)
	e.Retry, e.Check, e.Lease = 50*time.Millisecond, 100*time.Millisecond, 2*time.Second
	return e
}

// runLeaders has every task compete for leader with its own connection pool, runs lead only when elected, and stops them all after d.
func runLeaders(d time.Duration, electors []*leader.Elector, leads []func(context.Context)) {
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for i, e := range electors {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.Run(ctx, leads[i])
		}()
	}
	time.Sleep(d)
	cancel()
	wg.Wait()
}

// Both tasks run the reaper but only the leader actually works: a box that timed out booting is reclaimed once and its machine terminated once.
func TestReaperRunsOnlyOnLeader(t *testing.T) {
	a := newHarness(t)
	b := a.task()
	if _, err := a.pool.Exec(`INSERT INTO boxes (id, status, lifecycle, instance_id, scene_host, box_token, created_at)
		VALUES ('stuckbox0001', 'spare', 'spot', 'i-stuck', 'stuckbox0001.box.test', 'tok-stuck', now() - interval '10 minutes')`); err != nil {
		t.Fatal(err)
	}
	var electors []*leader.Elector
	var leads []func(context.Context)
	for _, h := range []*harness{a, b} {
		r := NewReaper(h.svc)
		r.interval = 20 * time.Millisecond
		electors = append(electors, fastElector(h, "reaper-test"))
		leads = append(leads, r.Run)
	}
	runLeaders(1500*time.Millisecond, electors, leads)
	terminated := 0
	for _, h := range []*harness{a, b} {
		for _, id := range h.ec2.terminated {
			if id == "i-stuck" {
				terminated++
			}
		}
	}
	if terminated != 1 {
		t.Fatalf("a machine that timed out booting must be terminated only once, got %d", terminated)
	}
	if cur, _ := a.store.Get(context.Background(), "stuckbox0001"); cur.Status != StatusTerminated {
		t.Fatalf("the box must be reclaimed: %s", cur.Status)
	}
}

// The box's screen is slow to arrive (a freshly started machine takes over ten seconds to run ffmpeg the first time): the takeover data must arrive first, so the takeover page has "Hand back" as soon as it connects;
// if the person hands back during that time, the connection still closes with 4412, the request to the box is cancelled too, and the AI gets the box back.
func TestRelaySendsTheTakeoverBeforeTheBoxAnswers(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-early", PlanPro, 4006)
	h.spare()
	box, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || box.Status != StatusReady {
		t.Fatalf("start: %+v %v", box, err)
	}
	h.boxd.mu.Lock()
	h.boxd.stallScreencast = true
	h.boxd.mu.Unlock()
	tk, err := h.svc.RequestTakeover(ctx, box, "please log in", false)
	if err != nil {
		t.Fatal(err)
	}
	tokenURL := h.svc.TakeoverURL(box, tk)
	token := tokenURL[strings.Index(tokenURL, "?t=")+3:]
	srv := httptest.NewServer(h.rest)
	defer srv.Close()
	conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/boxes/"+box.ID+"/screencast?t="+token, nil)
	if err != nil {
		t.Fatalf("dial: %v %v", err, resp)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, msg, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("takeover data must arrive before the box sends its screen: %v", err)
	}
	var status struct {
		Type     string
		Box      struct{ ID string }
		Takeover *struct{ ID string }
	}
	if err := json.Unmarshal(msg, &status); err != nil || status.Type != "status" || status.Box.ID != box.ID || status.Takeover == nil || status.Takeover.ID != tk.ID {
		t.Fatalf("the first message must be status carrying this takeover: %s %v", msg, err)
	}
	for deadline := time.Now().Add(3 * time.Second); h.boxdViewers() != 1; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the relay never opened the box's screen stream")
		}
	}

	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	go h.relay.Run(runCtx)
	if code, body := h.call(h.rest, "POST", "/v1/takeovers/"+tk.ID+"/return", token, []byte(`{"note":"done elsewhere"}`), nil); code != 200 {
		t.Fatalf("return: %d %s", code, body)
	}
	texts, code := readUntilClosed(conn, 3*time.Second)
	if code != closeReturned || !strings.Contains(strings.Join(texts, "\n"), `"type":"takeover_returned"`) {
		t.Fatalf("handing back while waiting for the screen must deliver takeover_returned and close with 4412: code=%d %v", code, texts)
	}
	for deadline := time.Now().Add(3 * time.Second); h.boxdViewers() != 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("handed back, but the screen request to the box is still open: the box will keep thinking someone is watching")
		}
	}
	if _, err := h.svc.Exec(ctx, box, ExecRequest{Cmd: "true"}); err != nil {
		t.Fatalf("after the handback the AI must get the box back: %v", err)
	}
}

// The box never sends its screen (older boxd does not even send headers while the phone screen is still), and the person gives up and closes the page:
// the request to the box must close too. Otherwise the box keeps thinking someone is watching, the AI's exec keeps getting 423, and handing back does not clear it.
func TestRelayDropsTheBoxStreamWhenThePersonLeavesBeforeTheFirstFrame(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "tenant-stall", PlanPro, 4005)
	h.spare()
	box, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || box.Status != StatusReady {
		t.Fatalf("start: %+v %v", box, err)
	}
	h.boxd.mu.Lock()
	h.boxd.stallScreencast = true
	h.boxd.mu.Unlock()
	viewers := func() int {
		h.boxd.mu.Lock()
		defer h.boxd.mu.Unlock()
		return h.boxd.viewers
	}
	srv := httptest.NewServer(h.rest)
	defer srv.Close()
	conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/boxes/"+box.ID+"/screencast", http.Header{"Authorization": {"Bearer " + key}})
	if err != nil {
		t.Fatalf("dial: %v %v", err, resp)
	}
	for deadline := time.Now().Add(3 * time.Second); viewers() != 1; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the relay never opened the box's screen stream")
		}
	}
	conn.Close()
	for deadline := time.Now().Add(3 * time.Second); viewers() != 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the person has left, but the screen stream to the box is still open: the box will keep thinking someone is watching")
		}
	}
}
