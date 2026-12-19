package tunnel

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xtaci/smux"
)

// ServerConfig is everything a listening (Iran-side) tunnel needs.
type ServerConfig struct {
	Token     string
	Transport string
	BindAddr  string
	Path      string
	CertPEM   string
	KeyPEM    string
	PoolSize  int
	Mappings  []Mapping
	Logf      func(format string, args ...any)
}

// ServerStatus is the live snapshot shown in the panel.
type ServerStatus struct {
	Running      bool      `json:"running"`
	Connected    bool      `json:"connected"`
	Transport    string    `json:"transport"`
	BindAddr     string    `json:"bindAddr"`
	PoolSize     int       `json:"poolSize"`
	PooledConns  int       `json:"pooledConns"`
	ActiveConns  int64     `json:"activeConns"`
	TotalConns   int64     `json:"totalConns"`
	BytesUp      int64     `json:"bytesUp"`
	BytesDown    int64     `json:"bytesDown"`
	RTTMs        float64   `json:"rttMs"`
	LastError    string    `json:"lastError"`
	StartedAt    time.Time `json:"startedAt"`
	ListenPorts  []string  `json:"listenPorts"`
	Mappings     int       `json:"mappings"`
	ControlCount int64     `json:"-"` // reserved
}

// Server is a running listening tunnel. It owns the transport listener, the
// public port listeners and the pool of data connections dialled in by the
// remote client.
type Server struct {
	cfg      ServerConfig
	listener Listener

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu       sync.Mutex
	ctrl     *controlLink
	pool     chan net.Conn
	rawConns map[net.Conn]struct{}
	stopped  bool
	started  time.Time
	lastErr  string

	portListeners []net.Listener
	listenPorts   []string
	poolSize      int

	activeConns atomic.Int64
	totalConns  atomic.Int64
	bytesUp     atomic.Int64
	bytesDown   atomic.Int64
}

// muxConfig returns the smux settings shared by both ends of tcpmux.
func muxConfig() *smux.Config {
	cfg := smux.DefaultConfig()
	cfg.Version = 2
	cfg.KeepAliveInterval = 10 * time.Second
	cfg.KeepAliveTimeout = 30 * time.Second
	cfg.MaxFrameSize = 32768
	cfg.MaxReceiveBuffer = 8 * 1024 * 1024
	cfg.MaxStreamBuffer = 256 * 1024
	return cfg
}

// StartServer binds the transport and public port listeners, then begins
// accepting tunnel clients. It returns once everything is bound, so bind
// errors are reported synchronously.
func StartServer(cfg ServerConfig) (*Server, error) {
	if strings.TrimSpace(cfg.Token) == "" {
		return nil, errors.New("tunnel token is required")
	}
	if !ValidTransport(cfg.Transport) {
		return nil, fmt.Errorf("unsupported transport %q", cfg.Transport)
	}
	if strings.TrimSpace(cfg.BindAddr) == "" {
		cfg.BindAddr = "0.0.0.0:8080"
	}
	poolSize := cfg.PoolSize
	if poolSize <= 0 {
		poolSize = DefaultPoolSize
	}
	if poolSize > maxPoolSize {
		poolSize = maxPoolSize
	}

	listener, err := NewListener(TransportSpec{
		Transport: cfg.Transport,
		Addr:      cfg.BindAddr,
		Path:      cfg.Path,
		CertPEM:   cfg.CertPEM,
		KeyPEM:    cfg.KeyPEM,
	})
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		cfg:      cfg,
		listener: listener,
		ctx:      ctx,
		cancel:   cancel,
		pool:     make(chan net.Conn, poolSize*2),
		rawConns: make(map[net.Conn]struct{}),
		started:  time.Now(),
		poolSize: poolSize,
	}

	// Bind every public port before reporting success so a partial start can
	// never be left behind.
	for _, m := range cfg.Mappings {
		ln, err := net.Listen("tcp", m.Listen)
		if err != nil {
			s.closeListeners()
			cancel()
			return nil, fmt.Errorf("listen %s: %w", m.Listen, err)
		}
		s.portListeners = append(s.portListeners, ln)
		s.listenPorts = append(s.listenPorts, m.Listen)
	}

	s.wg.Add(1)
	go s.acceptTransportLoop()
	for i, ln := range s.portListeners {
		m := cfg.Mappings[i]
		s.wg.Add(1)
		go s.acceptUsersLoop(ln, m)
	}
	return s, nil
}

func (s *Server) logf(format string, args ...any) {
	if s.cfg.Logf != nil {
		s.cfg.Logf(format, args...)
	}
}

func (s *Server) setLastError(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	s.lastErr = err.Error()
	s.mu.Unlock()
}

func (s *Server) closeListeners() {
	for _, ln := range s.portListeners {
		_ = ln.Close()
	}
	if s.listener != nil {
		_ = s.listener.Close()
	}
}

func (s *Server) trackRaw(conn net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		_ = conn.Close()
		return false
	}
	s.rawConns[conn] = struct{}{}
	return true
}

func (s *Server) untrackRaw(conn net.Conn) {
	s.mu.Lock()
	delete(s.rawConns, conn)
	s.mu.Unlock()
}

// Stop tears down listeners, active relays, the control channel and pooled
// connections. Safe to call more than once.
func (s *Server) Stop() {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.stopped = true
	ctrl := s.ctrl
	s.ctrl = nil
	raws := make([]net.Conn, 0, len(s.rawConns))
	for c := range s.rawConns {
		raws = append(raws, c)
	}
	s.mu.Unlock()

	s.cancel()
	s.closeListeners()
	if ctrl != nil {
		ctrl.Close()
	}
	s.drainPool()
	for _, c := range raws {
		_ = c.Close()
	}

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
}

func (s *Server) acceptTransportLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			if s.ctx.Err() != nil {
				return
			}
			s.setLastError(err)
			s.logf("tunnel: transport accept: %v", err)
			select {
			case <-s.ctx.Done():
				return
			case <-time.After(200 * time.Millisecond):
			}
			continue
		}
		if s.cfg.Transport == TransportTCPMux {
			s.wg.Add(1)
			go s.serveMuxConn(conn)
		} else {
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				s.handleConn(conn)
			}()
		}
	}
}

// serveMuxConn wraps one tcpmux transport connection in an smux session and
// treats every accepted stream like an individual transport connection.
func (s *Server) serveMuxConn(raw net.Conn) {
	defer s.wg.Done()
	if !s.trackRaw(raw) {
		return
	}
	defer func() {
		s.untrackRaw(raw)
		_ = raw.Close()
	}()
	sess, err := smux.Server(raw, muxConfig())
	if err != nil {
		s.setLastError(err)
		return
	}
	for {
		stream, err := sess.AcceptStream()
		if err != nil {
			if s.ctx.Err() == nil {
				s.logf("tunnel: mux session ended: %v", err)
			}
			return
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.handleConn(stream)
		}()
	}
}

// handleConn runs the tunnel handshake on a freshly accepted connection (or
// mux stream) and routes it to either the control slot or the data pool.
func (s *Server) handleConn(conn net.Conn) {
	if !s.trackRaw(conn) {
		return
	}
	handedOff := false
	defer func() {
		s.untrackRaw(conn)
		if !handedOff {
			_ = conn.Close()
		}
	}()

	nonce, err := newServerNonce()
	if err != nil {
		return
	}
	kind, err := serverReadProof(conn, s.cfg.Token, nonce)
	if err != nil {
		s.logf("tunnel: rejected connection: %v", err)
		return
	}
	if kind == KindControl {
		link := s.installControl(conn)
		// The control slot is already swapped before the ack goes out, so any
		// data connections the client opens after seeing the ack land in the
		// new pool and are never drained by mistake.
		if err := writeAck(conn); err != nil {
			s.detachControl(link)
			return
		}
		handedOff = true // serveControl/link.Close owns the connection now
		s.serveControl(link)
		return
	}
	if err := writeAck(conn); err != nil {
		return
	}
	if s.addPooled(conn) {
		handedOff = true
	}
}

func (s *Server) installControl(conn net.Conn) *controlLink {
	link := newControlLink(conn)
	s.mu.Lock()
	old := s.ctrl
	s.ctrl = link
	s.mu.Unlock()
	// Pooled connections belong to the client session that just went away.
	s.drainPool()
	if old != nil {
		old.Close()
	}
	return link
}

// detachControl releases the control slot after a failed ack.
func (s *Server) detachControl(link *controlLink) {
	s.mu.Lock()
	if s.ctrl == link {
		s.ctrl = nil
		s.mu.Unlock()
		s.drainPool()
	} else {
		s.mu.Unlock()
	}
	link.Close()
}

func (s *Server) serveControl(link *controlLink) {
	err := link.runLoop(s.ctx, nil)
	if err != nil && s.ctx.Err() == nil {
		s.setLastError(err)
	}
	link.Close()
	s.mu.Lock()
	wasCurrent := s.ctrl == link
	if wasCurrent {
		s.ctrl = nil
	}
	s.mu.Unlock()
	if wasCurrent {
		s.drainPool()
	}
}

func (s *Server) addPooled(conn net.Conn) bool {
	s.mu.Lock()
	active := s.ctrl != nil && !s.stopped
	s.mu.Unlock()
	if !active {
		return false
	}
	select {
	case s.pool <- conn:
		return true
	default:
		return false
	}
}

func (s *Server) drainPool() {
	for {
		select {
		case c := <-s.pool:
			_ = c.Close()
		default:
			return
		}
	}
}

// askNeed nudges the client to dial one replacement data connection. It runs
// off the hot path so a briefly stalled control channel never delays a relay.
func (s *Server) askNeed() {
	s.mu.Lock()
	ctrl := s.ctrl
	s.mu.Unlock()
	if ctrl == nil {
		return
	}
	go func() { _ = ctrl.send(SigNeed) }()
}

// takePooled hands out one data connection for a new public connection,
// waiting briefly for the client to refill the pool.
func (s *Server) takePooled() (net.Conn, error) {
	select {
	case c := <-s.pool:
		s.askNeed()
		return c, nil
	default:
	}
	s.askNeed()
	timer := time.NewTimer(poolWaitTimeout)
	defer timer.Stop()
	for {
		select {
		case c := <-s.pool:
			return c, nil
		case <-timer.C:
			return nil, errors.New("tunnel is not connected or its connection pool is empty")
		case <-s.ctx.Done():
			return nil, s.ctx.Err()
		}
	}
}

func (s *Server) acceptUsersLoop(ln net.Listener, m Mapping) {
	defer s.wg.Done()
	for {
		user, err := ln.Accept()
		if err != nil {
			if s.ctx.Err() != nil {
				return
			}
			select {
			case <-s.ctx.Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
			continue
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.relayUser(user, m)
		}()
	}
}

func (s *Server) relayUser(user net.Conn, m Mapping) {
	if !s.trackRaw(user) {
		return
	}
	defer s.untrackRaw(user)
	s.totalConns.Add(1)
	s.activeConns.Add(1)
	defer s.activeConns.Add(-1)
	defer user.Close()

	data, err := s.takePooled()
	if err != nil {
		s.setLastError(err)
		return
	}
	s.trackRaw(data)
	defer s.untrackRaw(data)

	_ = data.SetWriteDeadline(time.Now().Add(dialTargetTO))
	if err := writeDest(data, m.Target); err != nil {
		_ = data.Close()
		s.setLastError(err)
		return
	}
	_ = data.SetWriteDeadline(time.Time{})

	relayConns(user, data, &s.bytesUp, &s.bytesDown)
}

// Status reports a live snapshot of the listening tunnel.
func (s *Server) Status() ServerStatus {
	s.mu.Lock()
	connected := s.ctrl != nil
	var rtt float64
	if s.ctrl != nil {
		rtt = s.ctrl.RTTMs()
	}
	lastErr := s.lastErr
	stopped := s.stopped
	s.mu.Unlock()
	ports := append([]string(nil), s.listenPorts...)
	return ServerStatus{
		Running:     !stopped,
		Connected:   connected && !stopped,
		Transport:   s.cfg.Transport,
		BindAddr:    s.cfg.BindAddr,
		PoolSize:    s.poolSize,
		PooledConns: len(s.pool),
		ActiveConns: s.activeConns.Load(),
		TotalConns:  s.totalConns.Load(),
		BytesUp:     s.bytesUp.Load(),
		BytesDown:   s.bytesDown.Load(),
		RTTMs:       rtt,
		LastError:   lastErr,
		StartedAt:   s.started,
		ListenPorts: ports,
		Mappings:    len(s.cfg.Mappings),
	}
}
