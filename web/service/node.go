package service

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"

	"golang.org/x/crypto/ssh"
	"gorm.io/gorm"
)

const (
	NodeMethodAPI = "api"
	NodeMethodSSH = "ssh"

	nodeAPIKeyPrefix = "vpnnode_"
)

// NodeInput is the add/edit payload from the Nodes page. Secret fields left
// empty on an edit keep the stored value; the UI never receives them back.
type NodeInput struct {
	Name        string `json:"name" form:"name"`
	Method      string `json:"method" form:"method"`
	Address     string `json:"address" form:"address"`
	Port        int    `json:"port" form:"port"`
	UseTLS      bool   `json:"useTls" form:"useTls"`
	BasePath    string `json:"basePath" form:"basePath"`
	ApiKey      string `json:"apiKey" form:"apiKey"`
	SshUser     string `json:"sshUser" form:"sshUser"`
	SshPassword string `json:"sshPassword" form:"sshPassword"`
	SshKey      string `json:"sshKey" form:"sshKey"`
	Remark      string `json:"remark" form:"remark"`
	Enable      bool   `json:"enable" form:"enable"`
}

// NodeView is the redacted node row returned to the panel: secrets are replaced
// by presence flags, one-way.
type NodeView struct {
	model.Node
	HasApiKey      bool `json:"hasApiKey"`
	HasSshPassword bool `json:"hasSshPassword"`
	HasSshKey      bool `json:"hasSshKey"`
}

// NodePingResult summarises a burst of probes over the node link.
type NodePingResult struct {
	NodeId       int       `json:"nodeId"`
	Sent         int       `json:"sent"`
	Received     int       `json:"received"`
	LossPercent  float64   `json:"lossPercent"`
	MinMs        float64   `json:"minMs"`
	AvgMs        float64   `json:"avgMs"`
	MaxMs        float64   `json:"maxMs"`
	JitterMs     float64   `json:"jitterMs"`
	Samples      []float64 `json:"samples"`
	CheckedAt    int64     `json:"checkedAt"`
	AverageRTTMs float64   `json:"averageRttMs"`
}

type nodeAPIEnvelope struct {
	Success bool            `json:"success"`
	Msg     string          `json:"msg"`
	Obj     json.RawMessage `json:"obj"`
}

// NodeService implements node linking and every remote operation the Nodes
// page exposes. Stateless: every method opens its own DB handle / connection.
type NodeService struct{}

func normalizeNodeBasePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	if !strings.HasSuffix(p, "/") {
		p += "/"
	}
	return p
}

// LocalAPIKey returns this panel's node API key, generating it on first use.
func (s *NodeService) LocalAPIKey() (string, error) {
	var settingService SettingService
	key, err := settingService.getString("nodeApiKey")
	if err == nil && strings.TrimSpace(key) != "" {
		return key, nil
	}
	return s.RegenerateLocalAPIKey()
}

// RegenerateLocalAPIKey issues a fresh key and persists it. Masters configured
// with the previous key stop authenticating immediately.
func (s *NodeService) RegenerateLocalAPIKey() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	key := nodeAPIKeyPrefix + hex.EncodeToString(buf)
	var settingService SettingService
	if err := settingService.setString("nodeApiKey", key); err != nil {
		return "", err
	}
	return key, nil
}

// VerifyNodeAPIKey compares a presented key with the stored one in constant time.
func (s *NodeService) VerifyNodeAPIKey(presented string) bool {
	var settingService SettingService
	stored, err := settingService.getString("nodeApiKey")
	if err != nil || stored == "" || presented == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(stored), []byte(presented)) == 1
}

// LocalNodeStatus is the payload of GET /panel/node-api/info.
func (s *NodeService) LocalNodeStatus() NodeStatus {
	return collectLocalNodeStatus()
}

func (s *NodeService) ListNodes() ([]NodeView, error) {
	db := database.GetDB()
	var nodes []model.Node
	if err := db.Order("id asc").Find(&nodes).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	out := make([]NodeView, 0, len(nodes))
	for i := range nodes {
		out = append(out, nodeToView(&nodes[i]))
	}
	return out, nil
}

func nodeToView(n *model.Node) NodeView {
	return NodeView{
		Node:           *n,
		HasApiKey:      strings.TrimSpace(n.ApiKey) != "",
		HasSshPassword: strings.TrimSpace(n.SshPassword) != "",
		HasSshKey:      strings.TrimSpace(n.SshKey) != "",
	}
}

func (s *NodeService) GetNode(id int) (*NodeView, error) {
	n, err := s.loadNode(id)
	if err != nil {
		return nil, err
	}
	v := nodeToView(n)
	return &v, nil
}

func (s *NodeService) loadNode(id int) (*model.Node, error) {
	n := &model.Node{}
	if err := database.GetDB().First(n, id).Error; err != nil {
		return nil, err
	}
	return n, nil
}

func (s *NodeService) normalizeNodeInput(in *NodeInput) error {
	in.Name = strings.TrimSpace(in.Name)
	in.Address = strings.TrimSpace(in.Address)
	in.Method = strings.ToLower(strings.TrimSpace(in.Method))
	in.ApiKey = strings.TrimSpace(in.ApiKey)
	in.SshUser = strings.TrimSpace(in.SshUser)
	in.Remark = strings.TrimSpace(in.Remark)
	if in.Method == "" {
		in.Method = NodeMethodAPI
	}
	if in.Method != NodeMethodAPI && in.Method != NodeMethodSSH {
		return errors.New("method must be api or ssh")
	}
	if in.Address == "" {
		return errors.New("address is required")
	}
	if in.Name == "" {
		in.Name = in.Address
	}
	if in.Method == NodeMethodAPI {
		if in.Port <= 0 {
			in.Port = 2083
		}
		if in.Port > 65535 {
			return errors.New("port must be between 1 and 65535")
		}
		in.BasePath = normalizeNodeBasePath(in.BasePath)
	} else {
		if in.Port <= 0 {
			in.Port = 22
		}
		if in.Port > 65535 {
			return errors.New("port must be between 1 and 65535")
		}
		if in.SshUser == "" {
			return errors.New("SSH username is required")
		}
	}
	return nil
}

// AddNode creates a node row. A fresh row must carry its own credentials: an
// API key for method=api, a password or private key for method=ssh.
func (s *NodeService) AddNode(in NodeInput) (*NodeView, error) {
	if err := s.normalizeNodeInput(&in); err != nil {
		return nil, err
	}
	if in.Method == NodeMethodAPI && in.ApiKey == "" {
		return nil, errors.New("node API key is required")
	}
	if in.Method == NodeMethodSSH && in.SshPassword == "" && in.SshKey == "" {
		return nil, errors.New("SSH password or private key is required")
	}
	n := &model.Node{
		Name:        in.Name,
		Method:      in.Method,
		Address:     in.Address,
		Port:        in.Port,
		UseTLS:      in.UseTLS,
		BasePath:    in.BasePath,
		ApiKey:      in.ApiKey,
		SshUser:     in.SshUser,
		SshPassword: in.SshPassword,
		SshKey:      in.SshKey,
		Remark:      in.Remark,
		Enable:      in.Enable,
		LastStatus:  "unknown",
	}
	if err := database.GetDB().Create(n).Error; err != nil {
		return nil, err
	}
	v := nodeToView(n)
	return &v, nil
}

// UpdateNode edits a node. Blank secret fields keep the stored credential, so
// the edit form (which never receives secrets) can save without retyping them.
func (s *NodeService) UpdateNode(id int, in NodeInput) (*NodeView, error) {
	n, err := s.loadNode(id)
	if err != nil {
		return nil, err
	}
	if err := s.normalizeNodeInput(&in); err != nil {
		return nil, err
	}
	n.Name = in.Name
	n.Method = in.Method
	n.Address = in.Address
	n.Port = in.Port
	n.UseTLS = in.UseTLS
	n.BasePath = in.BasePath
	n.SshUser = in.SshUser
	n.Remark = in.Remark
	n.Enable = in.Enable
	if in.ApiKey != "" {
		n.ApiKey = in.ApiKey
	}
	if in.SshPassword != "" {
		n.SshPassword = in.SshPassword
	}
	if in.SshKey != "" {
		n.SshKey = in.SshKey
	}
	if n.Method == NodeMethodAPI && strings.TrimSpace(n.ApiKey) == "" {
		return nil, errors.New("node API key is required")
	}
	if n.Method == NodeMethodSSH && n.SshPassword == "" && n.SshKey == "" {
		return nil, errors.New("SSH password or private key is required")
	}
	if err := database.GetDB().Save(n).Error; err != nil {
		return nil, err
	}
	v := nodeToView(n)
	return &v, nil
}

func (s *NodeService) DeleteNode(id int) error {
	return database.GetDB().Delete(&model.Node{}, id).Error
}

func nodeHost(n *model.Node) string {
	port := n.Port
	if n.Method == NodeMethodAPI {
		if port <= 0 {
			port = 2083
		}
	} else if port <= 0 {
		port = 22
	}
	return net.JoinHostPort(strings.TrimSpace(n.Address), strconv.Itoa(port))
}

func (s *NodeService) recordNodeCheck(id int, st NodeStatus) {
	status := "offline"
	if st.Online {
		status = "online"
	}
	_ = database.GetDB().Model(&model.Node{}).Where("id = ?", id).Updates(map[string]any{
		"last_status":     status,
		"last_latency_ms": st.LatencyMs,
		"last_error":      st.Error,
		"last_checked_at": st.CheckedAt,
	}).Error
}

// TestNode fetches live specs/status over the configured linking method and
// caches the outcome on the node row for the list view.
func (s *NodeService) TestNode(id int) (NodeStatus, error) {
	n, err := s.loadNode(id)
	if err != nil {
		return NodeStatus{}, err
	}
	var st NodeStatus
	switch n.Method {
	case NodeMethodSSH:
		st = s.sshNodeStatus(n)
	default:
		st = s.apiNodeStatus(n)
	}
	st.Method = n.Method
	st.Address = nodeHost(n)
	if st.CheckedAt == 0 {
		st.CheckedAt = time.Now().UnixMilli()
	}
	s.recordNodeCheck(id, st)
	return st, nil
}

// --- Node API (panel-to-panel) client helpers ------------------------------

func newNodeHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			DialContext:         (&net.Dialer{Timeout: 8 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout: 8 * time.Second,
			// The node panel's certificate is typically self-signed (same reason
			// deploy installs a self-signed cert by default); the API key is the
			// authentication, not the TLS chain.
			TLSClientConfig:    &tls.Config{InsecureSkipVerify: true},
			DisableCompression: true,
			ForceAttemptHTTP2:  false,
		},
	}
}

func (s *NodeService) nodeAPIBase(n *model.Node) string {
	scheme := "http"
	if n.UseTLS {
		scheme = "https"
	}
	basePath := strings.Trim(normalizeNodeBasePath(n.BasePath), "/")
	prefix := ""
	if basePath != "" {
		prefix = "/" + basePath
	}
	return scheme + "://" + nodeHost(n) + prefix + "/panel/node-api"
}

func nodeSetAuthHeaders(req *http.Request, apiKey string) {
	req.Header.Set("X-Node-Key", apiKey)
	req.Header.Set("Authorization", "Bearer "+apiKey)
}

func (s *NodeService) newNodeAPIRequest(ctx context.Context, n *model.Node, method, path string, body io.Reader, contentType string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, s.nodeAPIBase(n)+path, body)
	if err != nil {
		return nil, err
	}
	nodeSetAuthHeaders(req, n.ApiKey)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Accept", "application/json")
	return req, nil
}

func decodeNodeAPIEnvelope(resp *http.Response) (nodeAPIEnvelope, error) {
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nodeAPIEnvelope{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return nodeAPIEnvelope{}, fmt.Errorf("node API returned HTTP %d", resp.StatusCode)
	}
	var env nodeAPIEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nodeAPIEnvelope{}, fmt.Errorf("invalid node API response: %w", err)
	}
	if !env.Success {
		msg := env.Msg
		if msg == "" {
			msg = "node API request failed"
		}
		return env, errors.New(msg)
	}
	return env, nil
}

func (s *NodeService) apiNodeCall(n *model.Node, method, path string, timeout time.Duration) (nodeAPIEnvelope, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := s.newNodeAPIRequest(ctx, n, method, path, nil, "")
	if err != nil {
		return nodeAPIEnvelope{}, err
	}
	resp, err := newNodeHTTPClient(timeout).Do(req)
	if err != nil {
		return nodeAPIEnvelope{}, err
	}
	return decodeNodeAPIEnvelope(resp)
}

func (s *NodeService) apiNodeStatus(n *model.Node) NodeStatus {
	start := time.Now()
	st := NodeStatus{Method: n.Method, Address: nodeHost(n)}
	env, err := s.apiNodeCall(n, http.MethodGet, "/info", 10*time.Second)
	if err != nil {
		st.Error = err.Error()
		st.CheckedAt = time.Now().UnixMilli()
		return st
	}
	if err := json.Unmarshal(env.Obj, &st); err != nil {
		st.Error = "invalid node status payload: " + err.Error()
		st.CheckedAt = time.Now().UnixMilli()
		return st
	}
	st.Online = true
	st.Method = n.Method
	st.Address = nodeHost(n)
	st.LatencyMs = float64(time.Since(start).Microseconds()) / 1000.0
	st.CheckedAt = time.Now().UnixMilli()
	return st
}

// --- SSH status -------------------------------------------------------------

func (s *NodeService) sshNodeStatus(n *model.Node) NodeStatus {
	st := NodeStatus{Method: n.Method, Address: nodeHost(n)}
	client, err := s.dialSSH(n)
	if err != nil {
		st.Error = err.Error()
		st.CheckedAt = time.Now().UnixMilli()
		return st
	}
	defer client.Close()
	start := time.Now()

	infoOut, infoStdErr, infoErr := s.runSSHCommand(client, remoteCommand(`"$BIN" info --json --no-ip`), nil, 8*time.Second)
	metricsOut, _, metricsErr := s.runSSHCommand(client, sshMetricsScript, nil, 10*time.Second)
	if infoErr != nil && metricsErr != nil {
		msg := infoErr.Error()
		if s := strings.TrimSpace(string(infoStdErr)); s != "" {
			msg += ": " + s
		}
		st.Error = "SSH command failed: " + msg
		st.CheckedAt = time.Now().UnixMilli()
		return st
	}

	st.Online = true
	if metricsErr == nil {
		st = parseSSHMetrics(string(metricsOut))
		st.Online = true
	}

	if infoErr == nil {
		var info struct {
			Version       string `json:"version"`
			SystemdUnit   string `json:"systemdUnit"`
			SystemdState  string `json:"systemdState"`
			SystemdActive bool   `json:"systemdActive"`
			PanelRunning  bool   `json:"panelRunning"`
		}
		if jerr := json.Unmarshal(infoOut, &info); jerr == nil {
			st.PanelVersion = info.Version
			st.PanelRunning = info.PanelRunning
			if info.SystemdState != "" {
				st.SystemdState = info.SystemdState
			}
		} else if st.Error == "" {
			st.Error = "invalid info output from remote panel: " + jerr.Error()
		}
	} else if st.Error == "" {
		st.Error = "panel info failed over SSH: " + infoErr.Error()
	}

	coresOut, _, coresErr := s.runSSHCommand(client, remoteCommand(`"$BIN" ctl cores.status --json`), nil, 8*time.Second)
	if coresErr == nil {
		var res struct {
			OK    bool `json:"ok"`
			Cores []struct {
				Name     string `json:"name"`
				State    string `json:"state"`
				Version  string `json:"version"`
				Inbounds int    `json:"inbounds"`
			} `json:"cores"`
		}
		if json.Unmarshal(coresOut, &res) == nil && res.OK {
			for _, c := range res.Cores {
				if c.Name == "xray" {
					st.XrayState = c.State
					st.XrayVersion = c.Version
					st.Inbounds = c.Inbounds
					break
				}
			}
		}
	} else if st.Error == "" {
		st.Error = "xray status failed over SSH: " + coresErr.Error()
	}

	st.LatencyMs = float64(time.Since(start).Microseconds()) / 1000.0
	st.Method = n.Method
	st.Address = nodeHost(n)
	st.CheckedAt = time.Now().UnixMilli()
	return st
}

// --- ping / latency / jitter / packet loss ---------------------------------

func (s *NodeService) apiPingOnceWithClient(n *model.Node, client *http.Client) error {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	req, err := s.newNodeAPIRequest(ctx, n, http.MethodGet, "/ping", nil, "")
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	_, err = decodeNodeAPIEnvelope(resp)
	return err
}

func (s *NodeService) sshPingWithClient(client *ssh.Client) error {
	out, _, err := s.runSSHCommand(client, remoteCommand(`"$BIN" ctl ping --json`), nil, 6*time.Second)
	if err != nil {
		return err
	}
	var res struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return err
	}
	if !res.OK {
		if res.Error == "" {
			res.Error = "remote ping failed"
		}
		return errors.New(res.Error)
	}
	return nil
}

// PingNode runs count sequential probes over the node link and returns latency
// (min/avg/max), jitter (mean absolute consecutive RTT difference) and packet
// loss (failed probes / sent).
func (s *NodeService) PingNode(id int, count int) (NodePingResult, error) {
	n, err := s.loadNode(id)
	if err != nil {
		return NodePingResult{}, err
	}
	if count <= 0 {
		count = 8
	}
	if count > 30 {
		count = 30
	}
	res := NodePingResult{NodeId: id, Sent: count, Samples: []float64{}}
	var sum float64
	// One transport for the whole burst: an API burst keeps its HTTP connection
	// alive, and an SSH burst opens a single SSH session and reuses it, so the
	// probes measure the network path instead of a fresh handshake each time.
	var sshClient *ssh.Client
	var apiClient *http.Client
	if n.Method == NodeMethodSSH {
		client, derr := s.dialSSH(n)
		if derr == nil {
			sshClient = client
			defer client.Close()
		}
	} else {
		apiClient = newNodeHTTPClient(6 * time.Second)
		apiClient.CloseIdleConnections()
		defer apiClient.CloseIdleConnections()
	}
	for i := 0; i < count; i++ {
		if i > 0 {
			time.Sleep(150 * time.Millisecond)
		}
		start := time.Now()
		var perr error
		switch {
		case n.Method == NodeMethodSSH && sshClient == nil:
			perr = errors.New("SSH connection failed")
		case n.Method == NodeMethodSSH:
			perr = s.sshPingWithClient(sshClient)
		default:
			perr = s.apiPingOnceWithClient(n, apiClient)
		}
		if perr != nil {
			continue
		}
		ms := float64(time.Since(start).Microseconds()) / 1000.0
		res.Samples = append(res.Samples, ms)
		sum += ms
	}
	res.Received = len(res.Samples)
	res.CheckedAt = time.Now().UnixMilli()
	if res.Received > 0 {
		res.MinMs = res.Samples[0]
		res.MaxMs = res.Samples[0]
		for _, v := range res.Samples {
			if v < res.MinMs {
				res.MinMs = v
			}
			if v > res.MaxMs {
				res.MaxMs = v
			}
		}
		res.AvgMs = sum / float64(res.Received)
		res.AverageRTTMs = res.AvgMs
		if res.Received > 1 {
			var jitter float64
			for i := 1; i < res.Received; i++ {
				jitter += math.Abs(res.Samples[i] - res.Samples[i-1])
			}
			res.JitterMs = jitter / float64(res.Received-1)
		}
	}
	res.LossPercent = float64(res.Sent-res.Received) * 100.0 / float64(res.Sent)
	st := NodeStatus{
		Online:    res.Received > 0,
		LatencyMs: res.AvgMs,
		CheckedAt: res.CheckedAt,
	}
	if res.Received == 0 {
		st.Error = "all probes failed"
	}
	s.recordNodeCheck(id, st)
	return res, nil
}

// --- remote restarts --------------------------------------------------------

// RestartNodeXray restarts Xray on the remote node (API endpoint or ctl over SSH).
func (s *NodeService) RestartNodeXray(id int) error {
	n, err := s.loadNode(id)
	if err != nil {
		return err
	}
	if n.Method == NodeMethodSSH {
		client, err := s.dialSSH(n)
		if err != nil {
			return err
		}
		defer client.Close()
		out, _, err := s.runSSHCommand(client, remoteCommand(`"$BIN" ctl xray.restart --json`), nil, 20*time.Second)
		if err != nil {
			return err
		}
		var res struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		}
		if err := json.Unmarshal(out, &res); err != nil {
			return fmt.Errorf("invalid remote response: %w", err)
		}
		if !res.OK {
			if res.Error == "" {
				res.Error = "remote xray restart failed"
			}
			return errors.New(res.Error)
		}
		return nil
	}
	_, err = s.apiNodeCall(n, http.MethodPost, "/restart/xray", 25*time.Second)
	return err
}

// RestartNodePanel restarts the remote panel service. Over SSH it resolves the
// configured unit name via `info --get systemdUnit` before restarting, so a
// renamed service still works and a missing unit falls back to vpn-ui.
func (s *NodeService) RestartNodePanel(id int) error {
	n, err := s.loadNode(id)
	if err != nil {
		return err
	}
	if n.Method == NodeMethodSSH {
		client, err := s.dialSSH(n)
		if err != nil {
			return err
		}
		defer client.Close()
		// Preferred path: the live panel restarts itself over its control socket,
		// which works whether or not systemd supervises it.
		out, _, ctlErr := s.runSSHCommand(client, remoteCommand(`"$BIN" ctl panel.restart --json`), nil, 10*time.Second)
		if ctlErr == nil {
			var res struct {
				OK    bool   `json:"ok"`
				Error string `json:"error"`
			}
			if json.Unmarshal(out, &res) == nil && res.OK {
				return nil
			}
		}
		// Fallback for a panel that is not running (so the socket is gone).
		cmd := remoteCommand(`UNIT=$("$BIN" info --get systemdUnit 2>/dev/null | tr -d '[:space:]'); [ -n "$UNIT" ] || UNIT=vpn-ui; systemctl restart "$UNIT"`)
		if _, _, err := s.runSSHCommand(client, cmd, nil, 25*time.Second); err != nil {
			if ctlErr != nil {
				return fmt.Errorf("panel restart failed: %v (systemctl fallback: %w)", ctlErr, err)
			}
			return err
		}
		return nil
	}
	_, err = s.apiNodeCall(n, http.MethodPost, "/restart/panel", 10*time.Second)
	return err
}

// NodeInbounds lists the inbounds currently configured on a node.
func (s *NodeService) NodeInbounds(id int) ([]model.Inbound, error) {
	n, err := s.loadNode(id)
	if err != nil {
		return nil, err
	}
	if n.Method == NodeMethodSSH {
		client, err := s.dialSSH(n)
		if err != nil {
			return nil, err
		}
		defer client.Close()
		out, _, err := s.runSSHCommand(client, remoteCommand(`"$BIN" ctl inbounds.export --json`), nil, 15*time.Second)
		if err != nil {
			return nil, err
		}
		return decodeCtlInbounds(out)
	}
	env, err := s.apiNodeCall(n, http.MethodGet, "/inbounds/export", 15*time.Second)
	if err != nil {
		return nil, err
	}
	return decodeInboundList(env.Obj)
}

func decodeInboundList(raw []byte) ([]model.Inbound, error) {
	var list []model.Inbound
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return []model.Inbound{}, nil
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("invalid inbound list: %w", err)
	}
	return list, nil
}

func decodeCtlInbounds(out []byte) ([]model.Inbound, error) {
	var res struct {
		OK       bool            `json:"ok"`
		Error    string          `json:"error"`
		Inbounds json.RawMessage `json:"inbounds"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, fmt.Errorf("invalid ctl response: %w", err)
	}
	if !res.OK {
		if res.Error == "" {
			res.Error = "remote inbound export failed"
		}
		return nil, errors.New(res.Error)
	}
	return decodeInboundList(res.Inbounds)
}
