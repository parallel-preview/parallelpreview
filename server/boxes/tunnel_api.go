package boxes

import (
	"context"
	"log"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/parallel-preview/parallelpreview/server/tunnel"
)

// SetTunnels attaches the environments relay; without it /v1/internal/boxes/:id/tunnel returns 503.
func (a *InternalAPI) SetTunnels(t TunnelDialer) { a.tunnels = t }

var tunnelUpgrader = websocket.Upgrader{ReadBufferSize: 32 << 10, WriteBufferSize: 32 << 10}

// tunnel is the WebSocket boxd opens for one TCP connection from the box to a private network (GET ?host=&port=, Bearer claim token).
// Destination: a link the box declared (host and port both match) goes to that box of the same tenant; otherwise the box's
// environment routes it to the customer's connector; neither returns 403. If dialing fails, boxd gets an HTTP status and
// message (before upgrading); only a successful dial upgrades and forwards bytes as-is.
func (a *InternalAPI) tunnel(c *gin.Context) {
	b, err := a.svc.store.Get(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "unknown box"})
		return
	}
	if b.BoxToken == "" || !tokenEqual(b.BoxToken, BearerToken(c.Request)) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "bad token"})
		return
	}
	if !Operable(b.Status) {
		c.JSON(http.StatusConflict, gin.H{"error": "box is " + string(b.Status)})
		return
	}
	port, err := strconv.Atoi(c.Query("port"))
	host := c.Query("host")
	if err != nil || port < 1 || port > 65535 || host == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "host and port are required"})
		return
	}
	dctx, cancel := context.WithTimeout(c.Request.Context(), 20*time.Second)
	var up net.Conn
	if l, ok := linkFor(b, host, port); ok {
		up, err = a.svc.DialLink(dctx, b, l)
	} else {
		switch {
		case a.tunnels == nil:
			cancel()
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "private endpoints are not available on this control plane"})
			return
		case b.EnvironmentID == "":
			cancel()
			c.JSON(http.StatusForbidden, gin.H{"error": "this box was started without an environment, and " + tunnel.Target(host, port) + " is not one of its links"})
			return
		}
		up, err = a.tunnels.DialForBox(dctx, b.TenantID, b.EnvironmentID, host, port)
	}
	cancel()
	if err != nil {
		WriteError(c, err)
		return
	}
	ws, err := tunnelUpgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		_ = up.Close()
		return
	}
	down := tunnel.NewConn(ws, 30*time.Second)
	defer a.open.add(b.ID, func() { _ = down.Close(); _ = up.Close() })()
	tunnel.Pipe(down, up)
}

// openTunnels are the tunnels this control task is forwarding, grouped by box. Once box B freezes or is reclaimed nobody
// reads on the boxd side, yet this side never drops by itself (a ping that writes counts, no pong is awaited): the link's
// other end A sees the connection alive (servedLinks), never freezes and keeps billing, up to when B is reclaimed; connector
// tunnels also keep holding the connector's connection count. The task that freezes or reclaims a box may not be the one
// forwarding (the reaper only runs on the leader), so every task checks on its own schedule (SweepTunnels).
type openTunnels struct {
	mu    sync.Mutex
	byBox map[string]map[*openTunnel]struct{}
}

type openTunnel struct{ close func() }

// add records a tunnel for boxID (closeFn closes both ends) and returns the unregister function to call when forwarding ends.
func (o *openTunnels) add(boxID string, closeFn func()) (remove func()) {
	t := &openTunnel{close: closeFn}
	o.mu.Lock()
	if o.byBox == nil {
		o.byBox = map[string]map[*openTunnel]struct{}{}
	}
	if o.byBox[boxID] == nil {
		o.byBox[boxID] = map[*openTunnel]struct{}{}
	}
	o.byBox[boxID][t] = struct{}{}
	o.mu.Unlock()
	return func() {
		o.mu.Lock()
		delete(o.byBox[boxID], t)
		if len(o.byBox[boxID]) == 0 {
			delete(o.byBox, boxID)
		}
		o.mu.Unlock()
	}
}

func (o *openTunnels) boxes() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	ids := make([]string, 0, len(o.byBox))
	for id := range o.byBox {
		ids = append(ids, id)
	}
	return ids
}

// closeBox closes every tunnel of boxID and returns how many.
func (o *openTunnels) closeBox(boxID string) int {
	o.mu.Lock()
	list := make([]*openTunnel, 0, len(o.byBox[boxID]))
	for t := range o.byBox[boxID] {
		list = append(list, t)
	}
	o.mu.Unlock()
	for _, t := range list {
		t.close()
	}
	return len(list)
}

// SweepTunnels checks every interval the boxes with open tunnels on this control task and closes all tunnels of any box that
// is no longer operable (frozen, stopping, reclaimed), so the link's other end drops the connection within a minute and
// freezes on its own idle timer. Stops when ctx ends.
func (a *InternalAPI) SweepTunnels(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.sweepTunnels(ctx)
		}
	}
}

func (a *InternalAPI) sweepTunnels(ctx context.Context) {
	ids := a.open.boxes()
	if len(ids) == 0 {
		return
	}
	qctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	statuses, err := a.svc.store.Statuses(qctx, ids)
	cancel()
	if err != nil {
		log.Printf("[tunnel] sweep: %v", err)
		return
	}
	for _, id := range ids {
		status, found := statuses[id]
		if found && Operable(status) {
			continue
		}
		if !found {
			status = "gone"
		}
		if n := a.open.closeBox(id); n > 0 {
			log.Printf("[tunnel] box %s is %s: closed its %d open tunnel connection(s)", id, status, n)
		}
	}
}
