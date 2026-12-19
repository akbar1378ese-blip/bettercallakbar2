package service

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/tunnel"
)

const (
	TunnelRoleServer = "server" // listening / Iran side
	TunnelRoleClient = "client" // dialling / kharej side

	tunnelSetupScheme = "vpnui-tunnel://setup?d="
	tunnelTokenPrefix = "vt_"
)

// TunnelInput is the add/edit payload for a tunnel. Blank Token or Fingerprint
// on an edit keeps what is stored (the UI never receives the token back).
type TunnelInput struct {
	Name          string `json:"name" form:"name"`
	Role          string `json:"role" form:"role"`
	Enabled       bool   `json:"enabled" form:"enabled"`
	Transport     string `json:"transport" form:"transport"`
	BindAddr      string `json:"bindAddr" form:"bindAddr"`
	RemoteAddr    string `json:"remoteAddr" form:"remoteAddr"`
	AdvertiseAddr string `json:"advertiseAddr" form:"advertiseAddr"`
	Path          string `json:"path" form:"path"`
	Token         string `json:"token" form:"token"`
	Fingerprint   string `json:"fingerprint" form:"fingerprint"`
	PoolSize      int    `json:"poolSize" form:"poolSize"`
	Mappings      string `json:"mappings" form:"mappings"`
}

// TunnelView is a tunnel row merged with its live runtime state. The token,
// certificate and key are absent (model tags json:"-"); the setup endpoint is
// the one place the token is handed to a super admin.
type TunnelView struct {
	model.ReverseTunnel
	HasToken    bool     `json:"hasToken"`
	Running     bool     `json:"running"`
	Connected   bool     `json:"connected"`
	PooledConns int      `json:"pooledConns"`
	ActiveConns int64    `json:"activeConns"`
	TotalConns  int64    `json:"totalConns"`
	BytesUp     int64    `json:"bytesUp"`
	BytesDown   int64    `json:"bytesDown"`
	RTTMs       float64  `json:"rttMs"`
	LastError   string   `json:"lastError"`
	StartedAt   int64    `json:"startedAt"`
	ListenPorts []string `json:"listenPorts"`
}

// TunnelSetup is the setup-link + token answer for one tunnel.
type TunnelSetup struct {
	Role        string   `json:"role"`
	Token       string   `json:"token"`
	Link        string   `json:"link"`
	Fingerprint string   `json:"fingerprint"`
	Transport   string   `json:"transport"`
	Mappings    []string `json:"mappings,omitempty"`
}

type tunnelInstance struct {
	server *tunnel.Server
	client *tunnel.Client
}

type tunnelManager struct {
	mu      sync.Mutex
	running map[int]*tunnelInstance
	lastErr map[int]string
}

var tunnelRuntime = &tunnelManager{
	running: make(map[int]*tunnelInstance),
	lastErr: make(map[int]string),
}

// TunnelService manages persisted tunnel configs and the live engine instances.
type TunnelService struct{}

func (s *TunnelService) newToken() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return tunnelTokenPrefix + hex.EncodeToString(buf), nil
}

func normalizeTunnelPath(tr, p string) string {
	if tr == tunnel.TransportWS || tr == tunnel.TransportWSS {
		return tunnel.NormalizePath(p)
	}
	if strings.TrimSpace(p) == "" {
		return tunnel.DefaultWSPath
	}
	return p
}

func validateHostPort(addr string) error {
	host, portText, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return fmt.Errorf("address %q must be host:port", addr)
	}
	if strings.TrimSpace(host) == "" {
		return fmt.Errorf("address %q is missing a host", addr)
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("address %q has an invalid port", addr)
	}
	return nil
}

func (s *TunnelService) normalizeInput(in *TunnelInput, existing *model.ReverseTunnel) error {
	in.Name = strings.TrimSpace(in.Name)
	in.Role = strings.ToLower(strings.TrimSpace(in.Role))
	in.Transport = strings.ToLower(strings.TrimSpace(in.Transport))
	in.BindAddr = strings.TrimSpace(in.BindAddr)
	in.RemoteAddr = strings.TrimSpace(in.RemoteAddr)
	in.AdvertiseAddr = strings.TrimSpace(in.AdvertiseAddr)
	in.Path = strings.TrimSpace(in.Path)
	in.Token = strings.TrimSpace(in.Token)
	in.Fingerprint = tunnel.NormalizeFingerprint(in.Fingerprint)
	in.Mappings = strings.TrimSpace(in.Mappings)

	if in.Role == "" {
		in.Role = TunnelRoleServer
	}
	if in.Role != TunnelRoleServer && in.Role != TunnelRoleClient {
		return errors.New("role must be server (Iran/listen) or client (Kharej/dial)")
	}
	if in.Transport == "" {
		in.Transport = tunnel.TransportTCP
	}
	if !tunnel.ValidTransport(in.Transport) {
		return fmt.Errorf("unsupported transport %q (use tcp, tcpmux, ws, wss or udp)", in.Transport)
	}
	if in.PoolSize <= 0 {
		in.PoolSize = tunnel.DefaultPoolSize
	}
	if in.PoolSize > 64 {
		in.PoolSize = 64
	}
	in.Path = normalizeTunnelPath(in.Transport, in.Path)
	if in.Name == "" {
		in.Name = fmt.Sprintf("%s-%s", in.Role, in.Transport)
	}

	if in.Token == "" && existing != nil {
		in.Token = existing.Token
	}
	if in.Role == TunnelRoleServer {
		if in.BindAddr == "" {
			in.BindAddr = "0.0.0.0:8080"
		}
		if err := validateHostPort(in.BindAddr); err != nil {
			return fmt.Errorf("listen address: %w", err)
		}
		if in.AdvertiseAddr != "" {
			if err := validateHostPort(in.AdvertiseAddr); err != nil {
				return fmt.Errorf("advertised address: %w", err)
			}
		}
		ms, err := tunnel.ParseMappings([]string{in.Mappings})
		if err != nil {
			return err
		}
		if len(ms) == 0 {
			return errors.New("at least one port mapping is required, for example 443=8443 or 10000-10009")
		}
		if in.Token == "" {
			tok, err := s.newToken()
			if err != nil {
				return err
			}
			in.Token = tok
		}
		return nil
	}

	// Client (dialling) side.
	if in.RemoteAddr == "" {
		return errors.New("remote server address (host:port) is required")
	}
	if err := validateHostPort(in.RemoteAddr); err != nil {
		return fmt.Errorf("remote address: %w", err)
	}
	if in.Token == "" {
		return errors.New("tunnel token is required (import the setup link from the Iran side or paste its token)")
	}
	if tunnel.IsTLSTransport(in.Transport) {
		if in.Fingerprint == "" && existing != nil {
			in.Fingerprint = existing.Fingerprint
		}
		if len(in.Fingerprint) != 64 {
			return errors.New("a 64-character SHA-256 certificate fingerprint from the server setup link is required for this transport")
		}
	}
	return nil
}

func (s *TunnelService) loadTunnel(id int) (*model.ReverseTunnel, error) {
	t := &model.ReverseTunnel{}
	if err := database.GetDB().First(t, id).Error; err != nil {
		return nil, err
	}
	return t, nil
}

// ListTunnels returns every tunnel with its live runtime snapshot.
func (s *TunnelService) ListTunnels() ([]TunnelView, error) {
	db := database.GetDB()
	var rows []model.ReverseTunnel
	if err := db.Order("id asc").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]TunnelView, 0, len(rows))
	for i := range rows {
		out = append(out, s.viewOf(&rows[i]))
	}
	return out, nil
}

func (s *TunnelService) GetTunnel(id int) (*TunnelView, error) {
	t, err := s.loadTunnel(id)
	if err != nil {
		return nil, err
	}
	v := s.viewOf(t)
	return &v, nil
}

func (s *TunnelService) viewOf(t *model.ReverseTunnel) TunnelView {
	v := TunnelView{
		ReverseTunnel: *t,
		HasToken:      strings.TrimSpace(t.Token) != "",
	}
	tunnelRuntime.mu.Lock()
	inst := tunnelRuntime.running[t.Id]
	lastErr := tunnelRuntime.lastErr[t.Id]
	tunnelRuntime.mu.Unlock()
	if lastErr != "" && inst == nil {
		v.LastError = lastErr
	}
	if inst == nil {
		return v
	}
	v.Running = true
	if inst.server != nil {
		st := inst.server.Status()
		v.Connected = st.Connected
		v.PooledConns = st.PooledConns
		v.ActiveConns = st.ActiveConns
		v.TotalConns = st.TotalConns
		v.BytesUp = st.BytesUp
		v.BytesDown = st.BytesDown
		v.RTTMs = st.RTTMs
		v.LastError = st.LastError
		v.ListenPorts = st.ListenPorts
		if !st.StartedAt.IsZero() {
			v.StartedAt = st.StartedAt.UnixMilli()
		}
	}
	if inst.client != nil {
		st := inst.client.Status()
		v.Connected = st.Connected
		v.ActiveConns = st.ActiveConns
		v.TotalConns = st.TotalConns
		v.BytesUp = st.BytesUp
		v.BytesDown = st.BytesDown
		v.RTTMs = st.RTTMs
		v.LastError = st.LastError
		if !st.StartedAt.IsZero() {
			v.StartedAt = st.StartedAt.UnixMilli()
		}
	}
	return v
}

// AddTunnel validates and stores a tunnel. Server tunnels get a fresh
// self-signed certificate here so the setup link can carry its fingerprint.
func (s *TunnelService) AddTunnel(in TunnelInput) (*TunnelView, error) {
	if err := s.normalizeInput(&in, nil); err != nil {
		return nil, err
	}
	t := &model.ReverseTunnel{
		Name:          in.Name,
		Role:          in.Role,
		Enabled:       in.Enabled,
		Transport:     in.Transport,
		BindAddr:      in.BindAddr,
		RemoteAddr:    in.RemoteAddr,
		AdvertiseAddr: in.AdvertiseAddr,
		Path:          in.Path,
		Token:         in.Token,
		Fingerprint:   in.Fingerprint,
		PoolSize:      in.PoolSize,
		Mappings:      in.Mappings,
	}
	if t.Role == TunnelRoleServer {
		cert, key, fp, err := tunnel.GenerateCertificate()
		if err != nil {
			return nil, err
		}
		t.CertPEM, t.KeyPEM, t.Fingerprint = cert, key, fp
	}
	if err := database.GetDB().Create(t).Error; err != nil {
		return nil, err
	}
	v := s.viewOf(t)
	return &v, nil
}

// UpdateTunnel saves edits and restarts a running tunnel so the new settings
// take effect immediately.
func (s *TunnelService) UpdateTunnel(id int, in TunnelInput) (*TunnelView, error) {
	t, err := s.loadTunnel(id)
	if err != nil {
		return nil, err
	}
	if err := s.normalizeInput(&in, t); err != nil {
		return nil, err
	}
	wasRunning := s.isRunning(id)
	if wasRunning {
		_ = s.StopTunnel(id)
	}
	// A server tunnel staying on the server role keeps its certificate so
	// already-imported client setup links do not break on an unrelated edit.
	wasServer := t.Role == TunnelRoleServer
	t.Name = in.Name
	t.Role = in.Role
	t.Enabled = in.Enabled
	t.Transport = in.Transport
	t.BindAddr = in.BindAddr
	t.RemoteAddr = in.RemoteAddr
	t.AdvertiseAddr = in.AdvertiseAddr
	t.Path = in.Path
	t.Token = in.Token
	t.PoolSize = in.PoolSize
	t.Mappings = in.Mappings
	if t.Role == TunnelRoleServer {
		if !wasServer || strings.TrimSpace(t.CertPEM) == "" || strings.TrimSpace(t.KeyPEM) == "" {
			cert, key, fp, gerr := tunnel.GenerateCertificate()
			if gerr != nil {
				return nil, gerr
			}
			t.CertPEM, t.KeyPEM, t.Fingerprint = cert, key, fp
		}
		// Kept certificate: the fingerprint mirrors it and must not change, or
		// already-imported client setup links would stop verifying the pinned cert.
		if strings.TrimSpace(t.CertPEM) == "" || strings.TrimSpace(t.KeyPEM) == "" || strings.TrimSpace(t.Fingerprint) == "" {
			cert, key, fp, gerr := tunnel.GenerateCertificate()
			if gerr != nil {
				return nil, gerr
			}
			t.CertPEM, t.KeyPEM, t.Fingerprint = cert, key, fp
		}
	} else {
		t.Fingerprint = in.Fingerprint
		t.CertPEM, t.KeyPEM = "", ""
	}
	if err := database.GetDB().Save(t).Error; err != nil {
		return nil, err
	}
	if wasRunning {
		if err := s.StartTunnel(id); err != nil {
			v := s.viewOf(t)
			return &v, fmt.Errorf("saved, but restart failed: %w", err)
		}
	}
	v := s.viewOf(t)
	return &v, nil
}

func (s *TunnelService) isRunning(id int) bool {
	tunnelRuntime.mu.Lock()
	defer tunnelRuntime.mu.Unlock()
	return tunnelRuntime.running[id] != nil
}

// DeleteTunnel stops a running tunnel and removes its row.
func (s *TunnelService) DeleteTunnel(id int) error {
	_ = s.StopTunnel(id)
	tunnelRuntime.mu.Lock()
	delete(tunnelRuntime.lastErr, id)
	tunnelRuntime.mu.Unlock()
	return database.GetDB().Delete(&model.ReverseTunnel{}, id).Error
}

// SetTunnelEnabled persists the auto-start flag. Enabling does not start the
// tunnel by itself (the UI calls start when it wants it live); disabling stops a
// running instance so the toggle means what the operator expects.
func (s *TunnelService) SetTunnelEnabled(id int, enabled bool) error {
	t, err := s.loadTunnel(id)
	if err != nil {
		return err
	}
	if err := database.GetDB().Model(&model.ReverseTunnel{}).Where("id = ?", id).Update("enabled", enabled).Error; err != nil {
		return err
	}
	t.Enabled = enabled
	if !enabled {
		_ = s.StopTunnel(id)
	}
	return nil
}

// StartTunnel starts one persisted tunnel. Calling it on a running tunnel is a
// no-op so the UI can safely retry.
func (s *TunnelService) StartTunnel(id int) error {
	if s.isRunning(id) {
		return nil
	}
	t, err := s.loadTunnel(id)
	if err != nil {
		return err
	}
	return s.startTunnelInstance(t)
}

func (s *TunnelService) recordTunnelErr(id int, err error) {
	tunnelRuntime.mu.Lock()
	defer tunnelRuntime.mu.Unlock()
	if err == nil {
		delete(tunnelRuntime.lastErr, id)
		return
	}
	tunnelRuntime.lastErr[id] = err.Error()
}

func (s *TunnelService) startTunnelInstance(t *model.ReverseTunnel) error {
	id := t.Id
	logf := func(format string, args ...any) {
		logger.Debugf("tunnel %d (%s): %s", id, t.Name, fmt.Sprintf(format, args...))
	}
	inst := &tunnelInstance{}
	switch t.Role {
	case TunnelRoleServer:
		// A row created before certificates existed (or edited by hand) gets a
		// certificate on first start rather than failing.
		if strings.TrimSpace(t.CertPEM) == "" || strings.TrimSpace(t.KeyPEM) == "" {
			cert, key, fp, err := tunnel.GenerateCertificate()
			if err != nil {
				s.recordTunnelErr(id, err)
				return err
			}
			t.CertPEM, t.KeyPEM, t.Fingerprint = cert, key, fp
			if err := database.GetDB().Model(&model.ReverseTunnel{}).Where("id = ?", id).Updates(map[string]any{
				"cert_pem": t.CertPEM, "key_pem": t.KeyPEM, "fingerprint": fp,
			}).Error; err != nil {
				s.recordTunnelErr(id, err)
				return err
			}
		}
		mappings, err := tunnel.ParseMappings([]string{t.Mappings})
		if err != nil {
			s.recordTunnelErr(id, err)
			return err
		}
		srv, err := tunnel.StartServer(tunnel.ServerConfig{
			Token:     t.Token,
			Transport: t.Transport,
			BindAddr:  t.BindAddr,
			Path:      t.Path,
			CertPEM:   t.CertPEM,
			KeyPEM:    t.KeyPEM,
			PoolSize:  t.PoolSize,
			Mappings:  mappings,
			Logf:      logf,
		})
		if err != nil {
			s.recordTunnelErr(id, err)
			return err
		}
		inst.server = srv
	case TunnelRoleClient:
		cli, err := tunnel.StartClient(tunnel.ClientConfig{
			Token:       t.Token,
			Transport:   t.Transport,
			RemoteAddr:  t.RemoteAddr,
			Path:        t.Path,
			Fingerprint: t.Fingerprint,
			PoolSize:    t.PoolSize,
			Logf:        logf,
		})
		if err != nil {
			s.recordTunnelErr(id, err)
			return err
		}
		inst.client = cli
	default:
		err := fmt.Errorf("unknown tunnel role %q", t.Role)
		s.recordTunnelErr(id, err)
		return err
	}
	tunnelRuntime.mu.Lock()
	if old := tunnelRuntime.running[id]; old != nil {
		// A concurrent StartTunnel won the race; discard this instance.
		tunnelRuntime.mu.Unlock()
		if old.server != nil {
			old.server.Stop()
		}
		if old.client != nil {
			old.client.Stop()
		}
		if inst.server != nil {
			inst.server.Stop()
		}
		if inst.client != nil {
			inst.client.Stop()
		}
		return nil
	}
	tunnelRuntime.running[id] = inst
	delete(tunnelRuntime.lastErr, id)
	tunnelRuntime.mu.Unlock()
	logger.Infof("tunnel %d (%s) started as %s over %s", id, t.Name, t.Role, t.Transport)
	return nil
}

// StopTunnel stops a running tunnel. Stopping a stopped tunnel is a no-op.
func (s *TunnelService) StopTunnel(id int) error {
	tunnelRuntime.mu.Lock()
	inst := tunnelRuntime.running[id]
	delete(tunnelRuntime.running, id)
	tunnelRuntime.mu.Unlock()
	if inst != nil {
		if inst.server != nil {
			inst.server.Stop()
		}
		if inst.client != nil {
			inst.client.Stop()
		}
		logger.Infof("tunnel %d stopped", id)
	}
	return nil
}

// StartEnabledTunnels starts every auto-start tunnel at panel boot. Failures are
// logged and recorded per tunnel so one bad row never blocks the others.
func (s *TunnelService) StartEnabledTunnels() {
	var rows []model.ReverseTunnel
	if err := database.GetDB().Where("enabled = ?", true).Find(&rows).Error; err != nil {
		logger.Warning("tunnel: loading enabled tunnels failed:", err)
		return
	}
	for i := range rows {
		row := rows[i]
		go func() {
			if err := s.startTunnelInstance(&row); err != nil {
				logger.Warningf("tunnel %d (%s) auto-start failed: %v", row.Id, row.Name, err)
			}
		}()
	}
}

// StopAllTunnels terminates every running tunnel (panel shutdown).
func (s *TunnelService) StopAllTunnels() {
	tunnelRuntime.mu.Lock()
	ids := make([]int, 0, len(tunnelRuntime.running))
	for id := range tunnelRuntime.running {
		ids = append(ids, id)
	}
	tunnelRuntime.mu.Unlock()
	for _, id := range ids {
		_ = s.StopTunnel(id)
	}
}

// --- setup links ------------------------------------------------------------

type tunnelSetupPayload struct {
	V           int    `json:"v"`
	Role        string `json:"role"`
	Name        string `json:"name,omitempty"`
	Addr        string `json:"addr,omitempty"`
	Transport   string `json:"transport"`
	Path        string `json:"path,omitempty"`
	Token       string `json:"token"`
	Fingerprint string `json:"fingerprint,omitempty"`
	PoolSize    int    `json:"poolSize,omitempty"`
}

// Setup returns the token and importable setup link for a tunnel. hostHint is
// the browser-visible panel host, used when a server tunnel has no explicit
// advertised address and its bind address is a wildcard.
func (s *TunnelService) Setup(id int, hostHint string) (TunnelSetup, error) {
	t, err := s.loadTunnel(id)
	if err != nil {
		return TunnelSetup{}, err
	}
	out := TunnelSetup{
		Role:        t.Role,
		Token:       t.Token,
		Fingerprint: t.Fingerprint,
		Transport:   t.Transport,
	}
	payload := tunnelSetupPayload{
		V:         1,
		Role:      TunnelRoleClient,
		Name:      t.Name,
		Transport: t.Transport,
		Path:      t.Path,
		Token:     t.Token,
		PoolSize:  t.PoolSize,
	}
	if t.Role == TunnelRoleServer {
		addr := t.AdvertiseAddr
		if addr == "" {
			_, port, perr := net.SplitHostPort(t.BindAddr)
			if perr != nil {
				port = "8080"
			}
			host := strings.TrimSpace(hostHint)
			payload.Addr = net.JoinHostPort(host, port)
		} else {
			payload.Addr = addr
		}
		payload.Fingerprint = t.Fingerprint
		if ms, perr := tunnel.ParseMappings([]string{t.Mappings}); perr == nil {
			seen := make(map[string]bool)
			for _, m := range ms {
				if !seen[m.Raw] {
					seen[m.Raw] = true
					out.Mappings = append(out.Mappings, m.Raw)
				}
			}
		}
	} else {
		payload.Addr = t.RemoteAddr
		payload.Fingerprint = t.Fingerprint
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return TunnelSetup{}, err
	}
	out.Link = tunnelSetupScheme + base64.RawURLEncoding.EncodeToString(raw)
	return out, nil
}

// ParseSetupLink decodes a link produced by Setup into a client-side TunnelInput
// ready to prefill the import dialog.
func (s *TunnelService) ParseSetupLink(link string) (TunnelInput, error) {
	link = strings.TrimSpace(link)
	if !strings.HasPrefix(link, tunnelSetupScheme) {
		if idx := strings.Index(link, tunnelSetupScheme); idx >= 0 {
			link = link[idx:]
		} else {
			return TunnelInput{}, errors.New("not a vpnui-tunnel setup link")
		}
	}
	encoded := strings.TrimSpace(strings.TrimPrefix(link, tunnelSetupScheme))
	if decoded, err := url.QueryUnescape(encoded); err == nil {
		encoded = decoded
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(encoded, "="))
	if err != nil {
		return TunnelInput{}, errors.New("setup link payload is malformed")
	}
	var p tunnelSetupPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return TunnelInput{}, errors.New("setup link payload is invalid")
	}
	if p.V != 1 {
		return TunnelInput{}, fmt.Errorf("unsupported setup link version %d", p.V)
	}
	if p.Role != TunnelRoleClient {
		return TunnelInput{}, errors.New("this link is not a client setup link")
	}
	if !tunnel.ValidTransport(p.Transport) {
		return TunnelInput{}, fmt.Errorf("setup link has unsupported transport %q", p.Transport)
	}
	if err := validateHostPort(p.Addr); err != nil {
		return TunnelInput{}, fmt.Errorf("setup link address: %w", err)
	}
	in := TunnelInput{
		Name:          strings.TrimSpace(p.Name),
		Role:          TunnelRoleClient,
		Enabled:       true,
		Transport:     p.Transport,
		RemoteAddr:    p.Addr,
		Path:          p.Path,
		Token:         p.Token,
		Fingerprint:   tunnel.NormalizeFingerprint(p.Fingerprint),
		PoolSize:      p.PoolSize,
		AdvertiseAddr: "",
	}
	if in.PoolSize <= 0 {
		in.PoolSize = tunnel.DefaultPoolSize
	}
	if in.Name == "" {
		in.Name = "imported-" + p.Transport
	}
	return in, nil
}
