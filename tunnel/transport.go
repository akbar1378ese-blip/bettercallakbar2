package tunnel

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/xtaci/kcp-go/v5"
)

// Listener accepts transport connections that still need the tunnel's own
// control/data handshake. TLS-backed transports wrap the raw socket in TLS
// before handing it out (the handshake itself completes on first I/O).
type Listener interface {
	Accept() (net.Conn, error)
	Close() error
	Addr() net.Addr
}

// Dialer opens new transport connections to a tunnel server.
type Dialer interface {
	Dial(ctx context.Context) (net.Conn, error)
}

// TransportSpec describes one end of a transport.
type TransportSpec struct {
	Transport   string
	Addr        string
	Path        string
	CertPEM     string
	KeyPEM      string
	Fingerprint string
}

// NewListener builds the listener for a server tunnel.
func NewListener(spec TransportSpec) (Listener, error) {
	if !ValidTransport(spec.Transport) {
		return nil, fmt.Errorf("unsupported transport %q", spec.Transport)
	}
	path := NormalizePath(spec.Path)

	switch spec.Transport {
	case TransportTCP, TransportTCPMux:
		tlsCfg, err := ServerTLSConfig(spec.CertPEM, spec.KeyPEM)
		if err != nil {
			return nil, err
		}
		raw, err := net.Listen("tcp", spec.Addr)
		if err != nil {
			return nil, err
		}
		return tls.NewListener(raw, tlsCfg), nil

	case TransportUDP:
		tlsCfg, err := ServerTLSConfig(spec.CertPEM, spec.KeyPEM)
		if err != nil {
			return nil, err
		}
		raw, err := kcp.ListenWithOptions(spec.Addr, nil, 0, 0)
		if err != nil {
			return nil, err
		}
		return &kcpTLSListener{Listener: raw, tlsCfg: tlsCfg}, nil

	case TransportWS, TransportWSS:
		var tlsCfg *tls.Config
		if spec.Transport == TransportWSS {
			var err error
			tlsCfg, err = ServerTLSConfig(spec.CertPEM, spec.KeyPEM)
			if err != nil {
				return nil, err
			}
		}
		raw, err := net.Listen("tcp", spec.Addr)
		if err != nil {
			return nil, err
		}
		return newWSListener(raw, path, tlsCfg)
	}
	return nil, fmt.Errorf("unsupported transport %q", spec.Transport)
}

// NewDialer builds the dialler for a client tunnel.
func NewDialer(spec TransportSpec) (Dialer, error) {
	if !ValidTransport(spec.Transport) {
		return nil, fmt.Errorf("unsupported transport %q", spec.Transport)
	}
	if strings.TrimSpace(spec.Addr) == "" {
		return nil, errors.New("remote address is required")
	}
	path := NormalizePath(spec.Path)
	d := &dialer{spec: spec, path: path}
	if IsTLSTransport(spec.Transport) {
		tlsCfg, err := ClientTLSConfig(spec.Fingerprint)
		if err != nil {
			return nil, err
		}
		d.tlsCfg = tlsCfg
	}
	d.dialTCP = func(ctx context.Context) (net.Conn, error) {
		nd := &net.Dialer{Timeout: handshakeTimeout, KeepAlive: 30 * time.Second}
		return nd.DialContext(ctx, "tcp", spec.Addr)
	}
	return d, nil
}

type dialer struct {
	spec    TransportSpec
	path    string
	tlsCfg  *tls.Config
	dialTCP func(ctx context.Context) (net.Conn, error)
}

func (d *dialer) Dial(ctx context.Context) (net.Conn, error) {
	switch d.spec.Transport {
	case TransportTCP, TransportTCPMux:
		conn, err := d.dialTCP(ctx)
		if err != nil {
			return nil, err
		}
		return tls.Client(conn, d.tlsCfg), nil

	case TransportUDP:
		type result struct {
			conn net.Conn
			err  error
		}
		ch := make(chan result, 1)
		go func() {
			conn, err := kcp.DialWithOptions(d.spec.Addr, nil, 0, 0)
			if err == nil && conn != nil {
				tuneKCP(conn)
			}
			ch <- result{conn: conn, err: err}
		}()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case r := <-ch:
			if r.err != nil {
				return nil, r.err
			}
			return tls.Client(r.conn, d.tlsCfg), nil
		}

	case TransportWS, TransportWSS:
		scheme := "ws"
		if d.spec.Transport == TransportWSS {
			scheme = "wss"
		}
		u := url.URL{Scheme: scheme, Host: d.spec.Addr, Path: d.path}
		hd := websocket.Dialer{
			HandshakeTimeout: handshakeTimeout,
			ReadBufferSize:   64 * 1024,
			WriteBufferSize:  64 * 1024,
		}
		if d.spec.Transport == TransportWSS {
			hd.TLSClientConfig = d.tlsCfg
		}
		ws, _, err := hd.DialContext(ctx, u.String(), nil)
		if err != nil {
			return nil, err
		}
		ws.SetReadLimit(0)
		return newWSConn(ws), nil
	}
	return nil, fmt.Errorf("unsupported transport %q", d.spec.Transport)
}

func tuneKCP(s *kcp.UDPSession) {
	s.SetStreamMode(true)
	s.SetNoDelay(1, 10, 2, 1)
	s.SetWindowSize(1024, 1024)
	s.SetMtu(1350)
	s.SetACKNoDelay(true)
	_ = s.SetReadBuffer(4 * 1024 * 1024)
	_ = s.SetWriteBuffer(4 * 1024 * 1024)
}

type kcpTLSListener struct {
	*kcp.Listener
	tlsCfg *tls.Config
}

func (l *kcpTLSListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if ks, ok := conn.(*kcp.UDPSession); ok {
		tuneKCP(ks)
	}
	return tls.Server(conn, l.tlsCfg), nil
}

// wsConn adapts a gorilla WebSocket connection to net.Conn. Every Write is one
// binary message; the reader stitches messages into a byte stream. An empty
// binary message is the half-close signal (CloseWrite) and reads as io.EOF.
type wsConn struct {
	c   *websocket.Conn
	rmu sync.Mutex
	r   io.Reader
	eof bool
	wmu sync.Mutex
}

func newWSConn(c *websocket.Conn) *wsConn {
	return &wsConn{c: c}
}

func (w *wsConn) Read(p []byte) (int, error) {
	w.rmu.Lock()
	defer w.rmu.Unlock()
	for {
		if w.r != nil {
			n, err := w.r.Read(p)
			if err == io.EOF {
				w.r = nil
				if n > 0 {
					return n, nil
				}
				continue
			}
			if err != nil {
				return n, err
			}
			return n, nil
		}
		if w.eof {
			return 0, io.EOF
		}
		mt, r, err := w.c.NextReader()
		if err != nil {
			return 0, normalizeWSReadErr(err)
		}
		if mt != websocket.BinaryMessage {
			continue
		}
		var first [1]byte
		n, rerr := r.Read(first[:])
		if n == 0 {
			if rerr == io.EOF {
				// Zero-length binary message: peer half-closed its write side.
				w.eof = true
				return 0, io.EOF
			}
			if rerr != nil {
				return 0, rerr
			}
			continue
		}
		w.r = io.MultiReader(bytes.NewReader(first[:n]), r)
	}
}

func normalizeWSReadErr(err error) error {
	if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseAbnormalClosure, websocket.CloseNoStatusReceived) {
		return io.EOF
	}
	if strings.Contains(err.Error(), "use of closed network connection") {
		return net.ErrClosed
	}
	return err
}

func (w *wsConn) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	w.wmu.Lock()
	defer w.wmu.Unlock()
	if err := w.c.WriteMessage(websocket.BinaryMessage, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// CloseWrite half-closes the write direction by sending an empty message.
func (w *wsConn) CloseWrite() error {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	return w.c.WriteMessage(websocket.BinaryMessage, []byte{})
}

func (w *wsConn) Close() error { return w.c.Close() }

func (w *wsConn) LocalAddr() net.Addr  { return w.c.LocalAddr() }
func (w *wsConn) RemoteAddr() net.Addr { return w.c.RemoteAddr() }

func (w *wsConn) SetDeadline(t time.Time) error {
	if err := w.c.SetReadDeadline(t); err != nil {
		return err
	}
	return w.c.SetWriteDeadline(t)
}

func (w *wsConn) SetReadDeadline(t time.Time) error  { return w.c.SetReadDeadline(t) }
func (w *wsConn) SetWriteDeadline(t time.Time) error { return w.c.SetWriteDeadline(t) }

// wsServerListener turns HTTP WebSocket upgrades on one path into net.Conns.
type wsServerListener struct {
	conns  chan net.Conn
	addr   net.Addr
	done   chan struct{}
	once   sync.Once
	raw    net.Listener
	server *http.Server
}

func newWSListener(raw net.Listener, path string, tlsCfg *tls.Config) (Listener, error) {
	l := &wsServerListener{
		conns: make(chan net.Conn, 128),
		addr:  raw.Addr(),
		done:  make(chan struct{}),
		raw:   raw,
	}
	upgrader := websocket.Upgrader{
		ReadBufferSize:  64 * 1024,
		WriteBufferSize: 64 * 1024,
		CheckOrigin:     func(*http.Request) bool { return true },
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			http.NotFound(w, r)
			return
		}
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		ws.SetReadLimit(0)
		conn := newWSConn(ws)
		select {
		case l.conns <- conn:
		case <-l.done:
			_ = ws.Close()
		}
	})
	l.server = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	serveLn := raw
	if tlsCfg != nil {
		serveLn = tls.NewListener(raw, tlsCfg)
	}
	go func() {
		_ = l.server.Serve(serveLn)
		l.once.Do(func() { close(l.done) })
	}()
	return l, nil
}

func (l *wsServerListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *wsServerListener) Close() error {
	l.once.Do(func() { close(l.done) })
	_ = l.raw.Close()
	_ = l.server.Close()
	return nil
}

func (l *wsServerListener) Addr() net.Addr { return l.addr }
