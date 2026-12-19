package tunnel

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func TestParseMappings(t *testing.T) {
	ms, err := ParseMappings([]string{"443=8443, 10000-10002=20000-20002", "127.0.0.1:5000=[::1]:6000\n9000"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := []Mapping{
		{Raw: "443=8443", Listen: ":443", Target: "127.0.0.1:8443"},
		{Raw: "10000-10002=20000-20002", Listen: ":10000", Target: "127.0.0.1:20000"},
		{Raw: "10000-10002=20000-20002", Listen: ":10001", Target: "127.0.0.1:20001"},
		{Raw: "10000-10002=20000-20002", Listen: ":10002", Target: "127.0.0.1:20002"},
		{Raw: "127.0.0.1:5000=[::1]:6000", Listen: "127.0.0.1:5000", Target: "[::1]:6000"},
		{Raw: "9000", Listen: ":9000", Target: "127.0.0.1:9000"},
	}
	if len(ms) != len(want) {
		t.Fatalf("got %d mappings, want %d: %+v", len(ms), len(want), ms)
	}
	for i := range want {
		if ms[i] != want[i] {
			t.Errorf("mapping %d = %+v, want %+v", i, ms[i], want[i])
		}
	}
	if _, err := ParseMappings([]string{"70000"}); err == nil {
		t.Error("expected out-of-range port to fail")
	}
	if _, err := ParseMappings([]string{"100-102=200-201"}); err == nil {
		t.Error("expected mismatched range sizes to fail")
	}
	if _, err := ParseMappings([]string{"443=8443", "443=9443"}); err == nil {
		t.Error("expected duplicate listen port to fail")
	}
}

func freeTCPAddr(t *testing.T) (string, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return addr, port
}

func freeUDPAddr(t *testing.T) (string, int) {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen udp: %v", err)
	}
	addr := pc.LocalAddr().String()
	port := pc.LocalAddr().(*net.UDPAddr).Port
	_ = pc.Close()
	return addr, port
}

func startEcho(t *testing.T) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("echo listen: %v", err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	return ln.Addr().String(), func() { _ = ln.Close() }
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestEndToEndTransports(t *testing.T) {
	echoAddr, stopEcho := startEcho(t)
	defer stopEcho()

	for _, tr := range []string{TransportTCP, TransportTCPMux, TransportWS, TransportWSS, TransportUDP} {
		tr := tr
		t.Run(tr, func(t *testing.T) {
			certPEM, keyPEM, fp, err := GenerateCertificate()
			if err != nil {
				t.Fatalf("cert: %v", err)
			}
			var bindAddr string
			if tr == TransportUDP {
				bindAddr, _ = freeUDPAddr(t)
			} else {
				bindAddr, _ = freeTCPAddr(t)
			}
			_, mapPort := freeTCPAddr(t)
			mappings, err := ParseMappings([]string{fmt.Sprintf("127.0.0.1:%d=%s", mapPort, echoAddr)})
			if err != nil {
				t.Fatalf("mappings: %v", err)
			}
			srv, err := StartServer(ServerConfig{
				Token:     "test-token-123",
				Transport: tr,
				BindAddr:  bindAddr,
				CertPEM:   certPEM,
				KeyPEM:    keyPEM,
				PoolSize:  3,
				Mappings:  mappings,
			})
			if err != nil {
				t.Fatalf("start server: %v", err)
			}
			defer srv.Stop()

			cli, err := StartClient(ClientConfig{
				Token:       "test-token-123",
				Transport:   tr,
				RemoteAddr:  bindAddr,
				Fingerprint: fp,
				PoolSize:    3,
			})
			if err != nil {
				t.Fatalf("start client: %v", err)
			}
			defer cli.Stop()

			waitFor(t, "tunnel connection", func() bool {
				ss := srv.Status()
				cs := cli.Status()
				return ss.Connected && cs.Connected && ss.PooledConns >= 1
			})

			for i := 0; i < 3; i++ {
				conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", mapPort), 3*time.Second)
				if err != nil {
					t.Fatalf("dial mapped port: %v", err)
				}
				msg := []byte(fmt.Sprintf("hello-through-%s-%d", tr, i))
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				if _, err := conn.Write(msg); err != nil {
					t.Fatalf("write: %v", err)
				}
				buf := make([]byte, len(msg))
				if _, err := io.ReadFull(conn, buf); err != nil {
					t.Fatalf("read echo: %v", err)
				}
				if string(buf) != string(msg) {
					t.Fatalf("echo mismatch: got %q want %q", buf, msg)
				}
				_ = conn.Close()
			}

			waitFor(t, "traffic counters", func() bool {
				ss := srv.Status()
				return ss.BytesUp > 0 && ss.BytesDown > 0 && ss.TotalConns >= 3
			})
		})
	}
}

func TestWrongTokenRejected(t *testing.T) {
	certPEM, keyPEM, fp, err := GenerateCertificate()
	if err != nil {
		t.Fatalf("cert: %v", err)
	}
	bindAddr, _ := freeTCPAddr(t)
	srv, err := StartServer(ServerConfig{
		Token:     "right-token",
		Transport: TransportTCP,
		BindAddr:  bindAddr,
		CertPEM:   certPEM,
		KeyPEM:    keyPEM,
	})
	if err != nil {
		t.Fatalf("start server: %v", err)
	}
	defer srv.Stop()

	if _, err := StartClient(ClientConfig{
		Token:       "wrong-token",
		Transport:   TransportTCP,
		RemoteAddr:  bindAddr,
		Fingerprint: fp,
	}); err == nil {
		t.Fatal("expected wrong token to be rejected")
	}

	if _, err := StartClient(ClientConfig{
		Token:       "right-token",
		Transport:   TransportTCP,
		RemoteAddr:  bindAddr,
		Fingerprint: strings.Repeat("0", 64),
	}); err == nil {
		t.Fatal("expected wrong certificate fingerprint to be rejected")
	}
}

func TestDestHeaderBounds(t *testing.T) {
	var b [2]byte
	binary.BigEndian.PutUint16(b[:], 0)
	if _, err := readDest(strings.NewReader(string(b[:]))); err == nil {
		t.Fatal("expected zero-length destination to fail")
	}
}
