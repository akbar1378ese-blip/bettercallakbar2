package service

import (
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/config"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/load"
	"github.com/shirou/gopsutil/v4/mem"
)

// NodeStatus is the common shape both linking methods produce for the Nodes
// page: live specs and service state from a remote panel, normalised so the UI
// never has to care whether it arrived over the node API or over SSH.
type NodeStatus struct {
	Online        bool    `json:"online"`
	Method        string  `json:"method,omitempty"`
	Address       string  `json:"address,omitempty"`
	Hostname      string  `json:"hostname"`
	OS            string  `json:"os"`
	Kernel        string  `json:"kernel"`
	Arch          string  `json:"arch"`
	CpuModel      string  `json:"cpuModel"`
	CpuCores      int     `json:"cpuCores"`
	CpuPercent    float64 `json:"cpuPercent"`
	Load1         float64 `json:"load1"`
	Load5         float64 `json:"load5"`
	Load15        float64 `json:"load15"`
	MemTotal      uint64  `json:"memTotal"`
	MemUsed       uint64  `json:"memUsed"`
	SwapTotal     uint64  `json:"swapTotal"`
	SwapUsed      uint64  `json:"swapUsed"`
	DiskTotal     uint64  `json:"diskTotal"`
	DiskUsed      uint64  `json:"diskUsed"`
	Uptime        uint64  `json:"uptime"`
	PanelVersion  string  `json:"panelVersion"`
	PanelRunning  bool    `json:"panelRunning"`
	SystemdState  string  `json:"systemdState"`
	XrayState     string  `json:"xrayState"`
	XrayVersion   string  `json:"xrayVersion"`
	Inbounds      int     `json:"inbounds"`
	LatencyMs     float64 `json:"latencyMs"`
	CheckedAt     int64   `json:"checkedAt"`
	Error         string  `json:"error,omitempty"`
	UptimeSeconds uint64  `json:"-"`
}

// collectLocalNodeStatus builds this panel's own NodeStatus. It is deliberately
// lighter than ServerService.GetStatus: no public-IP lookups (a node API call
// must answer in well under a second) and no dashboard history.
func collectLocalNodeStatus() NodeStatus {
	now := time.Now()
	st := NodeStatus{
		Online:       true,
		PanelVersion: config.GetVersion(),
		PanelRunning: true,
		SystemdState: "unknown",
		XrayState:    string(Stop),
		Arch:         runtime.GOARCH,
		CheckedAt:    now.UnixMilli(),
	}
	if pct, err := cpu.Percent(120*time.Millisecond, false); err == nil && len(pct) > 0 {
		st.CpuPercent = pct[0]
	}
	if cores, err := cpu.Counts(true); err == nil {
		st.CpuCores = cores
	}
	if infos, err := cpu.Info(); err == nil && len(infos) > 0 {
		st.CpuModel = strings.TrimSpace(infos[0].ModelName)
	}
	if hi, err := host.Info(); err == nil && hi != nil {
		st.Hostname = hi.Hostname
		st.OS = strings.TrimSpace(strings.TrimSpace(hi.Platform) + " " + strings.TrimSpace(hi.PlatformVersion))
		st.Kernel = hi.KernelVersion
		st.Uptime = hi.Uptime
	}
	if av, err := load.Avg(); err == nil && av != nil {
		st.Load1, st.Load5, st.Load15 = av.Load1, av.Load5, av.Load15
	}
	if vm, err := mem.VirtualMemory(); err == nil && vm != nil {
		st.MemTotal, st.MemUsed = vm.Total, vm.Used
	}
	if sw, err := mem.SwapMemory(); err == nil && sw != nil {
		st.SwapTotal, st.SwapUsed = sw.Total, sw.Used
	}
	if du, err := disk.Usage("/"); err == nil && du != nil {
		st.DiskTotal, st.DiskUsed = du.Total, du.Used
	}
	var xrayService XrayService
	if xrayService.IsXrayRunning() {
		st.XrayState = string(Running)
	} else {
		st.XrayState = string(Stop)
	}
	st.XrayVersion = xrayService.GetXrayVersion()
	var sd SystemdService
	state := sd.ServiceState()
	if state.Available {
		if state.Active {
			st.SystemdState = "active"
		} else if !state.Installed {
			st.SystemdState = "not-installed"
		} else {
			st.SystemdState = "inactive"
		}
	} else {
		st.SystemdState = "no-systemd"
	}
	var count int64
	if db := database.GetDB(); db != nil {
		_ = db.Model(&model.Inbound{}).Count(&count).Error
	}
	st.Inbounds = int(count)
	return st
}

// parseKeyValueLines reads the `key=value` output of the SSH metrics script.
func parseKeyValueLines(out string) map[string]string {
	m := make(map[string]string)
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		m[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return m
}

func kvFloat(m map[string]string, key string) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(m[key]), 64)
	if err != nil {
		return 0
	}
	return v
}

func kvUint(m map[string]string, key string) uint64 {
	v, err := strconv.ParseUint(strings.TrimSpace(m[key]), 10, 64)
	if err != nil {
		return 0
	}
	return v
}

func kvInt(m map[string]string, key string) int {
	return int(kvUint(m, key))
}

// sshMetricsScript prints machine specs as key=value lines using only tools a
// minimal Linux server already has (/proc, free-form awk, df, uname). It avoids
// jq and python so an SSH link works on a stock box.
const sshMetricsScript = `export LC_ALL=C
echo "hostname=$(hostname 2>/dev/null)"
if [ -r /etc/os-release ]; then . /etc/os-release 2>/dev/null; echo "os=${PRETTY_NAME:-$NAME}"; fi
echo "kernel=$(uname -r 2>/dev/null)"
echo "arch=$(uname -m 2>/dev/null)"
echo "cpumodel=$(grep -m1 '^model name' /proc/cpuinfo 2>/dev/null | cut -d: -f2- | sed 's/^ *//')"
echo "cpucores=$(nproc 2>/dev/null || grep -c '^processor' /proc/cpuinfo 2>/dev/null)"
if [ -r /proc/loadavg ]; then set -- $(cat /proc/loadavg); echo "load1=$1"; echo "load5=$2"; echo "load15=$3"; fi
if [ -r /proc/uptime ]; then set -- $(cat /proc/uptime); echo "uptime=$1"; fi
if [ -r /proc/meminfo ]; then awk '/^MemTotal:/{t=$2} /^MemAvailable:/{a=$2} /^SwapTotal:/{st=$2} /^SwapFree:/{sf=$2} END{printf "memtotal=%d\nmemused=%d\nswaptotal=%d\nswapused=%d\n", t*1024, (t-a)*1024, st*1024, (st-sf)*1024}' /proc/meminfo; fi
df -Pk / 2>/dev/null | awk 'NR==2{printf "disktotal=%d\ndiskused=%d\n", $2*1024, ($2-$4)*1024}'
read _ u1 n1 s1 i1 w1 q1 sq1 st1 _ < /proc/stat
t1=$((u1+n1+s1+i1+w1+q1+sq1+st1)); id1=$((i1+w1))
sleep 0.2
read _ u2 n2 s2 i2 w2 q2 sq2 st2 _ < /proc/stat
t2=$((u2+n2+s2+i2+w2+q2+sq2+st2)); id2=$((i2+w2))
dt=$((t2-t1)); di=$((id2-id1))
if [ "$dt" -gt 0 ]; then echo "cpupct=$(( 1000*(dt-di)/dt ))"; else echo "cpupct=0"; fi
`

func parseSSHMetrics(out string) NodeStatus {
	kv := parseKeyValueLines(out)
	st := NodeStatus{
		Online:     true,
		Hostname:   kv["hostname"],
		OS:         kv["os"],
		Kernel:     kv["kernel"],
		Arch:       kv["arch"],
		CpuModel:   kv["cpumodel"],
		CpuCores:   kvInt(kv, "cpucores"),
		CpuPercent: kvFloat(kv, "cpupct") / 10.0,
		Load1:      kvFloat(kv, "load1"),
		Load5:      kvFloat(kv, "load5"),
		Load15:     kvFloat(kv, "load15"),
		MemTotal:   kvUint(kv, "memtotal"),
		MemUsed:    kvUint(kv, "memused"),
		SwapTotal:  kvUint(kv, "swaptotal"),
		SwapUsed:   kvUint(kv, "swapused"),
		DiskTotal:  kvUint(kv, "disktotal"),
		DiskUsed:   kvUint(kv, "diskused"),
		Uptime:     kvUint(kv, "uptime"),
		// Panel/xray fields are filled by the caller from `info --json` and
		// `ctl cores.status --json`.
		SystemdState: "unknown",
		XrayState:    "unknown",
	}
	return st
}
