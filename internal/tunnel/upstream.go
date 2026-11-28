// Package tunnel carries TCP connections to Mozilla's VPN proxies as HTTP/2
// CONNECT streams (RFC 9113 section 8.5), authenticated with the Guardian
// proxy-pass bearer token.
package tunnel

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"zeusvpn/internal/netdiag"
	"zeusvpn/internal/netx"
	"zeusvpn/internal/usage"

	"golang.org/x/net/http2"
)

// RefusedError is returned when the proxy answers CONNECT with a non-2xx status.
type RefusedError struct{ Status int }

func (e *RefusedError) Error() string {
	return fmt.Sprintf("upstream refused CONNECT with status %d", e.Status)
}

// RefreshFunc obtains a new proxy pass after the proxy rejected the current
// one with the given HTTP status (expired pass, used-up quota, ...).
type RefreshFunc func(ctx context.Context, status int) (string, error)

type Upstream struct {
	host  string
	port  int
	addrs []netip.Addr
	token atomic.Pointer[string]
	relay *netx.Relay

	transport *http2.Transport
	mu        sync.Mutex
	conns     []*http2.ClientConn
	closed    bool

	refresh       RefreshFunc
	refreshMu     sync.Mutex
	lastRefreshAt time.Time

	// Counters for every byte carried through the tunnel.
	Up, Down atomic.Int64
}

// NewUpstream resolves the proxy host once up front (over DNS-over-HTTPS):
// in TUN mode the system resolver may itself depend on the tunnel, so
// reconnects dial the cached IPs.
func NewUpstream(ctx context.Context, host string, port int, token string, refresh RefreshFunc) (*Upstream, error) {
	return NewRelayedUpstream(ctx, host, port, token, refresh, nil)
}

// NewRelayedUpstream uses the given first hop for every session and retarget.
func NewRelayedUpstream(ctx context.Context, host string, port int, token string, refresh RefreshFunc, relay *netx.Relay) (*Upstream, error) {
	u := &Upstream{
		host:    host,
		port:    port,
		relay:   relay,
		refresh: refresh,
		transport: &http2.Transport{
			ReadIdleTimeout:    25 * time.Second,
			PingTimeout:        25 * time.Second,
			WriteByteTimeout:   30 * time.Second,
			DisableCompression: true,
		},
	}
	ips, err := u.resolve(ctx, host)
	if err != nil {
		return nil, err
	}
	u.addrs = ips
	u.token.Store(&token)
	return u, nil
}

func (u *Upstream) resolve(ctx context.Context, host string) ([]netip.Addr, error) {
	if u.relay != nil {
		return nil, nil // SOCKS5 resolves the hostname
	}
	ips, err := netx.LookupHost(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("could not resolve %s: %w", host, err)
	}
	return ips, nil
}

// sessionFatal are CONNECT statuses meaning the pass itself was refused, so
// every new stream would fail until the pass is replaced.
func sessionFatal(status int) bool {
	switch status {
	case 401, 402, 403, 407, 429:
		return true
	}
	return false
}

// renewAfterRejection replaces the pass at most once every 15 seconds, so a
// burst of rejected streams triggers a single renewal.
func (u *Upstream) renewAfterRejection(ctx context.Context, status int, rejected string) bool {
	if u.refresh == nil {
		return false
	}
	u.refreshMu.Lock()
	defer u.refreshMu.Unlock()
	if *u.token.Load() != rejected {
		return true // someone else already renewed it
	}
	if time.Since(u.lastRefreshAt) < 15*time.Second {
		return false
	}
	u.lastRefreshAt = time.Now()
	token, err := u.refresh(ctx, status)
	if err != nil || token == "" {
		return false
	}
	u.SetToken(token)
	return true
}

func (u *Upstream) Host() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.host
}

// Retarget moves the tunnel to another server: open sessions are closed and
// new connections go to host:port.
func (u *Upstream) Retarget(ctx context.Context, host string, port int) error {
	ips, err := u.resolve(ctx, host)
	if err != nil {
		return err
	}
	u.mu.Lock()
	u.host, u.port, u.addrs = host, port, ips
	old := u.conns
	u.conns = nil
	u.mu.Unlock()
	for _, cc := range old {
		cc.Close()
	}
	return nil
}

func (u *Upstream) SetToken(token string) { u.token.Store(&token) }

// SocketRoute identifies the first hop to exclude from the virtual adapter.
func (u *Upstream) SocketRoute() ([]netip.Addr, int) {
	if u.relay != nil {
		return u.relay.Route()
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]netip.Addr(nil), u.addrs...), u.port
}

// Warmup establishes the first session so connection problems surface
// before we claim to be connected.
func (u *Upstream) Warmup(ctx context.Context) error {
	u.mu.Lock()
	ep := u.endpoint()
	u.mu.Unlock()
	cc, err := u.newConn(ctx, ep)
	if err != nil {
		return err
	}
	u.mu.Lock()
	u.conns = append(u.conns, cc)
	u.mu.Unlock()
	return nil
}

// endpoint is a snapshot of the server to dial; Retarget may change it.
type endpoint struct {
	host  string
	port  int
	addrs []netip.Addr
}

// endpoint must be called with u.mu held.
func (u *Upstream) endpoint() endpoint { return endpoint{u.host, u.port, u.addrs} }

// tlsConn is the established TLS connection handed to HTTP/2: with uTLS the
// underlying conn is a utls.UConn, not a stdlib *tls.Conn.
type tlsConn struct {
	conn net.Conn
	alpn string
}

// handshake tries the current Firefox hello, then Go's verified TLS on a
// fresh socket. Each hello has its own budget so a silent drop cannot consume
// all the time available for the other one.
func (u *Upstream) handshake(ctx context.Context, ep endpoint, dial func(context.Context, string, string) (net.Conn, error), addr string) (*tlsConn, error) {
	return u.handshakeProtocol(ctx, ep, dial, addr, "h2")
}

func (u *Upstream) handshakeProtocol(ctx context.Context, ep endpoint, dial func(context.Context, string, string) (net.Conn, error), addr, protocol string) (*tlsConn, error) {
	started := time.Now()
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		budget := 4 * time.Second
		if u.relay != nil {
			budget = 12 * time.Second
		}
		attemptCtx, cancel := context.WithTimeout(ctx, budget)
		raw, err := dial(attemptCtx, "tcp", addr)
		if err != nil {
			cancel()
			return nil, err
		}
		var result *tlsConn
		if attempt == 0 {
			protocols := []string{protocol}
			if protocol == "h2" {
				protocols = append(protocols, "http/1.1")
			}
			conn, shakeErr := netx.FirefoxTLS(attemptCtx, raw, ep.host, protocols...)
			err = shakeErr
			if err == nil {
				result = &tlsConn{conn, conn.ConnectionState().NegotiatedProtocol}
			}
		} else {
			conn := tls.Client(raw, &tls.Config{ServerName: ep.host, MinVersion: tls.VersionTLS12,
				NextProtos: []string{protocol}})
			err = conn.HandshakeContext(attemptCtx)
			if err == nil {
				result = &tlsConn{conn, conn.ConnectionState().NegotiatedProtocol}
			}
		}
		cancel()
		if err == nil {
			netdiag.Report(ep.host, netdiag.TLS, netdiag.OK, "", time.Since(started))
			return result, nil
		}
		raw.Close()
		lastErr = err
		if u.relay == nil && netx.IsUnknownAuthority(err) {
			netx.MarkBlocked(ep.host)
		}
	}
	code, detail := netdiag.Classify(lastErr)
	netdiag.Report(ep.host, netdiag.TLS, code, detail, time.Since(started))
	return nil, lastErr
}

// connectTLS races addresses with a small stagger. An unreachable IPv4 or
// IPv6 address must not hold up another address that can carry traffic.
func (u *Upstream) connectTLS(ctx context.Context, ep endpoint, protocol string) (*tlsConn, error) {
	dial := netx.DialContext
	var hosts []string
	if u.relay != nil {
		dial = u.relay.DialContext
		hosts = []string{ep.host}
	} else {
		for _, ip := range ep.addrs {
			hosts = append(hosts, ip.String())
		}
	}
	if len(hosts) == 0 {
		return nil, errors.New("no addresses for " + ep.host)
	}
	budget := 9 * time.Second
	if u.relay != nil {
		budget = 20 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	type result struct {
		conn *tlsConn
		err  error
	}
	results := make(chan result, len(hosts))
	for i, host := range hosts {
		go func(i int, host string) {
			timer := time.NewTimer(time.Duration(i) * 250 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				results <- result{err: ctx.Err()}
				return
			case <-timer.C:
			}
			conn, err := u.handshakeProtocol(ctx, ep, dial, net.JoinHostPort(host, strconv.Itoa(ep.port)), protocol)
			if err == nil && conn.alpn != protocol && !(protocol == "http/1.1" && conn.alpn == "") {
				conn.conn.Close()
				conn = nil
				err = fmt.Errorf("%s did not negotiate %s", ep.host, protocol)
			}
			results <- result{conn, err}
		}(i, host)
	}
	var firstErr error
	for remaining := len(hosts); remaining > 0; remaining-- {
		res := <-results
		if res.err == nil {
			cancel()
			go func(n int) {
				for ; n > 0; n-- {
					late := <-results
					if late.conn != nil {
						late.conn.conn.Close()
					}
				}
			}(remaining - 1)
			return res.conn, nil
		}
		if firstErr == nil {
			firstErr = res.err
		}
	}
	return nil, fmt.Errorf("could not connect to VPN server %s: %w", ep.host, firstErr)
}

func (u *Upstream) newConn(ctx context.Context, ep endpoint) (*http2.ClientConn, error) {
	tc, err := u.connectTLS(ctx, ep, "h2")
	if err != nil {
		return nil, err
	}
	cc, err := u.transport.NewClientConn(tc.conn)
	if err != nil {
		tc.conn.Close()
	}
	return cc, err
}

// session returns a client conn with a reserved stream slot.
func (u *Upstream) session(ctx context.Context) (*http2.ClientConn, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		return nil, net.ErrClosed
	}
	live := u.conns[:0]
	var picked *http2.ClientConn
	for _, cc := range u.conns {
		st := cc.State()
		if st.Closed || st.Closing {
			continue
		}
		live = append(live, cc)
		if picked == nil && cc.ReserveNewRequest() {
			picked = cc
		}
	}
	u.conns = live
	if picked != nil {
		return picked, nil
	}
	cc, err := u.newConn(ctx, u.endpoint())
	if err != nil {
		return nil, err
	}
	u.conns = append(u.conns, cc)
	if !cc.ReserveNewRequest() {
		return nil, errors.New("new upstream session refused streams")
	}
	return cc, nil
}

func (u *Upstream) discard(cc *http2.ClientConn) {
	u.mu.Lock()
	for i, c := range u.conns {
		if c == cc {
			u.conns = append(u.conns[:i], u.conns[i+1:]...)
			break
		}
	}
	u.mu.Unlock()
	cc.Close()
}

// Dial opens a tunneled TCP connection to target ("host:port"). Passing a
// hostname rather than an IP lets the proxy resolve it, avoiding local DNS.
func (u *Upstream) Dial(ctx context.Context, target string) (net.Conn, error) {
	var lastErr error
	renewed := false
	for attempt := 0; attempt < 3; attempt++ {
		cc, err := u.session(ctx)
		if err != nil {
			return nil, err
		}
		token := *u.token.Load()
		pr, pw := io.Pipe()
		req := &http.Request{
			Method:        "CONNECT",
			URL:           &url.URL{Host: target},
			Host:          target,
			Header:        http.Header{"Proxy-Authorization": {"Bearer " + token}, "User-Agent": {netx.FirefoxUserAgent}},
			Body:          pr,
			ContentLength: -1,
		}
		req = req.WithContext(context.WithoutCancel(ctx))
		type result struct {
			resp *http.Response
			err  error
		}
		ch := make(chan result, 1)
		go func() {
			resp, err := cc.RoundTrip(req)
			ch <- result{resp, err}
		}()
		var res result
		select {
		case res = <-ch:
		case <-ctx.Done():
			pw.CloseWithError(ctx.Err())
			go func() {
				if r := <-ch; r.resp != nil {
					r.resp.Body.Close()
				}
			}()
			return nil, ctx.Err()
		}
		if res.err != nil {
			pw.Close()
			lastErr = res.err
			// A dead session: drop it and retry once on a fresh one.
			if st := cc.State(); st.Closed || st.Closing || errors.Is(res.err, http2.ErrNoCachedConn) {
				u.discard(cc)
				continue
			}
			return nil, res.err
		}
		if res.resp.StatusCode < 200 || res.resp.StatusCode > 299 {
			pw.Close()
			res.resp.Body.Close()
			status := res.resp.StatusCode
			lastErr = &RefusedError{Status: status}
			if !renewed && sessionFatal(status) && u.renewAfterRejection(ctx, status, token) {
				renewed = true
				continue
			}
			return nil, lastErr
		}
		return &streamConn{u: u, body: res.resp.Body, w: pw, target: target, app: usage.AppFromContext(ctx)}, nil
	}
	return nil, lastErr
}

// Close tears down all sessions; open streams fail.
func (u *Upstream) Close() {
	u.mu.Lock()
	u.closed = true
	conns := u.conns
	u.conns = nil
	u.mu.Unlock()
	for _, cc := range conns {
		cc.Close()
	}
}

type streamConn struct {
	u      *Upstream
	body   io.ReadCloser
	w      *io.PipeWriter
	target string
	once   sync.Once

	// Bytes not yet flushed to the per-destination usage record.
	aUp   atomic.Int64
	aDown atomic.Int64

	// The app this stream belongs to (from the dial context), for the
	// per-app breakdown; nil for the tunnel's own connections.
	app *usage.App
}

func (c *streamConn) Read(p []byte) (int, error) {
	n, err := c.body.Read(p)
	c.u.Down.Add(int64(n))
	c.account(int64(n), false)
	return n, err
}

func (c *streamConn) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.u.Up.Add(int64(n))
	c.account(int64(n), true)
	return n, err
}

const accountChunk = 32 << 10

// account buffers the stream's bytes for the usage record and flushes once
// 32 KiB has moved, so the panel stays live without locking on every byte.
func (c *streamConn) account(n int64, up bool) {
	if up {
		c.aUp.Add(n)
	} else {
		c.aDown.Add(n)
	}
	if c.aUp.Load()+c.aDown.Load() >= accountChunk {
		c.flushUsage()
	}
}

// flushUsage reports the buffered bytes for this connection's destination,
// globally and in the owning app's breakdown.
func (c *streamConn) flushUsage() {
	up := c.aUp.Swap(0)
	down := c.aDown.Swap(0)
	if up <= 0 && down <= 0 {
		return
	}
	host := usage.Normalize(c.target)
	usage.TrackHost(host, up, down)
	usage.TrackAppHost(c.app, host, up, down)
}

func (c *streamConn) CloseWrite() error { return c.w.Close() }

func (c *streamConn) Close() error {
	c.once.Do(func() {
		c.flushUsage()
		c.w.Close()
		c.body.Close()
	})
	return nil
}

type tunnelAddr string

func (a tunnelAddr) Network() string { return "tcp" }
func (a tunnelAddr) String() string  { return string(a) }

func (c *streamConn) LocalAddr() net.Addr                { return tunnelAddr("zeusvpn") }
func (c *streamConn) RemoteAddr() net.Addr               { return tunnelAddr(c.target) }
func (c *streamConn) SetDeadline(t time.Time) error      { return nil }
func (c *streamConn) SetReadDeadline(t time.Time) error  { return nil }
func (c *streamConn) SetWriteDeadline(t time.Time) error { return nil }
