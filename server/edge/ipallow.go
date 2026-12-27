package edge

import (
	"html"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

// ipallow.go — the account-level IP allowlist for box URLs (control's GET/PUT /v1/box-access, stored in box_url_access and
// JOINed in with the box lookup).
// An empty list means no restriction; with a list, any request whose source IP is not on it gets 403: not forwarded, and a
// frozen box is not woken. The list is only checked once the key is correct, so a wrong key and a missing box still get the
// exact same 404, and a 403 never reveals that a box exists.
// Browser page loads get a short HTML page; other requests (fetch, API, WebSocket) get JSON {"error","status":"ip_not_allowed","ip"}.
// Both tell the caller their own IP so they can ask the account owner to add it.
//
// Only the part the ALB appends is trusted as the source IP: the public *.box records and the VPC private zone both point at
// the ALB (no CloudFront), and edge's security group only accepts port 8080 from the ALB's security group. The ALB's
// routing.http.xff_header_processing.mode is append (xff_client_port off), so it appends the TCP source address it saw to the
// end of X-Forwarded-For. Anything the client sent in X-Forwarded-For sits to its left and is ignored: only the rightmost entry
// counts. A box calling its own URL from inside also goes through the ALB, with the host's public IP as source, and is checked
// against the list the same way.

// clientIP returns the source address that connected to the ALB: the last comma-separated entry of X-Forwarded-For (the
// last header line when there are several). Only requests without X-Forwarded-For (not via the ALB; tests only) use the TCP
// peer address. If the last entry is not an address (empty, or with a port) it returns false, which counts as not on the list.
func clientIP(r *http.Request) (netip.Addr, bool) {
	if vals := r.Header.Values("X-Forwarded-For"); len(vals) > 0 {
		last := vals[len(vals)-1]
		if i := strings.LastIndexByte(last, ','); i >= 0 {
			last = last[i+1:]
		}
		a, err := netip.ParseAddr(strings.TrimSpace(last))
		if err != nil {
			return netip.Addr{}, false
		}
		return a.Unmap(), true
	}
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}, false
	}
	return ap.Addr().Unmap(), true
}

// ipAllowed reports whether the source address is on the list. The list holds normalized CIDRs validated by control; an entry
// that doesn't parse lets nobody in (it never turns the list into no restriction).
func ipAllowed(ip netip.Addr, allowed []string) bool {
	for _, s := range allowed {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			continue
		}
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// ipNotAllowedMessage is the 403 explanation; the JSON error and the HTML page body use the same sentence.
func ipNotAllowedMessage(ip string) string {
	return "This account only allows IP addresses on its list to open its box URLs. Your IP address is " + ip + "; ask the account owner to add it to the list."
}

// serveIPNotAllowed answers 403 for a source IP not on the list. If the source address can't be determined (the ALB should
// always add it) the IP is shown as unknown.
func (e *Edge) serveIPNotAllowed(w http.ResponseWriter, r *http.Request, boxID string, ip netip.Addr, known bool) {
	shown := "unknown"
	if known {
		shown = ip.String()
	}
	e.noteBlocked(boxID, shown)
	h := w.Header()
	sceneHeaders(h)
	h.Set("Cache-Control", "no-store")
	if humanNavigation(r) {
		h.Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, ipNotAllowedPage(shown))
		return
	}
	writeJSON(w, http.StatusForbidden, map[string]string{"error": ipNotAllowedMessage(shown), "status": "ip_not_allowed", "ip": shown})
}

// noteBlocked logs a line when someone opens a box URL from an IP not on the list, at most once an hour per box and IP, so an
// account owner asking why a coworker can't open it can be answered from the logs.
func (e *Edge) noteBlocked(id, ip string) {
	now := e.now()
	k := id + " " + ip
	e.mu.Lock()
	if last, ok := e.blocked[k]; ok && now.Sub(last) < time.Hour {
		e.mu.Unlock()
		return
	}
	if len(e.blocked) > 10000 {
		e.blocked = map[string]time.Time{}
	}
	e.blocked[k] = now
	e.mu.Unlock()
	e.logf("[edge] ip not allowed box=%s ip=%s", id, ip)
}

func ipNotAllowedPage(ip string) string {
	return `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex, nofollow"><title>This IP address is not allowed</title>` + pageStyle + `</head>
<body><main><h1>This IP address is not allowed</h1><p>` + html.EscapeString(ipNotAllowedMessage(ip)) + `</p></main></body></html>
`
}
