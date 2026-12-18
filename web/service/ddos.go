package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v2/logger"
)

// DDoS guard: connection-flood detection and nftables source blocking.
//
// Design rules:
//   - When the guard is off, no background goroutine runs, `ss`/`nft` are never
//     spawned and no nftables table exists for it.
//   - When on, a goroutine samples TCP connections every few seconds. Any public
//     source IP holding at least `threshold` connections (established + SYN
//     receive queue) is auto-blocked when auto-block is enabled.
//   - Blocks live in an isolated nftables table `inet vpnui_ddos` with two
//     timeout sets (blocked4 / blocked6) and an input drop rule per family.
//   - Active blocks and their expiries are persisted as JSON in the settings
//     table so a panel restart or re-enable restores them.
//   - Every mutation is serialised by opMu; scans only hold mu while reading or
//     updating in-memory state (plus the quick nft element command).

const (
	ddosNftTable           = "vpnui_ddos"
	ddosDefaultThreshold   = 50
	ddosMinThreshold       = 3
	ddosMaxThreshold       = 10000
	ddosDefaultBlockMinute = 60
	ddosMinBlockMinutes    = 1
	ddosMaxBlockMinutes    = 43200 // 30 days
	ddosScanInterval       = 5 * time.Second
	ddosCmdTimeout         = 8 * time.Second
	ddosTopLimit           = 10
)

// DDoSConfig is the persisted user configuration.
type DDoSConfig struct {
	Enable       bool `json:"enable"`
	AutoBlock    bool `json:"autoBlock"`
	Threshold    int  `json:"threshold"`
	BlockMinutes int  `json:"blockMinutes"`
}

// DDoSBlock is one blocked IP range entry (single address) with its expiry.
type DDoSBlock struct {
	IP        string    `json:"ip"`
	Reason    string    `json:"reason"` // "auto" | "manual"
	CreatedAt time.Time `json:"createdAt"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// DDoSTalker is one row of the most recent connection count snapshot.
type DDoSTalker struct {
	IP      string `json:"ip"`
	Count   int    `json:"count"`
	Blocked bool   `json:"blocked"`
}

// DDoSStatus is returned to the dashboard.
type DDoSStatus struct {
	Enable           bool         `json:"enable"`
	AutoBlock        bool         `json:"autoBlock"`
	Threshold        int          `json:"threshold"`
	BlockMinutes     int          `json:"blockMinutes"`
	Running          bool         `json:"running"`
	NftAvailable     bool         `json:"nftAvailable"`
	Blocks           []DDoSBlock  `json:"blocks"`
	Top              []DDoSTalker `json:"top"`
	TotalConnections int          `json:"totalConnections"`
	UniqueIPs        int          `json:"uniqueIPs"`
	LastScan         time.Time    `json:"lastScan"`
	Error            string       `json:"error,omitempty"`
}

// DDoSUpdateRequest is a partial config update; nil fields keep their current value.
type DDoSUpdateRequest struct {
	Enable       *bool `json:"enable" form:"enable"`
	AutoBlock    *bool `json:"autoBlock" form:"autoBlock"`
	Threshold    *int  `json:"threshold" form:"threshold"`
	BlockMinutes *int  `json:"blockMinutes" form:"blockMinutes"`
}

type ddosGuardState struct {
	opMu sync.Mutex // serialises config changes / block edits / start / stop

	mu           sync.Mutex // guards everything below
	initialized  bool
	cfg          DDoSConfig
	running      bool
	stopCh       chan struct{}
	wg           sync.WaitGroup
	blocks       map[string]*DDoSBlock
	blocksLoaded bool
	top          []DDoSTalker
	totalConns   int
	uniqueIPs    int
	lastScan     time.Time
	lastErr      string
}

var ddosGuard = &ddosGuardState{blocks: make(map[string]*DDoSBlock)}

// DDoSGuardService is the controller-facing façade around the singleton guard.
type DDoSGuardService struct{}

func ddosClampConfig(cfg DDoSConfig) DDoSConfig {
	if cfg.Threshold <= 0 {
		cfg.Threshold = ddosDefaultThreshold
	}
	if cfg.Threshold < ddosMinThreshold {
		cfg.Threshold = ddosMinThreshold
	}
	if cfg.Threshold > ddosMaxThreshold {
		cfg.Threshold = ddosMaxThreshold
	}
	if cfg.BlockMinutes <= 0 {
		cfg.BlockMinutes = ddosDefaultBlockMinute
	}
	if cfg.BlockMinutes < ddosMinBlockMinutes {
		cfg.BlockMinutes = ddosMinBlockMinutes
	}
	if cfg.BlockMinutes > ddosMaxBlockMinutes {
		cfg.BlockMinutes = ddosMaxBlockMinutes
	}
	return cfg
}

func loadDDoSConfig() DDoSConfig {
	s := SettingService{}
	cfg := DDoSConfig{
		Enable:       false,
		AutoBlock:    true,
		Threshold:    ddosDefaultThreshold,
		BlockMinutes: ddosDefaultBlockMinute,
	}
	if v, err := s.getBool("ddosGuardEnable"); err == nil {
		cfg.Enable = v
	}
	if v, err := s.getBool("ddosGuardAutoBlock"); err == nil {
		cfg.AutoBlock = v
	}
	if v, err := s.getInt("ddosGuardThreshold"); err == nil {
		cfg.Threshold = v
	}
	if v, err := s.getInt("ddosGuardBlockMinutes"); err == nil {
		cfg.BlockMinutes = v
	}
	return ddosClampConfig(cfg)
}

func saveDDoSConfig(cfg DDoSConfig) error {
	s := SettingService{}
	if err := s.setBool("ddosGuardEnable", cfg.Enable); err != nil {
		return err
	}
	if err := s.setBool("ddosGuardAutoBlock", cfg.AutoBlock); err != nil {
		return err
	}
	if err := s.setInt("ddosGuardThreshold", cfg.Threshold); err != nil {
		return err
	}
	if err := s.setInt("ddosGuardBlockMinutes", cfg.BlockMinutes); err != nil {
		return err
	}
	return nil
}

// ------------------------------------------------------------------ IP checks

// normalizeBlockIP parses an IP, strips brackets/zones and canonicalises it.
func normalizeBlockIP(raw string) (string, net.IP, error) {
	raw = strings.TrimSpace(raw)
	raw = strings.TrimPrefix(raw, "[")
	raw = strings.TrimSuffix(raw, "]")
	if i := strings.Index(raw, "%"); i >= 0 {
		raw = raw[:i]
	}
	ip := net.ParseIP(raw)
	if ip == nil {
		return "", nil, errors.New("invalid IP address")
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	return ip.String(), ip, nil
}

var ddosCGNAT = func() *net.IPNet {
	_, n, _ := net.ParseCIDR("100.64.0.0/10")
	return n
}()

// isBlockableIP refuses addresses that would break the host or are meaningless.
func isBlockableIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.Equal(net.IPv4bcast) {
		return false
	}
	return true
}

// isPublicBlockableIP is the stricter check used before automatic blocking:
// only globally routed addresses, never private/CGNAT neighbours.
func isPublicBlockableIP(ip net.IP) bool {
	if !isBlockableIP(ip) || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	if v4 := ip.To4(); v4 != nil && ddosCGNAT.Contains(v4) {
		return false
	}
	return true
}

// parsePeerIP extracts the host part of an ss peer column (`1.2.3.4:443`,
// `[2001:db8::1]:443`, or already bare when the port is missing).
func parsePeerIP(peer string) net.IP {
	peer = strings.TrimSpace(peer)
	if peer == "" {
		return nil
	}
	host := ""
	if h, _, err := net.SplitHostPort(peer); err == nil {
		host = h
	} else if strings.HasPrefix(peer, "[") {
		if end := strings.Index(peer, "]"); end > 1 {
			host = peer[1:end]
		}
	} else if i := strings.LastIndex(peer, ":"); i > 0 && strings.Count(peer, ":") == 1 {
		host = peer[:i]
	} else {
		host = peer
	}
	if i := strings.Index(host, "%"); i >= 0 {
		host = host[:i]
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return nil
	}
	if v4 := ip.To4(); v4 != nil {
		return v4
	}
	return ip
}

// countSSConnections counts remote peers in `ss -Htn` output. With a state
// filter the columns are `Recv-Q Send-Q Local Peer`; if a state column is
// present anyway (older/newer ss), it is detected and skipped.
func countSSConnections(output string) (counts map[string]int, total int) {
	counts = make(map[string]int)
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		peerIdx := 3
		if len(fields) >= 5 && isSSStateName(fields[0]) {
			peerIdx = 4
		}
		ip := parsePeerIP(fields[peerIdx])
		if ip == nil {
			continue
		}
		// A failed or placeholder peer (0.0.0.0 / ::) is not a real attacker.
		if ip.IsUnspecified() {
			continue
		}
		counts[ip.String()]++
		total++
	}
	return counts, total
}

func isSSStateName(s string) bool {
	switch s {
	case "ESTAB", "ESTABLISHED", "SYN-RECV", "SYN-SENT", "CLOSE-WAIT", "TIME-WAIT",
		"FIN-WAIT-1", "FIN-WAIT-2", "LAST-ACK", "CLOSING", "CLOSED", "LISTEN", "UNCONN":
		return true
	}
	return false
}

// ------------------------------------------------------------------ commands

func ddosFindBinary(name string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	for _, dir := range []string{"/usr/sbin", "/sbin", "/usr/bin", "/bin"} {
		p := dir + "/" + name
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

func ddosRunCmd(name, stdin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), ddosCmdTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	msg := strings.TrimSpace(string(out))
	if ctx.Err() == context.DeadlineExceeded {
		return msg, fmt.Errorf("%s timed out after %s", name, ddosCmdTimeout)
	}
	if err != nil {
		if msg != "" {
			return msg, fmt.Errorf("%s", msg)
		}
		return msg, err
	}
	return msg, nil
}

func isNftMissingMsg(msg string) bool {
	low := strings.ToLower(msg)
	return strings.Contains(low, "no such file") ||
		strings.Contains(low, "does not exist") ||
		strings.Contains(low, "not found")
}

func ddosNftApplyTable() error {
	nft := ddosFindBinary("nft")
	if nft == "" {
		return errors.New("nftables (nft) is not installed on this host")
	}
	// Drop anything left from a previous run so the table is always clean.
	_, _ = ddosRunCmd(nft, "", "delete", "table", "inet", ddosNftTable)
	script := "add table inet " + ddosNftTable + "\n" +
		"add set inet " + ddosNftTable + " blocked4 { type ipv4_addr; flags timeout; }\n" +
		"add set inet " + ddosNftTable + " blocked6 { type ipv6_addr; flags timeout; }\n" +
		"add chain inet " + ddosNftTable + " input { type filter hook input priority -10; policy accept; }\n" +
		"add rule inet " + ddosNftTable + " input ip saddr @blocked4 drop\n" +
		"add rule inet " + ddosNftTable + " input ip6 saddr @blocked6 drop\n"
	if _, err := ddosRunCmd(nft, script, "-f", "-"); err != nil {
		return fmt.Errorf("could not create nftables rules: %v", err)
	}
	return nil
}

func ddosNftDeleteTable() error {
	nft := ddosFindBinary("nft")
	if nft == "" {
		return nil
	}
	if out, err := ddosRunCmd(nft, "", "delete", "table", "inet", ddosNftTable); err != nil {
		if isNftMissingMsg(out) || isNftMissingMsg(err.Error()) {
			return nil
		}
		return fmt.Errorf("could not remove nftables rules: %v", err)
	}
	return nil
}

func ddosNftSetFor(ip net.IP) string {
	if ip.To4() != nil {
		return "blocked4"
	}
	return "blocked6"
}

func ddosNftAddElement(canon string, ip net.IP, ttl time.Duration) error {
	nft := ddosFindBinary("nft")
	if nft == "" {
		return errors.New("nftables (nft) is not installed on this host")
	}
	secs := int(ttl.Round(time.Second) / time.Second)
	if secs < 1 {
		secs = 1
	}
	set := ddosNftSetFor(ip)
	// Remove an existing element first so the timeout is refreshed rather than
	// silently kept from the old entry (varies across nft versions).
	_, _ = ddosRunCmd(nft, "", "delete", "element", "inet", ddosNftTable, set, "{", canon, "}")
	if out, err := ddosRunCmd(nft, "", "add", "element", "inet", ddosNftTable, set, "{", canon, "timeout", fmt.Sprintf("%ds", secs), "}"); err != nil {
		if out != "" {
			return fmt.Errorf("could not block %s: %s", canon, out)
		}
		return fmt.Errorf("could not block %s: %v", canon, err)
	}
	return nil
}

func ddosNftDeleteElement(canon string, ip net.IP) error {
	nft := ddosFindBinary("nft")
	if nft == "" {
		return nil
	}
	set := ddosNftSetFor(ip)
	if out, err := ddosRunCmd(nft, "", "delete", "element", "inet", ddosNftTable, set, "{", canon, "}"); err != nil {
		if isNftMissingMsg(out) || isNftMissingMsg(err.Error()) {
			return nil
		}
		return fmt.Errorf("could not unblock %s: %v", canon, err)
	}
	return nil
}

// ddosSampleConnections runs `ss` for established and SYN-recv sockets and
// returns per-remote-IP counts.
func ddosSampleConnections() (map[string]int, int, error) {
	ss := ddosFindBinary("ss")
	if ss == "" {
		return nil, 0, errors.New("ss (iproute2) is not installed on this host")
	}
	counts := make(map[string]int)
	total := 0
	var firstErr error
	for _, state := range []string{"established", "syn-recv"} {
		out, err := ddosRunCmd(ss, "", "-Htn", "state", state)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		c, n := countSSConnections(out)
		for ip, v := range c {
			counts[ip] += v
		}
		total += n
	}
	return counts, total, firstErr
}

// ------------------------------------------------------------------ persistence

func (g *ddosGuardState) ensureBlocksLoadedLocked() {
	if g.blocksLoaded {
		return
	}
	g.blocksLoaded = true
	if g.blocks == nil {
		g.blocks = make(map[string]*DDoSBlock)
	}
	s := SettingService{}
	raw, err := s.getString("ddosGuardBlocks")
	if err != nil || strings.TrimSpace(raw) == "" {
		return
	}
	var list []DDoSBlock
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		logger.Warning("ddos: ignoring malformed persisted block list:", err)
		return
	}
	now := time.Now()
	for _, b := range list {
		canon, _, err := normalizeBlockIP(b.IP)
		if err != nil || b.IP == "" {
			continue
		}
		if !b.ExpiresAt.IsZero() && !b.ExpiresAt.After(now) {
			continue
		}
		bc := b
		bc.IP = canon
		if bc.Reason == "" {
			bc.Reason = "manual"
		}
		g.blocks[canon] = &bc
	}
}

func (g *ddosGuardState) pruneExpiredLocked(now time.Time) bool {
	changed := false
	for ip, b := range g.blocks {
		if !b.ExpiresAt.IsZero() && !b.ExpiresAt.After(now) {
			delete(g.blocks, ip)
			changed = true
		}
	}
	return changed
}

func (g *ddosGuardState) persistBlocksLocked() {
	list := make([]DDoSBlock, 0, len(g.blocks))
	for _, b := range g.blocks {
		list = append(list, *b)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].CreatedAt.Equal(list[j].CreatedAt) {
			return list[i].IP < list[j].IP
		}
		return list[i].CreatedAt.Before(list[j].CreatedAt)
	})
	data, err := json.Marshal(list)
	if err != nil {
		g.lastErr = "could not encode block list: " + err.Error()
		return
	}
	s := SettingService{}
	if err := s.setString("ddosGuardBlocks", string(data)); err != nil {
		g.lastErr = "could not persist block list: " + err.Error()
	}
}

// ------------------------------------------------------------------ lifecycle

// ensureInitLocked loads persisted state the first time the guard is touched.
// Caller must hold g.mu.
func (g *ddosGuardState) ensureInitLocked() {
	if g.initialized {
		return
	}
	g.initialized = true
	g.cfg = loadDDoSConfig()
	g.ensureBlocksLoadedLocked()
	if g.pruneExpiredLocked(time.Now()) {
		g.persistBlocksLocked()
	}
}

// InitDDoSGuard is called once at panel startup. When the guard is disabled it
// leaves the server alone apart from a best-effort cleanup of a stale table.
func InitDDoSGuard() {
	g := ddosGuard
	g.opMu.Lock()
	defer g.opMu.Unlock()

	g.mu.Lock()
	g.ensureInitLocked()
	cfg := g.cfg
	g.mu.Unlock()

	// Disabled: leave the host completely alone. No monitor goroutine, no ss
	// samples and no nft invocation. A disable through the API already removed
	// the table; a crash while enabled keeps Enable=true in settings, so the
	// next start takes the enabled branch instead.
	if !cfg.Enable {
		return
	}
	if err := g.startLocked(cfg); err != nil {
		logger.Warning("ddos: guard is enabled in settings but could not be started:", err)
	}
}

// startLocked applies firewall rules, restores persisted blocks and launches the
// monitor. Caller must hold g.opMu.
func (g *ddosGuardState) startLocked(cfg DDoSConfig) error {
	g.mu.Lock()
	if g.running {
		g.cfg = cfg
		g.mu.Unlock()
		return nil
	}
	g.mu.Unlock()

	if err := ddosNftApplyTable(); err != nil {
		g.mu.Lock()
		g.lastErr = err.Error()
		g.mu.Unlock()
		return err
	}

	// Restore unexpired blocks with their remaining lifetime.
	g.mu.Lock()
	now := time.Now()
	g.pruneExpiredLocked(now)
	restore := make([]DDoSBlock, 0, len(g.blocks))
	for _, b := range g.blocks {
		restore = append(restore, *b)
	}
	g.lastErr = ""
	g.mu.Unlock()

	for _, b := range restore {
		_, ip, err := normalizeBlockIP(b.IP)
		if err != nil {
			continue
		}
		ttl := time.Until(b.ExpiresAt)
		if ttl <= 0 {
			continue
		}
		if err := ddosNftAddElement(b.IP, ip, ttl); err != nil {
			g.mu.Lock()
			g.lastErr = err.Error()
			g.mu.Unlock()
		}
	}

	stopCh := make(chan struct{})
	g.mu.Lock()
	g.cfg = cfg
	g.running = true
	g.stopCh = stopCh
	g.top = nil
	g.totalConns = 0
	g.uniqueIPs = 0
	g.lastScan = time.Time{}
	g.wg.Add(1)
	g.mu.Unlock()

	go g.loop(stopCh)
	return nil
}

// stopLocked halts the monitor and removes the firewall table. Caller holds g.opMu.
func (g *ddosGuardState) stopLocked() error {
	g.mu.Lock()
	wasRunning := g.running
	stopCh := g.stopCh
	g.running = false
	g.stopCh = nil
	g.mu.Unlock()

	if wasRunning && stopCh != nil {
		close(stopCh)
		// Wait for any in-flight scan so it cannot re-add rules after teardown.
		g.wg.Wait()
	}
	err := ddosNftDeleteTable()

	g.mu.Lock()
	g.top = nil
	g.totalConns = 0
	g.uniqueIPs = 0
	g.lastScan = time.Time{}
	if err != nil {
		g.lastErr = err.Error()
	} else {
		g.lastErr = ""
	}
	g.mu.Unlock()
	return err
}

func (g *ddosGuardState) loop(stopCh chan struct{}) {
	defer g.wg.Done()
	ticker := time.NewTicker(ddosScanInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			g.scanOnce(stopCh)
		}
	}
}

// scanOnce samples connections, updates the attacker snapshot and auto-blocks
// anyone at or above the threshold when auto-block is on.
func (g *ddosGuardState) scanOnce(stopCh chan struct{}) {
	g.mu.Lock()
	if !g.running || g.stopCh != stopCh {
		g.mu.Unlock()
		return
	}
	cfg := g.cfg
	g.mu.Unlock()

	counts, total, err := ddosSampleConnections()
	if err != nil && len(counts) == 0 {
		g.mu.Lock()
		if g.running && g.stopCh == stopCh {
			g.lastErr = err.Error()
		}
		g.mu.Unlock()
		return
	}

	now := time.Now()

	g.mu.Lock()
	if !g.running || g.stopCh != stopCh {
		g.mu.Unlock()
		return
	}
	scanErr := ""
	if err != nil {
		// One of the two ss probes failed; keep the result of the other but show why.
		scanErr = err.Error()
	}
	g.lastScan = now
	g.totalConns = total
	g.uniqueIPs = len(counts)
	if scanErr == "" {
		g.lastErr = ""
	} else {
		g.lastErr = scanErr
	}

	// Expire stale in-memory blocks (nft expires the elements itself).
	changed := g.pruneExpiredLocked(now)

	// Refresh the snapshot shown on the dashboard.
	type kv struct {
		ip string
		n  int
	}
	ranked := make([]kv, 0, len(counts))
	for ip, n := range counts {
		ranked = append(ranked, kv{ip: ip, n: n})
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].n == ranked[j].n {
			return ranked[i].ip < ranked[j].ip
		}
		return ranked[i].n > ranked[j].n
	})
	if len(ranked) > ddosTopLimit {
		ranked = ranked[:ddosTopLimit]
	}
	top := make([]DDoSTalker, 0, len(ranked))
	for _, r := range ranked {
		_, blocked := g.blocks[r.ip]
		top = append(top, DDoSTalker{IP: r.ip, Count: r.n, Blocked: blocked})
	}
	g.top = top

	// Auto-block offenders. Iterate every observed IP, not only the top slice.
	if cfg.AutoBlock {
		for ipStr, n := range counts {
			if n < cfg.Threshold {
				continue
			}
			if _, already := g.blocks[ipStr]; already {
				continue
			}
			_, parsed, perr := normalizeBlockIP(ipStr)
			if perr != nil || !isPublicBlockableIP(parsed) {
				continue
			}
			ttl := time.Duration(cfg.BlockMinutes) * time.Minute
			if addErr := ddosNftAddElement(ipStr, parsed, ttl); addErr != nil {
				g.lastErr = addErr.Error()
				continue
			}
			g.blocks[ipStr] = &DDoSBlock{
				IP:        ipStr,
				Reason:    "auto",
				CreatedAt: now,
				ExpiresAt: now.Add(ttl),
			}
			changed = true
			// Reflect the new state in the snapshot too.
			for i := range g.top {
				if g.top[i].IP == ipStr {
					g.top[i].Blocked = true
				}
			}
		}
	}
	if changed {
		sort.Slice(g.top, func(i, j int) bool {
			if g.top[i].Count == g.top[j].Count {
				return g.top[i].IP < g.top[j].IP
			}
			return g.top[i].Count > g.top[j].Count
		})
		g.persistBlocksLocked()
	}
	g.mu.Unlock()
}

// ------------------------------------------------------------------ public API

func (s *DDoSGuardService) GetStatus() *DDoSStatus {
	g := ddosGuard
	g.mu.Lock()
	defer g.mu.Unlock()
	g.ensureInitLocked()

	st := &DDoSStatus{
		Enable:           g.cfg.Enable,
		AutoBlock:        g.cfg.AutoBlock,
		Threshold:        g.cfg.Threshold,
		BlockMinutes:     g.cfg.BlockMinutes,
		Running:          g.running,
		NftAvailable:     ddosFindBinary("nft") != "",
		TotalConnections: g.totalConns,
		UniqueIPs:        g.uniqueIPs,
		LastScan:         g.lastScan,
		Error:            g.lastErr,
		Blocks:           make([]DDoSBlock, 0, len(g.blocks)),
		Top:              make([]DDoSTalker, 0, len(g.top)),
	}
	now := time.Now()
	for _, b := range g.blocks {
		if !b.ExpiresAt.IsZero() && !b.ExpiresAt.After(now) {
			continue
		}
		st.Blocks = append(st.Blocks, *b)
	}
	sort.Slice(st.Blocks, func(i, j int) bool {
		if st.Blocks[i].ExpiresAt.Equal(st.Blocks[j].ExpiresAt) {
			return st.Blocks[i].IP < st.Blocks[j].IP
		}
		return st.Blocks[i].ExpiresAt.Before(st.Blocks[j].ExpiresAt)
	})
	if g.running {
		st.Top = append(st.Top, g.top...)
	}
	return st
}

// UpdateConfig applies a partial configuration change, starting or stopping the
// guard as needed.
func (s *DDoSGuardService) UpdateConfig(req DDoSUpdateRequest) (*DDoSStatus, error) {
	g := ddosGuard
	g.opMu.Lock()
	defer g.opMu.Unlock()

	g.mu.Lock()
	g.ensureInitLocked()
	cfg := g.cfg
	g.mu.Unlock()

	next := cfg
	if req.Enable != nil {
		next.Enable = *req.Enable
	}
	if req.AutoBlock != nil {
		next.AutoBlock = *req.AutoBlock
	}
	if req.Threshold != nil {
		v := *req.Threshold
		if v < ddosMinThreshold || v > ddosMaxThreshold {
			return nil, fmt.Errorf("threshold must be between %d and %d connections", ddosMinThreshold, ddosMaxThreshold)
		}
		next.Threshold = v
	}
	if req.BlockMinutes != nil {
		v := *req.BlockMinutes
		if v < ddosMinBlockMinutes || v > ddosMaxBlockMinutes {
			return nil, fmt.Errorf("block duration must be between %d and %d minutes", ddosMinBlockMinutes, ddosMaxBlockMinutes)
		}
		next.BlockMinutes = v
	}
	next = ddosClampConfig(next)

	if next.Enable {
		if err := g.startLocked(next); err != nil {
			return nil, err
		}
		if err := saveDDoSConfig(next); err != nil {
			_ = g.stopLocked()
			g.mu.Lock()
			g.cfg = cfg
			g.mu.Unlock()
			return nil, fmt.Errorf("could not save DDoS settings: %w", err)
		}
		g.mu.Lock()
		g.cfg = next
		g.mu.Unlock()
		return s.GetStatus(), nil
	}

	var stopErr error
	g.mu.Lock()
	wasActive := g.running || g.cfg.Enable
	g.mu.Unlock()
	if wasActive {
		stopErr = g.stopLocked()
	}
	if err := saveDDoSConfig(next); err != nil {
		return nil, fmt.Errorf("could not save DDoS settings: %w", err)
	}
	g.mu.Lock()
	g.cfg = next
	g.mu.Unlock()
	if stopErr != nil {
		return s.GetStatus(), stopErr
	}
	return s.GetStatus(), nil
}

// Block adds a manual block for the given duration (0 uses the configured default).
func (s *DDoSGuardService) Block(ip string, minutes int) error {
	g := ddosGuard
	canon, parsed, err := normalizeBlockIP(ip)
	if err != nil {
		return err
	}
	if !isBlockableIP(parsed) {
		return errors.New("this IP address cannot be blocked")
	}
	if minutes != 0 && (minutes < ddosMinBlockMinutes || minutes > ddosMaxBlockMinutes) {
		return fmt.Errorf("block duration must be between %d and %d minutes", ddosMinBlockMinutes, ddosMaxBlockMinutes)
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	g.ensureInitLocked()
	if !g.running {
		return errors.New("enable DDoS guard before blocking IPs")
	}
	if minutes <= 0 {
		minutes = g.cfg.BlockMinutes
	}
	now := time.Now()
	ttl := time.Duration(minutes) * time.Minute
	if err := ddosNftAddElement(canon, parsed, ttl); err != nil {
		g.lastErr = err.Error()
		return err
	}
	g.blocks[canon] = &DDoSBlock{
		IP:        canon,
		Reason:    "manual",
		CreatedAt: now,
		ExpiresAt: now.Add(ttl),
	}
	g.persistBlocksLocked()
	return nil
}

// Unblock removes a manual or automatic block immediately.
func (s *DDoSGuardService) Unblock(ip string) error {
	g := ddosGuard
	canon, parsed, err := normalizeBlockIP(ip)
	if err != nil {
		return err
	}
	if !isBlockableIP(parsed) {
		return errors.New("this IP address cannot be unblocked")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.ensureInitLocked()
	if g.running {
		if err := ddosNftDeleteElement(canon, parsed); err != nil {
			g.lastErr = err.Error()
			return err
		}
	}
	if _, ok := g.blocks[canon]; ok {
		delete(g.blocks, canon)
		g.persistBlocksLocked()
	}
	if g.top != nil {
		for i := range g.top {
			if g.top[i].IP == canon {
				g.top[i].Blocked = false
			}
		}
	}
	return nil
}
