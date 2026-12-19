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

// ClientConfig is everything a dialling (kharej-side) tunnel needs.
type ClientConfig struct {
	Token       string
	Transport   string
	RemoteAddr  string
	Path        string
	Fingerprint string
	PoolSize    int
	Logf        func(format string, args ...any)
}

// ClientStatus is the live snapshot shown in the panel.
type ClientStatus struct {
	Running     bool      `json:"running"`
	Connected   bool      `json:"connected"`
	Transport   string    `json:"transport"`
	RemoteAddr  string    `json:"remoteAddr"`
	PoolSize    int       `json:"poolSize"`
	ActiveConns int64     `json:"activeConns"`
	TotalConns  int64     `json:"totalConns"`
	BytesUp     int64     `json:"bytesUp"`
	BytesDown   int64     `json:"bytesDown"`
	RTTMs       float64   `json:"rttMs"`
	LastError   string    `json:"lastError"`
	StartedAt   time.Time `json:"startedAt"`
}

// Client is a running dialling tunnel. It keeps one control channel open and
// replenishes the data connection pool whenever the server asks for more.
type Client struct {
	cfg    ClientConfig
	dialer Dialer

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu        sync.Mutex
	sess      *clientSession
	connected bool
	lastErr   string
	started   time.Time
	stopped   bool

	activeConns atomic.Int64
	totalConns  atomic.Int64
	bytesUp     atomic.Int64
	bytesDown   atomic.Int64
}

// StartClient validates the configuration and makes the first connection
// synchronously, so an unreachable server is reported to the caller. Once
// connected it keeps reconnecting in the background until Stop.
func StartClient(cfg ClientConfig) (*Client, error) {
	if strings.TrimSpace(cfg.Token) == "" {
		return nil, errors.New("tunnel token is required")
	}
	if !ValidTransport(cfg.Transport) {
		return nil, fmt.Errorf("unsupported transport %q", cfg.Transport)
	}
	poolSize := cfg.PoolSize
	if poolSize <= 0 {
		poolSize = DefaultPoolSize
	}
	if poolSize > maxPoolSize {
		poolSize = maxPoolSize
	}
	cfg.PoolSize = poolSize

	dialer, err := NewDialer(TransportSpec{
		Transport:   cfg.Transport,
		Addr:        cfg.RemoteAddr,
		Path:        cfg.Path,
		Fingerprint: cfg.Fingerprint,
	})
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	c := &Client{
		cfg:     cfg,
		dialer:  dialer,
		ctx:     ctx,
		cancel:  cancel,
		started: time.Now(),
	}
	sess, err := c.connect()
	if err != nil {
		cancel()
		return nil, err
	}
	c.mu.Lock()
	c.sess = sess
	c.connected = true
	c.mu.Unlock()

	c.wg.Add(1)
	go c.runLoop(sess)
	return c, nil
}

func (c *Client) logf(format string, args ...any) {
	if c.cfg.Logf != nil {
		c.cfg.Logf(format, args...)
	}
}

func (c *Client) setLastError(err error) {
	if err == nil {
		return
	}
	c.mu.Lock()
	c.lastErr = err.Error()
	c.mu.Unlock()
}

// connect establishes a fresh session: the control connection and its first
// batch of pooled data connections.
func (c *Client) connect() (*clientSession, error) {
	sctx, scancel := context.WithCancel(c.ctx)
	s := &clientSession{
		client: c,
		ctx:    sctx,
		cancel: scancel,
		data:   make(map[net.Conn]struct{}),
	}

	if c.cfg.Transport == TransportTCPMux {
		raw, err := c.dialer.Dial(sctx)
		if err != nil {
			scancel()
			return nil, err
		}
		muxSess, err := smux.Client(raw, muxConfig())
		if err != nil {
			_ = raw.Close()
			scancel()
			return nil, err
		}
		stream, err := muxSess.OpenStream()
		if err != nil {
			_ = muxSess.Close()
			scancel()
			return nil, err
		}
		if err := clientHandshake(stream, c.cfg.Token, KindControl); err != nil {
			_ = muxSess.Close()
			scancel()
			return nil, err
		}
		s.mux = muxSess
		s.control = newControlLink(stream)
	} else {
		conn, err := c.dialer.Dial(sctx)
		if err != nil {
			scancel()
			return nil, err
		}
		if err := clientHandshake(conn, c.cfg.Token, KindControl); err != nil {
			_ = conn.Close()
			scancel()
			return nil, err
		}
		s.control = newControlLink(conn)
	}

	for i := 0; i < c.cfg.PoolSize; i++ {
		s.spawnData()
	}
	return s, nil
}

// runLoop waits for the active session to die, then reconnects with capped
// exponential backoff until Stop is called.
func (c *Client) runLoop(sess *clientSession) {
	defer c.wg.Done()
	backoff := time.Second
	const maxBackoff = 10 * time.Second
	for {
		err := sess.wait()
		if c.ctx.Err() != nil {
			return
		}
		if err != nil {
			c.setLastError(err)
			c.logf("tunnel: session ended: %v", err)
		}
		c.mu.Lock()
		if c.sess == sess {
			c.sess = nil
			c.connected = false
		}
		c.mu.Unlock()

		for {
			timer := time.NewTimer(backoff)
			select {
			case <-c.ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			next, err := c.connect()
			if err == nil {
				backoff = time.Second
				c.mu.Lock()
				if c.stopped {
					c.mu.Unlock()
					next.close()
					return
				}
				c.sess = next
				c.connected = true
				c.mu.Unlock()
				sess = next
				break
			}
			c.setLastError(err)
			if backoff < maxBackoff {
				backoff *= 2
				if backoff > maxBackoff {
					backoff = maxBackoff
				}
			}
		}
	}
}

// Stop closes the active session and prevents further reconnects.
func (c *Client) Stop() {
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		return
	}
	c.stopped = true
	sess := c.sess
	c.sess = nil
	c.connected = false
	c.mu.Unlock()

	c.cancel()
	if sess != nil {
		sess.close()
	}
	done := make(chan struct{})
	go func() {
		c.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
}

// clientSession is one connected incarnation of a dialling tunnel.
type clientSession struct {
	client  *Client
	ctx     context.Context
	cancel  context.CancelFunc
	control *controlLink
	mux     *smux.Session

	mu       sync.Mutex
	data     map[net.Conn]struct{}
	closed   bool
	pending  atomic.Int32
	closeOne sync.Once
}

// wait runs the control loop and blocks until the session fails or is closed.
// It always tears down the session resources before returning.
func (s *clientSession) wait() error {
	// Replenish a little while after startup in case the server consumed
	// connections before the control loop started watching.
	err := s.control.runLoop(s.ctx, s.spawnData)
	s.close()
	return err
}

func (s *clientSession) close() {
	s.closeOne.Do(func() {
		s.cancel()
		if s.control != nil {
			s.control.Close()
		}
		if s.mux != nil {
			_ = s.mux.Close()
		}
		s.mu.Lock()
		s.closed = true
		conns := make([]net.Conn, 0, len(s.data))
		for c := range s.data {
			conns = append(conns, c)
		}
		s.mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
}

func (s *clientSession) trackData(conn net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.ctx.Err() != nil {
		return false
	}
	s.data[conn] = struct{}{}
	return true
}

func (s *clientSession) untrackData(conn net.Conn) {
	s.mu.Lock()
	delete(s.data, conn)
	s.mu.Unlock()
}

// spawnData opens one replacement data connection in the background. Failures
// are retried a few times with a short delay without blocking the control loop.
func (s *clientSession) spawnData() {
	if s.ctx.Err() != nil {
		return
	}
	// Never let a misbehaving peer drive unbounded concurrent dials.
	if s.pending.Add(1) > int32(s.client.cfg.PoolSize*2+4) {
		s.pending.Add(-1)
		return
	}
	go func() {
		defer s.pending.Add(-1)
		conn, err := s.openDataConn()
		if err != nil {
			if s.ctx.Err() == nil {
				s.client.setLastError(err)
				s.retrySpawn()
			}
			return
		}
		if !s.trackData(conn) {
			_ = conn.Close()
			return
		}
		go s.serveData(conn)
	}()
}

func (s *clientSession) retrySpawn() {
	time.AfterFunc(500*time.Millisecond, func() {
		if s.ctx.Err() == nil {
			s.spawnData()
		}
	})
}

func (s *clientSession) openDataConn() (net.Conn, error) {
	var conn net.Conn
	var err error
	if s.mux != nil {
		var stream *smux.Stream
		stream, err = s.mux.OpenStream()
		if err == nil {
			conn = stream
		}
	} else {
		conn, err = s.client.dialer.Dial(s.ctx)
	}
	if err != nil {
		return nil, err
	}
	if err := clientHandshake(conn, s.client.cfg.Token, KindData); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

// serveData waits for the server to tell it which target to dial, then relays
// that connection until either side closes.
func (s *clientSession) serveData(conn net.Conn) {
	defer func() {
		s.untrackData(conn)
		_ = conn.Close()
	}()
	dest, err := readDest(conn)
	if err != nil {
		return
	}
	target, err := net.DialTimeout("tcp", dest, dialTargetTO)
	if err != nil {
		s.client.setLastError(fmt.Errorf("dial %s: %w", dest, err))
		return
	}
	c := s.client
	c.totalConns.Add(1)
	c.activeConns.Add(1)
	defer c.activeConns.Add(-1)
	defer target.Close()
	relayConns(conn, target, &c.bytesUp, &c.bytesDown)
}

// Status reports a live snapshot of the dialling tunnel.
func (c *Client) Status() ClientStatus {
	c.mu.Lock()
	connected := c.connected && !c.stopped
	var rtt float64
	sess := c.sess
	if sess != nil && sess.control != nil {
		rtt = sess.control.RTTMs()
	}
	lastErr := c.lastErr
	stopped := c.stopped
	c.mu.Unlock()
	return ClientStatus{
		Running:     !stopped,
		Connected:   connected,
		Transport:   c.cfg.Transport,
		RemoteAddr:  c.cfg.RemoteAddr,
		PoolSize:    c.cfg.PoolSize,
		ActiveConns: c.activeConns.Load(),
		TotalConns:  c.totalConns.Load(),
		BytesUp:     c.bytesUp.Load(),
		BytesDown:   c.bytesDown.Load(),
		RTTMs:       rtt,
		LastError:   lastErr,
		StartedAt:   c.started,
	}
}
