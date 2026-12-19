package tunnel

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// controlLink carries the one-byte control signals over a connected stream
// (TLS/TCP/WebSocket/KCP for pool transports, an smux stream for tcpmux).
type controlLink struct {
	conn net.Conn

	wmu       sync.Mutex
	pongCh    chan struct{}
	lastSent  atomic.Int64 // unix nano of the last SigPing we sent
	rttMs     atomic.Int64
	closeOnce sync.Once
	done      chan struct{}
}

func newControlLink(conn net.Conn) *controlLink {
	return &controlLink{
		conn:   conn,
		pongCh: make(chan struct{}, 1),
		done:   make(chan struct{}),
	}
}

func (c *controlLink) send(sig byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if sig == SigPing {
		c.lastSent.Store(time.Now().UnixNano())
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(controlWriteTO))
	_, err := c.conn.Write([]byte{sig})
	_ = c.conn.SetWriteDeadline(time.Time{})
	return err
}

// Close tears the link down. Safe to call multiple times.
func (c *controlLink) Close() {
	c.closeOnce.Do(func() {
		close(c.done)
		_ = c.conn.Close()
	})
}

// RTTMs reports the most recent round-trip time measured over the control link.
func (c *controlLink) RTTMs() float64 {
	return float64(c.rttMs.Load()) / 1000.0
}

// runLoop reads signals and sends a heartbeat every controlPingEvery until the
// context ends, the peer goes away or the connection fails. onNeed is invoked
// (from the reader goroutine, never blocking) whenever the server asks for
// more pooled connections.
func (c *controlLink) runLoop(ctx context.Context, onNeed func()) error {
	readErr := make(chan error, 1)
	go func() {
		var b [1]byte
		for {
			_ = c.conn.SetReadDeadline(time.Now().Add(controlIdleTO))
			if _, err := io.ReadFull(c.conn, b[:]); err != nil {
				readErr <- err
				return
			}
			switch b[0] {
			case SigPing:
				if err := c.send(SigPong); err != nil {
					readErr <- err
					return
				}
			case SigPong:
				if sent := c.lastSent.Load(); sent > 0 {
					rtt := time.Since(time.Unix(0, sent))
					if rtt > 0 && rtt < time.Minute {
						c.rttMs.Store(rtt.Microseconds())
					}
				}
				select {
				case c.pongCh <- struct{}{}:
				default:
				}
			case SigNeed:
				if onNeed != nil {
					onNeed()
				}
			case SigBye:
				readErr <- errors.New("tunnel peer closed the control channel")
				return
			}
		}
	}()

	ticker := time.NewTicker(controlPingEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.done:
			return net.ErrClosed
		case err := <-readErr:
			return err
		case <-ticker.C:
			if err := c.send(SigPing); err != nil {
				return err
			}
		}
	}
}

// Ping measures one control-channel round trip immediately.
func (c *controlLink) Ping(ctx context.Context, timeout time.Duration) (time.Duration, error) {
	// Drain a stale pong so the wait below belongs to this probe.
	select {
	case <-c.pongCh:
	default:
	}
	start := time.Now()
	if err := c.send(SigPing); err != nil {
		return 0, err
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-c.pongCh:
		return time.Since(start), nil
	case <-timer.C:
		return 0, errors.New("tunnel control ping timed out")
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-c.done:
		return 0, net.ErrClosed
	}
}
