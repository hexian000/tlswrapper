// tlswrapper (c) 2021-2026 He Xian <hexian000@outlook.com>
// This code is licensed under MIT license (see LICENSE for details)

package h3mux

import (
	"context"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/qlogwriter"

	"github.com/hexian000/tlswrapper/v4/mux"
	"github.com/hexian000/tlswrapper/v4/mux/identity"
)

// verifyPeerIdentity enforces cfg.VerifyIdentity: a peer that claims a non-empty
// identity must present a certificate naming it with a "tlswrapper:<identity>"
// URI SAN. The QUIC/TLS handshake is complete once conn is held, so its verified
// peer certificates are available here.
func verifyPeerIdentity(cfg *Config, peerID string, conn *quic.Conn) error {
	if !cfg.VerifyIdentity {
		return nil
	}
	peerCerts := conn.ConnectionState().TLS.PeerCertificates
	if err := identity.VerifyPeer(true, peerID, peerCerts); err != nil {
		return fmt.Errorf("%w: %v", ErrHandshakeFailed, err)
	}
	return nil
}

// wireMetricsKey is the context key under which ListenMux's ConnContext stores
// the per-connection *mux.SessionMetrics consumed by the wire tracer and by
// serverHandshake (via conn.Context()).
type wireMetricsKey struct{}

// sessionMetricsFromConn returns the metrics attached to conn's context by
// ListenMux, or nil when the connection was not created through ListenMux.
func sessionMetricsFromConn(conn *quic.Conn) *mux.SessionMetrics {
	m, _ := conn.Context().Value(wireMetricsKey{}).(*mux.SessionMetrics)
	return m
}

// Dial establishes a new QUIC connection to addr and performs the h3mux
// client-side handshake.  The returned Session is ready to use.
//
// addr must be a host:port string resolvable as a UDP address.
// cfg.TLSConfig must not be nil; the h3mux ALPN is added automatically.
func Dial(ctx context.Context, addr string, cfg *Config) (mux.Session, error) {
	cfg = cfg.currentLossyMux()
	// The session metrics are allocated up front so the wire tracer can count
	// packet bytes from the very first handshake packet.
	metrics := &mux.SessionMetrics{}
	qcfg := cfg.quicConfig()
	qcfg.Tracer = func(context.Context, bool, quic.ConnectionID) qlogwriter.Trace {
		return newWireTrace(metrics)
	}
	conn, err := quic.DialAddr(ctx, addr, cfg.tlsClientConfig(), qcfg)
	if err != nil {
		return nil, fmt.Errorf("h3mux dial %s: %w", addr, err)
	}
	return clientHandshake(ctx, conn, cfg, metrics)
}

// NewSession wraps an already-established QUIC connection (server side) and
// performs the h3mux server-side handshake.  The returned Session is ready to use.
//
// conn is typically obtained from quic.Listener.Accept.
func NewSession(ctx context.Context, conn *quic.Conn, cfg *Config) (mux.Session, error) {
	return serverHandshake(ctx, conn, cfg)
}

// applyHandshakeDeadline bounds blocking reads/writes on the control stream
// by the context deadline, so a peer that opens the control stream but never
// completes the hello exchange cannot park the handshake goroutine forever.
// The deadline is cleared by the caller after a successful handshake.
func applyHandshakeDeadline(ctx context.Context, ctrl *quic.Stream) {
	if deadline, ok := ctx.Deadline(); ok {
		_ = ctrl.SetDeadline(deadline)
	}
}

// clientHandshake opens the control stream, runs the client handshake, and
// returns an h3Session.
func clientHandshake(ctx context.Context, conn *quic.Conn, cfg *Config, metrics *mux.SessionMetrics) (mux.Session, error) {
	ctrl, err := conn.OpenStreamSync(ctx)
	if err != nil {
		_ = conn.CloseWithError(0, "handshake failed")
		return nil, fmt.Errorf("%w: open control stream: %v", ErrHandshakeFailed, err)
	}
	applyHandshakeDeadline(ctx, ctrl)
	peerID, peerRejectsOpen, peerLossyMux, err := doClientHandshake(ctrl, cfg.LocalID, cfg.RejectInbound, cfg.LossyMux)
	if err != nil {
		_ = conn.CloseWithError(0, "handshake failed")
		return nil, err
	}
	if err := verifyPeerIdentity(cfg, peerID, conn); err != nil {
		_ = conn.CloseWithError(0, "identity not verified")
		return nil, err
	}
	_ = ctrl.SetDeadline(time.Time{})
	return newH3Session(conn, ctrl, peerID, peerRejectsOpen, peerLossyMux, true, cfg, metrics), nil
}

// serverHandshake accepts the control stream, runs the server handshake, and
// returns an h3Session.
func serverHandshake(ctx context.Context, conn *quic.Conn, cfg *Config) (mux.Session, error) {
	cfg = cfg.currentLossyMux()
	ctrl, err := conn.AcceptStream(ctx)
	if err != nil {
		_ = conn.CloseWithError(0, "handshake failed")
		return nil, fmt.Errorf("%w: accept control stream: %v", ErrHandshakeFailed, err)
	}
	applyHandshakeDeadline(ctx, ctrl)
	peerID, peerRejectsOpen, peerLossyMux, err := doServerHandshake(ctrl, cfg.LocalID, cfg.RejectInbound, cfg.LossyMux)
	if err != nil {
		_ = conn.CloseWithError(0, "handshake failed")
		return nil, err
	}
	if err := verifyPeerIdentity(cfg, peerID, conn); err != nil {
		_ = conn.CloseWithError(0, "identity not verified")
		return nil, err
	}
	_ = ctrl.SetDeadline(time.Time{})
	return newH3Session(conn, ctrl, peerID, peerRejectsOpen, peerLossyMux, false, cfg, sessionMetricsFromConn(conn)), nil
}

// Listen creates a QUIC listener on addr using the h3mux server TLS config
// (with SNI and ALPN applied) and the QUIC config derived from cfg.
// The caller is responsible for accepting connections and passing them to
// NewSession.
func Listen(addr string, cfg *Config) (*quic.Listener, error) {
	return quic.ListenAddr(addr, cfg.tlsServerConfig(), cfg.quicConfig())
}

// H3Mux wraps a Config and exposes Dial / NewSession as methods.
// Useful when you want to keep the Config alongside the mux factory.
type H3Mux struct {
	cfg *Config
}

// New creates a new H3Mux with the given config.
func New(cfg *Config) *H3Mux {
	return &H3Mux{cfg: cfg}
}

// Dial is equivalent to the package-level Dial function.
func (h *H3Mux) Dial(ctx context.Context, addr string) (mux.Session, error) {
	return Dial(ctx, addr, h.cfg)
}

// NewSession is equivalent to the package-level NewSession function.
func (h *H3Mux) NewSession(ctx context.Context, conn *quic.Conn) (mux.Session, error) {
	return NewSession(ctx, conn, h.cfg)
}

// H3Listener accepts inbound mux sessions over QUIC.
// It wraps a quic.Listener and upgrades each accepted QUIC connection with
// the h3mux server-side handshake.
type H3Listener struct {
	l   *quic.Listener
	cfg *Config
	// tr and pconn are set when the listener was created by ListenMux; they
	// are owned by the listener and closed together with it. Accepted
	// connections are tracked in conns so Close can terminate them with a
	// CONNECTION_CLOSE frame before the transport teardown would otherwise
	// destroy them silently, leaving peers to detect the loss by timeout.
	tr    *quic.Transport
	pconn net.PacketConn
	mu    sync.Mutex
	conns map[*quic.Conn]struct{}
}

// NewListener wraps l as a mux.Listener that upgrades each accepted QUIC
// connection using the h3mux server-side handshake with cfg.
// Listeners created this way report zero wire-length metrics; use ListenMux
// to get per-session wire byte accounting.
func NewListener(l *quic.Listener, cfg *Config) *H3Listener {
	return &H3Listener{l: l, cfg: cfg}
}

// ListenMux listens for QUIC connections on addr and returns a mux.Listener.
// It owns its UDP socket and QUIC transport so that each accepted connection
// carries per-session wire-byte metrics: ConnContext attaches a fresh
// SessionMetrics to the connection context and the wire tracer accumulates
// QUIC packet sizes into it.
func ListenMux(addr string, cfg *Config) (*H3Listener, error) {
	udpAddr, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		return nil, err
	}
	pconn, err := net.ListenUDP("udp", udpAddr)
	if err != nil {
		return nil, err
	}
	tr := &quic.Transport{
		Conn: pconn,
		ConnContext: func(ctx context.Context, _ *quic.ClientInfo) (context.Context, error) {
			return context.WithValue(ctx, wireMetricsKey{}, &mux.SessionMetrics{}), nil
		},
	}
	qcfg := cfg.quicConfig()
	qcfg.Tracer = func(ctx context.Context, _ bool, _ quic.ConnectionID) qlogwriter.Trace {
		if m, ok := ctx.Value(wireMetricsKey{}).(*mux.SessionMetrics); ok {
			return newWireTrace(m)
		}
		return nil
	}
	l, err := tr.Listen(cfg.tlsServerConfig(), qcfg)
	if err != nil {
		_ = tr.Close()
		_ = pconn.Close()
		return nil, err
	}
	return &H3Listener{l: l, cfg: cfg, tr: tr, pconn: pconn, conns: make(map[*quic.Conn]struct{})}, nil
}

// trackConn registers an accepted connection until its context ends.
func (l *H3Listener) trackConn(conn *quic.Conn) {
	l.mu.Lock()
	l.conns[conn] = struct{}{}
	l.mu.Unlock()
	go func() {
		<-conn.Context().Done()
		l.mu.Lock()
		delete(l.conns, conn)
		l.mu.Unlock()
	}()
}

// compile-time interface checks.
var (
	_ mux.Dialer   = (*H3Mux)(nil)
	_ mux.Listener = (*H3Listener)(nil)
)

// h3InboundSession holds an accepted QUIC connection (QUIC/TLS established)
// before the h3mux application-level handshake has been completed.
// It implements mux.Session: Handshake(ctx) runs the h3mux control-stream
// setup; all other stream-level methods call Handshake implicitly using
// context.Background() when called before an explicit Handshake, matching
// the crypto/tls.Conn behaviour.
type h3InboundSession struct {
	conn *quic.Conn
	cfg  *Config

	mu            sync.Mutex
	handshakeDone atomic.Bool // set true AFTER ss/handshakeErr are stored
	ss            mux.Session
	handshakeErr  error
}

// compile-time check that h3InboundSession implements mux.Session.
var _ mux.Session = (*h3InboundSession)(nil)

// doHandshake performs the h3mux server-side handshake exactly once.
// The mutex is held for the entire handshake duration, matching crypto/tls.Conn.
func (s *h3InboundSession) doHandshake(ctx context.Context) error {
	if s.handshakeDone.Load() {
		return s.handshakeErr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.handshakeDone.Load() {
		return s.handshakeErr
	}
	ss, err := serverHandshake(ctx, s.conn, s.cfg)
	if err != nil {
		s.handshakeErr = err
		s.handshakeDone.Store(true)
		return err
	}
	s.ss = ss
	s.handshakeDone.Store(true)
	return nil
}

func (s *h3InboundSession) Handshake(ctx context.Context) error {
	return s.doHandshake(ctx)
}

// delegate returns the ready session, running an implicit handshake if needed.
func (s *h3InboundSession) delegate() (mux.Session, error) {
	if err := s.doHandshake(context.Background()); err != nil {
		return nil, err
	}
	return s.ss, nil // safe: ss is stored before handshakeDone is set
}

func (s *h3InboundSession) Open(ctx context.Context) (net.Conn, error) {
	ss, err := s.delegate()
	if err != nil {
		return nil, err
	}
	return ss.Open(ctx)
}

func (s *h3InboundSession) Accept() (net.Conn, error) {
	ss, err := s.delegate()
	if err != nil {
		return nil, err
	}
	return ss.Accept()
}

func (s *h3InboundSession) Close() error {
	if s.handshakeDone.Load() {
		if s.ss != nil {
			return s.ss.Close()
		}
		return nil // handshake already failed; conn was closed in serverHandshake
	}
	return s.conn.CloseWithError(0, "handshake cancelled")
}

func (s *h3InboundSession) IsClosed() bool {
	if s.handshakeDone.Load() && s.ss != nil {
		return s.ss.IsClosed()
	}
	return false
}

func (s *h3InboundSession) CloseChan() <-chan struct{} {
	if s.handshakeDone.Load() && s.ss != nil {
		return s.ss.CloseChan()
	}
	return nil
}

func (s *h3InboundSession) IdleChan() <-chan struct{} {
	if s.handshakeDone.Load() && s.ss != nil {
		return s.ss.IdleChan()
	}
	return nil
}

func (s *h3InboundSession) Stats() *mux.SessionMetrics {
	if s.handshakeDone.Load() && s.ss != nil {
		return s.ss.Stats()
	}
	return nil
}

func (s *h3InboundSession) PeerIdentity() string {
	if s.handshakeDone.Load() && s.ss != nil {
		return s.ss.PeerIdentity()
	}
	return ""
}

func (s *h3InboundSession) LocalAddr() net.Addr {
	if s.handshakeDone.Load() && s.ss != nil {
		return s.ss.LocalAddr()
	}
	return s.conn.LocalAddr()
}

func (s *h3InboundSession) RemoteAddr() net.Addr {
	if s.handshakeDone.Load() && s.ss != nil {
		return s.ss.RemoteAddr()
	}
	return s.conn.RemoteAddr()
}

// Accept waits for a new QUIC connection (including QUIC/TLS negotiation) and
// returns a Session whose Handshake performs the h3mux control-stream setup.
// Accept blocks until a connection arrives or the listener is closed.
func (l *H3Listener) Accept() (mux.Session, error) {
	conn, err := l.l.Accept(context.Background())
	if err != nil {
		return nil, err
	}
	if l.tr != nil {
		l.trackConn(conn)
	}
	return &h3InboundSession{conn: conn, cfg: l.cfg}, nil
}

// Addr returns the listener's local network address.
func (l *H3Listener) Addr() net.Addr { return l.l.Addr() }

// Close closes the underlying QUIC listener and, when created by ListenMux,
// the owned transport and UDP socket. Accepted connections are first closed
// with a CONNECTION_CLOSE frame so peers learn of the termination immediately;
// Transport.Close alone would destroy them silently and peers would only
// notice via loss detection timeouts.
func (l *H3Listener) Close() error {
	err := l.l.Close()
	if l.tr != nil {
		l.mu.Lock()
		conns := make([]*quic.Conn, 0, len(l.conns))
		for conn := range l.conns {
			conns = append(conns, conn)
		}
		l.mu.Unlock()
		for _, conn := range conns {
			_ = conn.CloseWithError(0, "listener closed")
		}
		_ = l.tr.Close()
	}
	if l.pconn != nil {
		_ = l.pconn.Close()
	}
	return err
}

func (s *h3InboundSession) Datagrams() *mux.DatagramChannel {
	if s.handshakeDone.Load() && s.ss != nil {
		if ds, ok := s.ss.(mux.DatagramSession); ok {
			return ds.Datagrams()
		}
	}
	return nil
}
