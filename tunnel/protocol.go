// Package tunnel implements the panel's reverse tunnel engine: a listener side
// ("server", typically the Iran server) and a dialling side ("client", the
// kharej server) that together forward TCP ports through an authenticated,
// encrypted transport.
//
// The design follows the reverse-tunnel model popularised by BackPack by Amin
// Mohammadi (AminMGMT) — https://github.com/AminMGMT/BackPack — reimplemented
// from scratch for the panel. See ATTRIBUTION.md at the repository root.
package tunnel

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"strings"
	"time"
)

const (
	// WireMagic prefixes every client proof on a freshly opened connection.
	WireMagic = "VPNUI-TUN\x01"

	// KindControl marks the connection (or mux stream) that carries control
	// signals. KindData marks a pooled data connection waiting for a
	// destination header.
	KindControl byte = 'C'
	KindData    byte = 'D'

	// Control channel signals, one byte each.
	SigPing byte = 0x10
	SigPong byte = 0x11
	SigNeed byte = 0x12
	SigBye  byte = 0x14

	ackByte byte = 0x01

	handshakeTimeout = 10 * time.Second
	controlWriteTO   = 10 * time.Second
	controlIdleTO    = 25 * time.Second
	controlPingEvery = 5 * time.Second
	maxDestLen       = 512
	maxNonceLen      = 32
)

// Transports supported by the engine. The first three/four carry TLS pinned to
// the tunnel certificate; plain WebSocket (ws) is authenticated but leaves the
// payload to whatever travels inside the tunnel.
const (
	TransportTCP     = "tcp"
	TransportTCPMux  = "tcpmux"
	TransportWS      = "ws"
	TransportWSS     = "wss"
	TransportUDP     = "udp"
	DefaultWSPath    = "/vpnui-tunnel"
	DefaultPoolSize  = 4
	maxPoolSize      = 64
	poolWaitTimeout  = 3 * time.Second
	dialTargetTO     = 10 * time.Second
	relayBufferBytes = 32 * 1024
)

// ValidTransport reports whether name is one of the engine's transports.
func ValidTransport(name string) bool {
	switch name {
	case TransportTCP, TransportTCPMux, TransportWS, TransportWSS, TransportUDP:
		return true
	}
	return false
}

// IsTLSTransport reports whether the transport encrypts and authenticates the
// transport itself with the pinned tunnel certificate.
func IsTLSTransport(name string) bool {
	switch name {
	case TransportTCP, TransportTCPMux, TransportWSS, TransportUDP:
		return true
	}
	return false
}

// NormalizePath makes a WebSocket path start with "/" and never be empty.
func NormalizePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return DefaultWSPath
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return p
}

// NormalizeFingerprint lowercases a hex SHA-256 fingerprint and strips the
// separators operators tend to paste (colons, spaces, dashes).
func NormalizeFingerprint(fp string) string {
	fp = strings.ToLower(strings.TrimSpace(fp))
	replacer := strings.NewReplacer(":", "", " ", "", "-", "")
	return replacer.Replace(fp)
}

func validFingerprint(fp string) bool {
	if len(fp) != 64 {
		return false
	}
	_, err := hex.DecodeString(fp)
	return err == nil
}

// GenerateCertificate creates a self-signed ECDSA P-256 certificate for a
// tunnel listener and returns the PEM pair plus the SHA-256 fingerprint of the
// DER certificate that clients pin.
func GenerateCertificate() (certPEM, keyPEM, fingerprint string, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", "", err
	}
	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return "", "", "", err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "vpnui-tunnel"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{"vpnui-tunnel"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return "", "", "", err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", "", "", err
	}
	certPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	keyPEM = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
	sum := sha256.Sum256(der)
	return certPEM, keyPEM, hex.EncodeToString(sum[:]), nil
}

// ServerTLSConfig builds the listener TLS configuration from the tunnel's PEM
// certificate pair.
func ServerTLSConfig(certPEM, keyPEM string) (*tls.Config, error) {
	if strings.TrimSpace(certPEM) == "" || strings.TrimSpace(keyPEM) == "" {
		return nil, errors.New("tunnel certificate is missing")
	}
	cert, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
	if err != nil {
		return nil, fmt.Errorf("invalid tunnel certificate: %w", err)
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}, nil
}

// ClientTLSConfig builds a dialling TLS configuration that trusts exactly the
// certificate whose SHA-256 fingerprint is pinned.
func ClientTLSConfig(fingerprint string) (*tls.Config, error) {
	fp := NormalizeFingerprint(fingerprint)
	if !validFingerprint(fp) {
		return nil, errors.New("a valid SHA-256 certificate fingerprint is required")
	}
	want, _ := hex.DecodeString(fp)
	return &tls.Config{
		// Verification is done by the pinned fingerprint callback below; the
		// certificate is self-signed so chain verification is not applicable.
		InsecureSkipVerify: true,
		MinVersion:         tls.VersionTLS12,
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			if len(rawCerts) == 0 {
				return errors.New("tunnel peer presented no certificate")
			}
			sum := sha256.Sum256(rawCerts[0])
			if subtle.ConstantTimeCompare(sum[:], want) != 1 {
				return errors.New("tunnel certificate fingerprint mismatch")
			}
			return nil
		},
	}, nil
}

func authProof(token string, nonce [maxNonceLen]byte, kind byte, clientRand [16]byte) [32]byte {
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write([]byte("vpnui-tunnel-auth-v1"))
	mac.Write(nonce[:])
	mac.Write([]byte{kind})
	mac.Write(clientRand[:])
	var out [32]byte
	copy(out[:], mac.Sum(nil))
	return out
}

// serverReadProof answers a freshly accepted connection with the server nonce,
// reads the client's proof and verifies it. It does not acknowledge yet so the
// caller can publish a control connection before the client sees the ack.
func serverReadProof(conn net.Conn, token string, nonce [maxNonceLen]byte) (byte, error) {
	if strings.TrimSpace(token) == "" {
		return 0, errors.New("tunnel token is empty")
	}
	_ = conn.SetDeadline(time.Now().Add(handshakeTimeout))
	defer conn.SetDeadline(time.Time{})
	if _, err := conn.Write(nonce[:]); err != nil {
		return 0, err
	}
	header := make([]byte, len(WireMagic)+1+16+32)
	if _, err := io.ReadFull(conn, header); err != nil {
		return 0, err
	}
	off := 0
	if string(header[:len(WireMagic)]) != WireMagic {
		return 0, errors.New("unexpected tunnel protocol")
	}
	off += len(WireMagic)
	kind := header[off]
	off++
	if kind != KindControl && kind != KindData {
		return 0, errors.New("unknown connection kind")
	}
	var clientRand [16]byte
	copy(clientRand[:], header[off:off+16])
	off += 16
	got := header[off : off+32]
	want := authProof(token, nonce, kind, clientRand)
	if subtle.ConstantTimeCompare(got, want[:]) != 1 {
		return 0, errors.New("tunnel authentication failed")
	}
	return kind, nil
}

func writeAck(conn net.Conn) error {
	_ = conn.SetWriteDeadline(time.Now().Add(handshakeTimeout))
	_, err := conn.Write([]byte{ackByte})
	_ = conn.SetWriteDeadline(time.Time{})
	return err
}

// clientHandshake authenticates a new client connection to the server.
func clientHandshake(conn net.Conn, token string, kind byte) error {
	if strings.TrimSpace(token) == "" {
		return errors.New("tunnel token is empty")
	}
	_ = conn.SetDeadline(time.Now().Add(handshakeTimeout))
	defer conn.SetDeadline(time.Time{})
	var nonce [maxNonceLen]byte
	if _, err := io.ReadFull(conn, nonce[:]); err != nil {
		return err
	}
	var clientRand [16]byte
	if _, err := rand.Read(clientRand[:]); err != nil {
		return err
	}
	proof := authProof(token, nonce, kind, clientRand)
	buf := make([]byte, 0, len(WireMagic)+1+16+32)
	buf = append(buf, WireMagic...)
	buf = append(buf, kind)
	buf = append(buf, clientRand[:]...)
	buf = append(buf, proof[:]...)
	if _, err := conn.Write(buf); err != nil {
		return err
	}
	var ack [1]byte
	if _, err := io.ReadFull(conn, ack[:]); err != nil {
		return err
	}
	if ack[0] != ackByte {
		return errors.New("tunnel handshake refused")
	}
	return nil
}

func newServerNonce() ([maxNonceLen]byte, error) {
	var nonce [maxNonceLen]byte
	_, err := rand.Read(nonce[:])
	return nonce, err
}

// writeDest sends the length-prefixed destination a pooled or mux stream must
// connect to on the client side.
func writeDest(w io.Writer, dest string) error {
	if dest == "" || len(dest) > maxDestLen {
		return fmt.Errorf("invalid tunnel destination %q", dest)
	}
	buf := make([]byte, 2+len(dest))
	binary.BigEndian.PutUint16(buf[:2], uint16(len(dest)))
	copy(buf[2:], dest)
	_, err := w.Write(buf)
	return err
}

// readDest reads a destination header written by writeDest. It bounds the read
// by the connection's existing deadline (if any).
func readDest(r io.Reader) (string, error) {
	var lenBuf [2]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return "", err
	}
	n := int(binary.BigEndian.Uint16(lenBuf[:]))
	if n == 0 || n > maxDestLen {
		return "", fmt.Errorf("invalid tunnel destination length %d", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return "", err
	}
	return string(buf), nil
}
