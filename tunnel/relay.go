package tunnel

import (
	"io"
	"net"
	"sync/atomic"
)

type countWriter struct {
	w io.Writer
	c *atomic.Int64
}

func (cw *countWriter) Write(p []byte) (int, error) {
	n, err := cw.w.Write(p)
	if n > 0 && cw.c != nil {
		cw.c.Add(int64(n))
	}
	return n, err
}

type closeWriter interface {
	CloseWrite() error
}

// relayConns copies bytes in both directions between a and b. bytesAB counts
// bytes copied from a to b and bytesBA from b to a. When one direction ends,
// the destination's write side is half-closed where the connection type
// supports it; both connections are closed once both directions finish.
func relayConns(a, b net.Conn, bytesAB, bytesBA *atomic.Int64) {
	done := make(chan struct{}, 2)
	copyDir := func(dst, src net.Conn, counter *atomic.Int64) {
		buf := make([]byte, relayBufferBytes)
		_, _ = io.CopyBuffer(&countWriter{w: dst, c: counter}, src, buf)
		if cw, ok := dst.(closeWriter); ok {
			_ = cw.CloseWrite()
		} else {
			_ = dst.Close()
		}
		done <- struct{}{}
	}
	go copyDir(b, a, bytesAB)
	go copyDir(a, b, bytesBA)
	<-done
	<-done
	_ = a.Close()
	_ = b.Close()
}
