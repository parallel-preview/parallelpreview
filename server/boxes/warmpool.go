package boxes

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// warmpool.go — warm pool: for each size, several boxes are restored ahead of time on microVM hosts (status 'spare', no tenant yet) and claimed directly when a box opens,
// without waiting for a snapshot restore (about 7 seconds). Warm boxes run no programs in advance, so anyone can use them; all tenant-specific settings are sent into the box at claim time.
//
// How many to keep warm (computed every 10 seconds, per size): over the past 60 minutes in 30-second buckets of successfully opened boxes, take the largest bucket plus 1,
// clamped to MICROVM_WARM's bounds; increases apply at once, decreases by at most 1 every 5 minutes. The warm slots are passed to the host pool (WarmPlan),
// which counts them in the space it keeps free, adding hosts before users hit full capacity.
// When a user's box does not fit, warm boxes give way (evict in the placement layer): a warm box never makes a box that would otherwise fit get no capacity.

const (
	warmTick         = 10 * time.Second
	warmLookback     = 60 * time.Minute
	warmStepDown     = 5 * time.Minute
	warmPerTick      = 4                // max warm boxes opened at once per round (too many concurrent restores on one host slow down)
	warmProvTimeout  = 90 * time.Second // max wait for one warm box from inserting the row to being placed (vmctl restore waits up to 30 seconds for /health)
	warmAvoidAfter   = 2                // after this many consecutive failed fills, a host is avoided for a while
	warmAvoidFor     = 10 * time.Minute
	warmClaimTimeout = 15 * time.Second // limit for boxd /claim when claiming a warm box
	warmHealthProbe  = time.Second      // limit for probing boxd /health before claiming
)

// WarmBounds is the lower and upper bound of warm boxes for one size.
type WarmBounds struct{ Min, Max int }

// WarmConfig is MICROVM_WARM: bounds per size. Sizes not listed are not kept warm.
type WarmConfig map[Size]WarmBounds

// ParseWarmConfig reads "0.5:3:12,1:1:3,2:0:1" (size:min:max, comma-separated); an empty string means no warm boxes.
func ParseWarmConfig(s string) (WarmConfig, error) {
	cfg := WarmConfig{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		f := strings.Split(part, ":")
		if len(f) != 3 {
			return nil, fmt.Errorf("MICROVM_WARM %q: want size:min:max", part)
		}
		slots, err := strconv.ParseFloat(f[0], 64)
		size := Size(slots)
		if err != nil || !ValidSize(size) {
			return nil, fmt.Errorf("MICROVM_WARM %q: size must be one of %s", part, sizesText())
		}
		lo, err1 := strconv.Atoi(f[1])
		hi, err2 := strconv.Atoi(f[2])
		if err1 != nil || err2 != nil || lo < 0 || hi < lo {
			return nil, fmt.Errorf("MICROVM_WARM %q: want 0 <= min <= max", part)
		}
		cfg[size] = WarmBounds{Min: lo, Max: hi}
	}
	return cfg, nil
}

// Has: this size is kept warm (upper bound above 0).
func (c WarmConfig) Has(size Size) bool { return c[size].Max > 0 }

func (c WarmConfig) sizes() []Size {
	out := make([]Size, 0, len(c))
	for s := range c {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// WarmPlan is what the warm pool tells the host pool: how many slots the warm target takes. Both are singletons on the leader.
// Until ready (the warm pool has not computed its first target), the host pool does not retire hosts, so it never judges space against 0.
type WarmPlan struct {
	mu    sync.Mutex
	need  Size
	ready bool
}

// Set records the target slots computed by the warm pool (computed once per round; the host pool keeps space for it).
func (p *WarmPlan) Set(need Size) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.need, p.ready = need, true
	p.mu.Unlock()
}

// Need returns the warm target's slots and whether it has been computed. A nil WarmPlan (warm pool off) is always 0 and computed.
func (p *WarmPlan) Need() (Size, bool) {
	if p == nil {
		return 0, true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.need, p.ready
}

// claimPrepError: claimOnBox failed before sending settings to boxd (decrypting secrets, environment, registry): the box has not touched any tenant data,
// so it goes back to the warm pool; any other warm box would fail at the same step, so the error is returned directly.
type claimPrepError struct{ err error }

func (e *claimPrepError) Error() string { return e.err.Error() }
func (e *claimPrepError) Unwrap() error { return e.err }

// claimTimings records how long each stage of one claim took (for the warm claim log): claimOnBox fills it when it is in the context.
type claimTimings struct{ registry, boxd time.Duration }

type claimTimingsKey struct{}

// timedOut: the call was cut off by a timeout (context deadline, or the HTTP client's timeout).
func timedOut(err error) bool {
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout())
}

// startWarm tries to claim a warm box for this box open. handled false means there is no warm box to claim (or this size is not kept warm), and the caller opens from a snapshot as usual.
// A claim logs one line of stage timings (SQL, /health, registry, boxd /claim, wait for ready) to measure how long claiming really takes.
func (s *Service) startWarm(ctx context.Context, params ClaimParams) (b *Box, err error, handled bool) {
	if s.microvm == nil || !s.warm.Has(params.Size.OrOne()) {
		return nil, nil, false
	}
	params.ImageID = s.microvm.ImageID()
	params.diskMinFree = s.microvm.disk.MinFree
	started := time.Now()
	var ct claimTimings
	ctx = context.WithValue(ctx, claimTimingsKey{}, &ct)
	var sqlTime, healthTime time.Duration
	tries, timeouts := 0, 0
	for range spareClaimAttempts {
		tries++
		params.BoxToken = NewBoxToken()
		t0 := time.Now()
		b, err := s.store.ClaimWarm(ctx, params)
		sqlTime += time.Since(t0)
		if errors.Is(err, ErrNotFound) {
			return nil, nil, false
		}
		if err != nil {
			return nil, err, true
		}
		// Spend 1 second probing /health first: if the VM just died or boxd is stuck, move to the next one without paying /claim's timeout
		hctx, cancel := context.WithTimeout(ctx, warmHealthProbe)
		t1 := time.Now()
		_, herr := s.boxd.Health(hctx, b, s.signer.BootToken(b.ID))
		healthTime += time.Since(t1)
		cancel()
		if herr != nil {
			if timedOut(herr) {
				timeouts++
			}
			log.Printf("[warm] warm box %s did not answer /health (%v); discarding it", b.ID, herr)
			s.retire(ctx, b, "warm box did not answer /health")
			continue
		}
		err = s.claimOnBox(ctx, b)
		var fe *BoxdFeatureError
		var pe *claimPrepError
		var be *BoxdError
		var re *boxResourceError
		switch {
		case err == nil:
		case errors.Is(err, errClaimSuperseded):
			continue
		case errors.As(err, &re):
			// The dedicated egress or persistent folder could not connect: boxd has already accepted the settings, so it does not go back to the warm pool
			s.retire(ctx, b, "claim failed: "+err.Error())
			var he *egressHostError
			if errors.As(err, &he) && params.egressTries != nil {
				// The dedicated egress cannot connect on this host: claim a warm box on another host instead (ClaimWarm skips excludedHosts)
				if !params.egressTries.retry(he.HostID, err) {
					return nil, params.egressTries.failure(), true
				}
				log.Printf("[warm] warm box %s could not connect the dedicated egress IP on host %s; trying a warm box on another host", b.ID, he.HostID)
				continue
			}
			// Anything else fails the same way on the next warm box, so the whole open fails
			return nil, resourceUserErr(re), true
		case errors.As(err, &fe):
			s.releaseWarm(ctx, b)
			return nil, userErr(409, "%v", err), true
		case errors.As(err, &pe):
			s.releaseWarm(ctx, b)
			return nil, userErr(502, "could not set up the box: %v", pe.err), true
		case errors.As(err, &be) && (be.Status >= 400 && be.Status < 500 || be.Status == 502):
			// boxd rejected the settings (4xx), or docker login in the box failed (502): boxd has already changed the box (docker credentials are not cleared), so it does not go back to the warm pool
			s.retire(ctx, b, "claim rejected: "+be.Message)
			if be.Status == 502 {
				return nil, userErr(502, "box could not be set up: %s", be.Message), true
			}
			return nil, userErr(400, "box rejected the configuration: %s", be.Message), true
		default:
			if timedOut(err) {
				timeouts++
			}
			log.Printf("[warm] claim of warm box %s failed (%v); trying another", b.ID, err)
			s.retire(ctx, b, "claim failed: "+err.Error())
			continue
		}
		t2 := time.Now()
		ready, err := s.waitReady(ctx, b.ID, spareReadyWait)
		if err != nil && ready != nil && ready.Status == StatusTerminated {
			// A background re-claim took the slot and then failed: move to the next one
			continue
		}
		if err == nil {
			ms := func(d time.Duration) int64 { return d.Milliseconds() }
			log.Printf("[warm] box %s (size %s) claimed warm for tenant %s in %dms: sql %dms health %dms registry %dms claim %dms ready %dms tries %d timeouts %d",
				b.ID, b.Size, params.TenantID, ms(time.Since(started)), ms(sqlTime), ms(healthTime), ms(ct.registry), ms(ct.boxd), ms(time.Since(t2)), tries, timeouts)
		}
		return ready, err, true
	}
	return nil, nil, false
}

// releaseWarm returns a warm box that was half-claimed but has not touched boxd to the warm pool (switching back to the boot token).
func (s *Service) releaseWarm(ctx context.Context, b *Box) {
	if err := s.store.Release(context.WithoutCancel(ctx), b.ID, s.signer.BootToken(b.ID)); err != nil {
		log.Printf("[warm] release %s back to the warm pool: %v", b.ID, err)
	}
}

// WarmPool fills warm boxes, retires extras and computes how many to keep warm. It starts and stops VMs, so with several control tasks it runs only on the leader.
type WarmPool struct {
	svc      *Service
	cfg      WarmConfig
	plan     *WarmPlan
	interval time.Duration
	now      func() time.Time

	mu       sync.Mutex
	targets  map[Size]int
	lastDown map[Size]time.Time
	avoid    map[string]time.Time
	fails    map[string]int
}

func NewWarmPool(svc *Service, cfg WarmConfig, plan *WarmPlan) *WarmPool {
	return &WarmPool{svc: svc, cfg: cfg, plan: plan, interval: warmTick, now: svc.now,
		targets: map[Size]int{}, lastDown: map[Size]time.Time{}, avoid: map[string]time.Time{}, fails: map[string]int{}}
}

func (w *WarmPool) Run(ctx context.Context) {
	// On election, run a round at once: the target continues from current stock, and the host pool waits for its first target before retiring hosts
	if err := w.Once(ctx); err != nil {
		log.Printf("[warm] %v", err)
	}
	t := time.NewTicker(w.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := w.Once(ctx); err != nil {
				log.Printf("[warm] %v", err)
			}
		}
	}
}

func (w *WarmPool) Once(ctx context.Context) error {
	s := w.svc
	if s.microvm == nil {
		return nil
	}
	imageID := s.microvm.ImageID()
	now := w.now()
	warm, err := s.store.ListWarm(ctx)
	if err != nil {
		return fmt.Errorf("list warm: %w", err)
	}
	hosts, err := s.store.ListHosts(ctx)
	if err != nil {
		return fmt.Errorf("list hosts: %w", err)
	}
	// Claimable warm boxes are only on hosts that are ready, not retiring and with a fresh heartbeat; ones elsewhere cannot be claimed and would only make stock look sufficient
	usable := map[string]bool{}
	for _, h := range hosts {
		usable[h.HostID] = h.State == HostReady && h.RetiringAt == nil && h.LastHeartbeatAt != nil && now.Sub(*h.LastHeartbeatAt) <= HostHeartbeatStale
	}
	// Old image, size no longer kept warm, restore timed out, host unusable: retire, not counted as stock
	have := map[Size][]WarmBox{}
	for _, wb := range warm {
		switch {
		case wb.ImageID != imageID:
			w.retire(ctx, wb, "warm pool image changed")
		case wb.HostID != "" && !usable[wb.HostID]:
			w.retire(ctx, wb, "its host cannot hand out warm boxes")
		case !w.cfg.Has(wb.Size):
			w.retire(ctx, wb, "size no longer kept warm")
		case !wb.Ready && now.Sub(wb.CreatedAt) > warmRestoreStale:
			w.retire(ctx, wb, "warm box did not come up")
			if wb.HostID != "" {
				w.noteFailure(wb.HostID)
			}
		default:
			have[wb.Size] = append(have[wb.Size], wb)
		}
	}
	peaks, err := s.store.ClaimPeaks(ctx, now.Add(-warmLookback))
	if err != nil {
		return fmt.Errorf("claim peaks: %w", err)
	}
	w.mu.Lock()
	var need Size
	for _, size := range w.cfg.sizes() {
		b := w.cfg[size]
		raw := b.Min
		if p := peaks[size]; p > 0 {
			raw = min(max(p+1, b.Min), b.Max)
		}
		t, seen := w.targets[size]
		switch {
		case !seen:
			// New leader: continue from current stock, so a fresh election does not see have > target and retire one every 10 seconds
			t = max(raw, min(len(have[size]), b.Max))
			w.lastDown[size] = now
		case raw > t:
			t = raw
		case raw < t && now.Sub(w.lastDown[size]) >= warmStepDown:
			t--
			w.lastDown[size] = now
		}
		if t != w.targets[size] || !seen {
			log.Printf("[warm] size=%s target %d→%d have %d peak30=%d", size, w.targets[size], t, len(have[size]), peaks[size])
		}
		w.targets[size] = t
		need += size * Size(t)
	}
	targets := make(map[Size]int, len(w.targets))
	for k, v := range w.targets {
		targets[k] = v
	}
	w.mu.Unlock()
	w.plan.Set(need)

	// Extras: retire one per size per round (the target drops by only 1 every 5 minutes). Restoring ones first, then those on the host with the fewest user boxes.
	for size, list := range have {
		if len(list) > targets[size] {
			w.retire(ctx, w.pickExtra(ctx, list), "more warm boxes than the target")
		}
	}

	// Shortfall: open at most warmPerTick at once per round, smaller sizes first
	var jobs []Size
	for _, size := range w.cfg.sizes() {
		for i := len(have[size]); i < targets[size] && len(jobs) < warmPerTick; i++ {
			jobs = append(jobs, size)
		}
	}
	if len(jobs) == 0 {
		return nil
	}
	var wg sync.WaitGroup
	for _, size := range jobs {
		wg.Add(1)
		go func(size Size) {
			defer wg.Done()
			w.provision(ctx, size, imageID)
		}(size)
	}
	// Within one round, wait for these to finish: the ticker drops backlogged ticks when processing is slow, so the same leader never refills the same gap twice
	wg.Wait()
	return nil
}

// provision opens one warm box: insert the row first, then place it; if it does not fit or fails, delete that row. It also finishes across a leader change (WithoutCancel), leaving nothing half done.
func (w *WarmPool) provision(ctx context.Context, size Size, imageID string) {
	s := w.svc
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), warmProvTimeout)
	defer cancel()
	id, key := NewBoxID(), NewSceneKey()
	b := &Box{ID: id, Status: StatusSpare, Lifecycle: LifecycleSpot, PlacementKind: PlacementMicroVM, Size: size, ImageID: imageID,
		SceneKey: key, SceneHost: SceneHost(id, key, s.domain), BoxToken: s.signer.BootToken(id)}
	if err := s.store.InsertWarm(ctx, b); err != nil {
		log.Printf("[warm] insert warm box: %v", err)
		return
	}
	row, err := s.microvm.ProvisionWarm(ctx, b, w.avoiding)
	if err != nil {
		if derr := s.store.DeleteUnplacedSpare(ctx, id); derr != nil {
			log.Printf("[warm] delete unplaced warm box %s: %v", id, derr)
		}
		var he *warmHostError
		if errors.As(err, &he) {
			w.noteFailure(he.HostID)
			log.Printf("[warm] warm box size %s on host %s failed: %v", size, he.HostID, he.Err)
		}
		return
	}
	if err := s.store.SetPlacement(ctx, id, row); err != nil {
		log.Printf("[warm] record placement of warm box %s: %v", id, err)
		return
	}
	w.clearFailures(strings.SplitN(row.Ref, "/", 2)[0])
}

// retire retires one warm box: only while still spare (mutually exclusive with claiming), and only then asks hostd to tear it down.
func (w *WarmPool) retire(ctx context.Context, wb WarmBox, reason string) {
	s := w.svc
	ok, err := s.store.RetireSpareIfUnclaimed(ctx, wb.ID, reason)
	if err != nil {
		log.Printf("[warm] retire %s: %v", wb.ID, err)
		return
	}
	if !ok || wb.Ref == "" {
		return
	}
	b, err := s.store.Get(ctx, wb.ID)
	if err != nil {
		return
	}
	if err := s.terminatePlacement(ctx, b); err != nil {
		log.Printf("[warm] terminate warm box %s (%s): %v", wb.ID, wb.Ref, err)
	}
	log.Printf("[warm] warm box %s (size %s) retired: %s", wb.ID, wb.Size, reason)
}

// pickExtra picks an extra warm box to retire: restoring ones first; otherwise the one on the host with the fewest user boxes (helping empty that host so it can be retired).
func (w *WarmPool) pickExtra(ctx context.Context, list []WarmBox) WarmBox {
	for _, wb := range list {
		if !wb.Ready {
			return wb
		}
	}
	hosts, err := w.svc.store.ListHosts(ctx)
	if err != nil {
		return list[len(list)-1]
	}
	warmOn, _ := w.svc.store.WarmSlotsByHost(ctx)
	userUsed := map[string]Size{}
	for _, h := range hosts {
		userUsed[h.HostID] = max(h.SlotsUsed-warmOn[h.HostID], 0)
	}
	best := list[0]
	for _, wb := range list[1:] {
		if userUsed[wb.HostID] < userUsed[best.HostID] {
			best = wb
		}
	}
	return best
}

func (w *WarmPool) avoiding(hostID string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	until, ok := w.avoid[hostID]
	if !ok {
		return false
	}
	if w.now().After(until) {
		delete(w.avoid, hostID)
		return false
	}
	return true
}

func (w *WarmPool) noteFailure(hostID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.fails[hostID]++
	if w.fails[hostID] >= warmAvoidAfter {
		w.avoid[hostID] = w.now().Add(warmAvoidFor)
		w.fails[hostID] = 0
		log.Printf("[warm] avoid host %s for %s: warm boxes keep failing there", hostID, warmAvoidFor)
	}
}

func (w *WarmPool) clearFailures(hostID string) {
	w.mu.Lock()
	delete(w.fails, hostID)
	w.mu.Unlock()
}
