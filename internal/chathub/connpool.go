package chathub

import (
	"context"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

type pooledConn struct {
	conn      *websocket.Conn
	created   time.Time
	lastUsed  time.Time
	handshook bool
	wsURL     string
}

const maxPoolPerKey = 2

const (
	poolMaxAge = 2 * time.Minute
	// poolIdleTTL caps how long a connection may sit unread before it is
	// considered stale: upstream closes idle ChatHub sockets, and a socket
	// that has been idle that long cannot be verified cheaply.
	poolIdleTTL = 30 * time.Second
)

// PoolIdleTTL is exported so the keep-alive loop can run more often than a
// pooled socket stays fresh; otherwise the pool is empty again before the
// next refill.
const PoolIdleTTL = poolIdleTTL

// MaxPoolPerKey is the number of idle connections kept per account. Exported so
// the keep-alive loop refills only to the pool's real capacity.
const MaxPoolPerKey = maxPoolPerKey

type ConnPool struct {
	mu     sync.Mutex
	conns  map[string][]*pooledConn // key = oid|tid, up to maxPoolPerKey connections
	dialer *websocket.Dialer
	header http.Header
	stop   chan struct{}

	hits         atomic.Uint64
	misses       atomic.Uint64
	evicted      atomic.Uint64
	writeRetries atomic.Uint64
	readRetries  atomic.Uint64
}

func NewConnPool(dialer *websocket.Dialer, header http.Header) *ConnPool {
	p := &ConnPool{
		conns:  make(map[string][]*pooledConn),
		dialer: dialer,
		header: header,
		stop:   make(chan struct{}),
	}
	go p.gcLoop()
	return p
}

func isStreamHubURL(wsURL string) bool {
	return strings.Contains(strings.ToLower(wsURL), "/streamhub/")
}

func isAgentWSURL(wsURL string) bool {
	if wsURL == "" {
		return false
	}
	u, err := url.Parse(wsURL)
	if err != nil {
		return false
	}
	q := u.Query()
	return q.Get("agent") == "Agent" || q.Get("gptId") != ""
}

func dialHeadersForURL(base http.Header, wsURL string) http.Header {
	var h http.Header
	if base != nil {
		h = base.Clone()
	} else {
		h = make(http.Header)
	}
	if isStreamHubURL(wsURL) || isAgentWSURL(wsURL) {
		h.Set("Origin", "https://copilot.cloud.microsoft")
		h.Set("Referer", "https://copilot.cloud.microsoft/")
	}
	return h
}

func wsPoolProfileKey(wsURL string) string {
	if wsURL == "" {
		return ""
	}
	u, err := url.Parse(wsURL)
	if err != nil {
		return ""
	}
	q := u.Query()
	if q.Get("agent") == "" && q.Get("licenseType") == "" && q.Get("scenario") == "" && q.Get("disableMemory") == "" && q.Get("gptId") == "" {
		return ""
	}
	return u.Path + "|agent=" + q.Get("agent") + "|lic=" + q.Get("licenseType") + "|scn=" + q.Get("scenario") + "|nomem=" + q.Get("disableMemory") + "|gpt=" + q.Get("gptId")
}

func (p *ConnPool) key(oid, tid string) string { return oid + "|" + tid }

func (p *ConnPool) keyForURL(oid, tid, wsURL string) string {
	if profile := wsPoolProfileKey(wsURL); profile != "" {
		return oid + "|" + tid + "|" + profile
	}
	return oid + "|" + tid
}

func freshConn(pc *pooledConn, now time.Time) bool {
	return pc.handshook && now.Sub(pc.created) < poolMaxAge && now.Sub(pc.lastUsed) < poolIdleTTL
}

// freshCountLocked counts only connections a request could still be handed,
// which is the same rule Idle() and Take() apply.
func (p *ConnPool) freshCountLocked(key string, now time.Time) int {
	n := 0
	for _, pc := range p.conns[key] {
		if freshConn(pc, now) {
			n++
		}
	}
	return n
}

func (p *ConnPool) noteWriteRetry() {
	if p != nil {
		p.writeRetries.Add(1)
	}
}

func (p *ConnPool) noteReadRetry() {
	if p != nil {
		p.readRetries.Add(1)
	}
}

func (p *ConnPool) Take(ctx context.Context, oid, tid string, wsURL string) (*websocket.Conn, string, bool, error) {
	p.mu.Lock()
	key := p.keyForURL(oid, tid, wsURL)
	now := time.Now()
	kept := make([]*pooledConn, 0, len(p.conns[key]))
	var candidate *pooledConn
	evicted := 0
	for _, pc := range p.conns[key] {
		if !freshConn(pc, now) {
			pc.conn.Close()
			evicted++
			continue
		}
		if candidate == nil {
			candidate = pc
			continue
		}
		kept = append(kept, pc)
	}
	if len(kept) == 0 {
		delete(p.conns, key)
	} else {
		p.conns[key] = kept
	}
	p.mu.Unlock()

	if evicted > 0 {
		p.evicted.Add(uint64(evicted))
		log.Printf("[connpool] evicted %d stale connection(s) on take oid=%s tid=%s", evicted, oid, tid)
	}

	if candidate != nil {
		p.hits.Add(1)
		return candidate.conn, candidate.wsURL, true, nil
	}

	p.misses.Add(1)
	conn, resp, err := p.dialer.DialContext(ctx, wsURL, dialHeadersForURL(p.header, wsURL))
	if err != nil {
		if resp != nil {
			log.Printf("[connpool] dial failed oid=%s status=%d", oid, resp.StatusCode)
		}
		return nil, "", false, err
	}
	return conn, wsURL, false, nil
}

// DialFresh dials a brand new connection and never serves one from the pool.
// Callers use it when a pooled connection turned out to be dead before the
// request payload reached upstream. The HTTP response is returned so callers
// can keep the 429/401/403/503 classification.
func (p *ConnPool) DialFresh(ctx context.Context, wsURL string) (*websocket.Conn, *http.Response, error) {
	conn, resp, err := p.dialer.DialContext(ctx, wsURL, dialHeadersForURL(p.header, wsURL))
	if err != nil {
		if resp != nil {
			log.Printf("[connpool] fresh dial failed status=%d", resp.StatusCode)
		}
		return nil, resp, err
	}
	return conn, nil, nil
}

func (p *ConnPool) Warm(ctx context.Context, acc Account, wsURL string) bool {
	if wsURL == "" {
		return false
	}
	key := p.keyForURL(acc.OID, acc.TID, wsURL)

	p.mu.Lock()
	if p.freshCountLocked(key, time.Now()) >= maxPoolPerKey {
		p.mu.Unlock()
		return false
	}
	p.mu.Unlock()

	conn, resp, err := p.dialer.DialContext(ctx, wsURL, dialHeadersForURL(p.header, wsURL))
	if err != nil {
		if resp != nil {
			log.Printf("[connpool] warm dial failed oid=%s status=%d err=%v", acc.OID, resp.StatusCode, err)
		} else {
			log.Printf("[connpool] warm dial failed oid=%s err=%v", acc.OID, err)
		}
		return false
	}

	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"protocol":"json","version":1}`+"\x1e")); err != nil {
		log.Printf("[connpool] warm handshake send failed: %v", err)
		conn.Close()
		return false
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	_, _, err = conn.ReadMessage()
	if err != nil {
		log.Printf("[connpool] warm handshake recv failed: %v", err)
		conn.Close()
		return false
	}
	_ = conn.SetReadDeadline(time.Time{})

	p.mu.Lock()
	if p.freshCountLocked(key, time.Now()) >= maxPoolPerKey {
		conn.Close()
		p.mu.Unlock()
		return false
	}
	now := time.Now()
	p.conns[key] = append(p.conns[key], &pooledConn{conn: conn, created: now, lastUsed: now, handshook: true, wsURL: websocketURLWithoutToken(wsURL)})
	p.mu.Unlock()

	log.Printf("[connpool] warmed connection oid=%s tid=%s", acc.OID, acc.TID)
	return true
}

// Idle returns how many pooled, still-fresh connections this pool currently
// holds for the account across all URL profiles. Used by the keeper to refill
// only the real gap.
func (p *ConnPool) Idle(oid, tid string) int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	base := p.key(oid, tid)
	prefix := base + "|"
	n := 0
	for k := range p.conns {
		if k != base && !strings.HasPrefix(k, prefix) {
			continue
		}
		n += p.freshCountLocked(k, now)
	}
	return n
}

// IdleForURL returns how many pooled, still-fresh connections match the exact
// account + WebSocket URL profile (agent/licenseType/scenario/disableMemory/gptId).
func (p *ConnPool) IdleForURL(oid, tid, wsURL string) int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.freshCountLocked(p.keyForURL(oid, tid, wsURL), time.Now())
}

func (p *ConnPool) Discard(oid, tid string, conn *websocket.Conn) {
	if conn != nil {
		conn.Close()
	}
}

func (p *ConnPool) GC() {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	for k, conns := range p.conns {
		kept := conns[:0]
		evicted := 0
		for _, pc := range conns {
			if !freshConn(pc, now) {
				pc.conn.Close()
				evicted++
			} else {
				kept = append(kept, pc)
			}
		}
		if evicted > 0 {
			p.evicted.Add(uint64(evicted))
			log.Printf("[connpool] gc evicted %d stale connection(s) key=%s", evicted, k)
		}
		if len(kept) == 0 {
			delete(p.conns, k)
		} else {
			p.conns[k] = kept
		}
	}
}

func (p *ConnPool) Close() {
	close(p.stop)
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, conns := range p.conns {
		for _, pc := range conns {
			pc.conn.Close()
		}
		delete(p.conns, k)
	}
}

func (p *ConnPool) Stats() map[string]any {
	p.mu.Lock()
	total := 0
	details := make([]map[string]any, 0)
	for k, conns := range p.conns {
		for _, pc := range conns {
			total++
			details = append(details, map[string]any{
				"key":          k,
				"age_ms":       time.Since(pc.created).Milliseconds(),
				"last_used_ms": time.Since(pc.lastUsed).Milliseconds(),
				"handshook":    pc.handshook,
			})
		}
	}
	p.mu.Unlock()
	return map[string]any{
		"mode":               "connpool",
		"pooled_connections": total,
		"details":            details,
		"hits":               p.hits.Load(),
		"misses":             p.misses.Load(),
		"evicted":            p.evicted.Load(),
		"write_retries":      p.writeRetries.Load(),
		"read_retries":       p.readRetries.Load(),
	}
}

func (p *ConnPool) gcLoop() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-p.stop:
			return
		case <-ticker.C:
			p.GC()
		}
	}
}
