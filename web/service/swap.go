package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/shirou/gopsutil/v4/mem"
	"golang.org/x/sys/unix"
)

// Swap management. The panel only ever owns one file (/swapfile-vpnui) and one
// marked line in /etc/fstab. Everything else on the host is reported read-only,
// except "turn swap off", which has to switch every active area off to be true.
//
// All commands run as root from the panel process. Every mutation is serialised
// by swapOpMu so two clicks can never race each other into leaving a half-created
// swapfile or a missing fstab line behind.

const (
	managedSwapPath        = "/swapfile-vpnui"
	managedSwapFstabMarker = "# vpn-ui-managed-swap"
	minSwapSizeMB          = 128
	maxSwapSizeMB          = 1048576 // 1 TiB sanity ceiling; free-space check is the real limit
	swapDiskHeadroomMB     = 64
)

var (
	swapFstabPath = "/etc/fstab"

	swapOpMu sync.Mutex

	swapStateMu sync.Mutex
	swapBusy    bool
)

// SwapEntry is one row of /proc/swaps.
type SwapEntry struct {
	Path      string `json:"path"`
	Type      string `json:"type"`
	SizeBytes uint64 `json:"sizeBytes"`
	UsedBytes uint64 `json:"usedBytes"`
	Managed   bool   `json:"managed"`
}

// SwapStatus is the full picture shown in the settings section.
type SwapStatus struct {
	Supported     bool        `json:"supported"`
	Enabled       bool        `json:"enabled"`
	TotalBytes    uint64      `json:"totalBytes"`
	UsedBytes     uint64      `json:"usedBytes"`
	FreeBytes     uint64      `json:"freeBytes"`
	TotalMB       int         `json:"totalMB"`
	UsedMB        int         `json:"usedMB"`
	ManagedPath   string      `json:"managedPath"`
	ManagedActive bool        `json:"managedActive"`
	ManagedSizeMB int         `json:"managedSizeMB"`
	FstabManaged  bool        `json:"fstabManaged"`
	MemTotalMB    int         `json:"memTotalMB"`
	DiskFreeMB    int         `json:"diskFreeMB"`
	Swaps         []SwapEntry `json:"swaps"`
	Busy          bool        `json:"busy"`
}

// SwapService reports and changes host swap.
type SwapService struct{}

func mbToBytes(mb int) uint64 {
	if mb <= 0 {
		return 0
	}
	return uint64(mb) * 1024 * 1024
}

func bytesToMB(b uint64) int {
	return int(b / (1024 * 1024))
}

func setSwapBusy(b bool) {
	swapStateMu.Lock()
	swapBusy = b
	swapStateMu.Unlock()
}

func isSwapBusy() bool {
	swapStateMu.Lock()
	defer swapStateMu.Unlock()
	return swapBusy
}

// validateSwapSizeMB accepts 0 (turn swap off) or a sane positive size.
func validateSwapSizeMB(mb int) error {
	if mb == 0 {
		return nil
	}
	if mb < minSwapSizeMB {
		return fmt.Errorf("swap size must be at least %d MB (or 0 to turn swap off)", minSwapSizeMB)
	}
	if mb > maxSwapSizeMB {
		return fmt.Errorf("swap size is too large (maximum %d MB)", maxSwapSizeMB)
	}
	return nil
}

// parseProcSwaps parses the body of /proc/swaps.
func parseProcSwaps(content string) []SwapEntry {
	entries := make([]SwapEntry, 0)
	lines := strings.Split(content, "\n")
	for i, line := range lines {
		if i == 0 { // header: Filename Type Size Used Priority
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		sizeKB, err1 := strconv.ParseUint(fields[2], 10, 64)
		usedKB, err2 := strconv.ParseUint(fields[3], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		path := fields[0]
		entries = append(entries, SwapEntry{
			Path:      path,
			Type:      fields[1],
			SizeBytes: sizeKB * 1024,
			UsedBytes: usedKB * 1024,
			Managed:   path == managedSwapPath,
		})
	}
	return entries
}

// parseMemTotalMB reads MemTotal from /proc/meminfo.
func parseMemTotalMB(meminfo string) int {
	for _, line := range strings.Split(meminfo, "\n") {
		if !strings.HasPrefix(line, "MemTotal:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			kb, err := strconv.ParseUint(fields[1], 10, 64)
			if err == nil {
				return int(kb / 1024)
			}
		}
	}
	return 0
}

// stripManagedFstab removes every managed swap line from an fstab body.
// It returns the cleaned body (ending in a newline, or empty) and whether a
// managed entry was present.
func stripManagedFstab(content string) (string, bool) {
	found := false
	kept := make([]string, 0)
	for _, raw := range strings.Split(content, "\n") {
		line := strings.TrimRight(raw, "\r")
		trimmed := strings.TrimSpace(line)
		if strings.Contains(trimmed, managedSwapFstabMarker) ||
			(strings.HasPrefix(trimmed, managedSwapPath+" ") || strings.HasPrefix(trimmed, managedSwapPath+"\t")) {
			found = true
			continue
		}
		kept = append(kept, line)
	}
	// Collapse trailing blank lines left by the removal, then end with exactly one newline.
	for len(kept) > 0 && strings.TrimSpace(kept[len(kept)-1]) == "" {
		kept = kept[:len(kept)-1]
	}
	if len(kept) == 0 {
		return "", found
	}
	return strings.Join(kept, "\n") + "\n", found
}

// writeManagedFstab adds or removes the managed swap line. want=true writes the
// entry; want=false removes it (and writes the file back only if it changed).
func writeManagedFstab(want bool) error {
	var data []byte
	mode := os.FileMode(0644)
	info, err := os.Stat(swapFstabPath)
	if err == nil {
		mode = info.Mode().Perm()
		data, err = os.ReadFile(swapFstabPath)
		if err != nil {
			return fmt.Errorf("read %s: %w", swapFstabPath, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat %s: %w", swapFstabPath, err)
	}

	cleaned, had := stripManagedFstab(string(data))
	if !want && !had {
		return nil
	}
	out := cleaned
	if want {
		// Keep a trailing newline, then add the marked entry.
		if out != "" && !strings.HasSuffix(out, "\n") {
			out += "\n"
		}
		out += managedSwapPath + " none swap sw 0 0 " + managedSwapFstabMarker + "\n"
	}
	if out == string(data) {
		return nil
	}

	dir := filepath.Dir(swapFstabPath)
	tmp, err := os.CreateTemp(dir, ".fstab-vpnui-*")
	if err != nil {
		return fmt.Errorf("create temp fstab: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp fstab: %w", err)
	}
	if _, err := tmp.WriteString(out); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp fstab: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp fstab: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp fstab: %w", err)
	}
	if err := os.Rename(tmpName, swapFstabPath); err != nil {
		return fmt.Errorf("replace %s: %w", swapFstabPath, err)
	}
	cleanup = false
	return nil
}

func fstabHasManaged() bool {
	data, err := os.ReadFile(swapFstabPath)
	if err != nil {
		return false
	}
	_, had := stripManagedFstab(string(data))
	return had
}

func diskFreeAndTotalBytes(path string) (free, total uint64, err error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	bsize := uint64(st.Bsize)
	return st.Bavail * bsize, st.Blocks * bsize, nil
}

// runSwapCmd runs one host command with a timeout and returns trimmed combined output.
func runSwapCmd(timeout time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.CombinedOutput()
	msg := strings.TrimSpace(string(out))
	if ctx.Err() == context.DeadlineExceeded {
		return msg, fmt.Errorf("%s timed out after %s", name, timeout)
	}
	if err != nil {
		if msg != "" {
			return msg, fmt.Errorf("%s failed: %s", name, msg)
		}
		return msg, fmt.Errorf("%s failed: %w", name, err)
	}
	return msg, nil
}

// Status reads the current host swap state. It never mutates anything.
func (s *SwapService) Status() *SwapStatus {
	st := &SwapStatus{
		Supported:   runtime.GOOS == "linux",
		ManagedPath: managedSwapPath,
		Swaps:       []SwapEntry{},
		Busy:        isSwapBusy(),
	}
	if !st.Supported {
		return st
	}
	if info, err := mem.SwapMemory(); err == nil && info != nil {
		st.TotalBytes = info.Total
		st.UsedBytes = info.Used
		if info.Free <= info.Total {
			st.FreeBytes = info.Free
		} else {
			st.FreeBytes = 0
		}
	}
	if data, err := os.ReadFile("/proc/swaps"); err == nil {
		st.Swaps = parseProcSwaps(string(data))
		for _, e := range st.Swaps {
			if e.Managed {
				st.ManagedActive = true
				st.ManagedSizeMB = bytesToMB(e.SizeBytes)
			}
		}
		// Fall back to /proc/swaps if mem.SwapMemory failed.
		if st.TotalBytes == 0 {
			for _, e := range st.Swaps {
				st.TotalBytes += e.SizeBytes
				st.UsedBytes += e.UsedBytes
			}
			if st.TotalBytes >= st.UsedBytes {
				st.FreeBytes = st.TotalBytes - st.UsedBytes
			}
		}
	}
	st.Enabled = st.TotalBytes > 0
	st.TotalMB = bytesToMB(st.TotalBytes)
	st.UsedMB = bytesToMB(st.UsedBytes)
	if data, err := os.ReadFile("/proc/meminfo"); err == nil {
		st.MemTotalMB = parseMemTotalMB(string(data))
	}
	if free, _, err := diskFreeAndTotalBytes("/"); err == nil {
		st.DiskFreeMB = bytesToMB(free)
	}
	if fi, err := os.Stat(managedSwapPath); err == nil && fi.Mode().IsRegular() {
		if !st.ManagedActive {
			st.ManagedSizeMB = bytesToMB(uint64(fi.Size()))
		}
	}
	st.FstabManaged = fstabHasManaged()
	return st
}

// Apply sets the managed swap file to sizeMB (0 turns all swap off).
func (s *SwapService) Apply(sizeMB int) error {
	if runtime.GOOS != "linux" {
		return errors.New("swap management is only supported on Linux")
	}
	if err := validateSwapSizeMB(sizeMB); err != nil {
		return err
	}
	swapOpMu.Lock()
	defer swapOpMu.Unlock()
	if isSwapBusy() {
		return errors.New("another swap operation is already running")
	}
	setSwapBusy(true)
	defer setSwapBusy(false)

	if sizeMB == 0 {
		return applySwapOff()
	}
	return applySwapOn(sizeMB)
}

func applySwapOff() error {
	// swapoff -a is the only way to make the host truly have no swap when a
	// distribution swap partition or an older swapfile is also active.
	if hasAnyActiveSwap() {
		if _, err := runSwapCmd(5*time.Minute, "swapoff", "-a"); err != nil {
			return fmt.Errorf("could not turn swap off (memory may not be able to absorb used swap): %w", err)
		}
	}
	if err := os.Remove(managedSwapPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("swap is off, but removing %s failed: %w", managedSwapPath, err)
	}
	if err := writeManagedFstab(false); err != nil {
		return fmt.Errorf("swap is off, but updating %s failed: %w", swapFstabPath, err)
	}
	logger.Info("swap: turned off")
	return nil
}

func hasAnyActiveSwap() bool {
	data, err := os.ReadFile("/proc/swaps")
	if err != nil {
		return false
	}
	return len(parseProcSwaps(string(data))) > 0
}

func managedSwapActive() bool {
	data, err := os.ReadFile("/proc/swaps")
	if err != nil {
		return false
	}
	for _, e := range parseProcSwaps(string(data)) {
		if e.Managed {
			return true
		}
	}
	return false
}

func applySwapOn(sizeMB int) error {
	// Free-space check: an existing managed file is about to be replaced, so its
	// own blocks count as available. Keep a small headroom for filesystem metadata.
	freeBytes, _, err := diskFreeAndTotalBytes("/")
	if err != nil {
		return fmt.Errorf("could not read free disk space: %w", err)
	}
	reclaim := uint64(0)
	if fi, err := os.Stat(managedSwapPath); err == nil && fi.Mode().IsRegular() {
		reclaim = uint64(fi.Size())
	}
	need := mbToBytes(sizeMB)
	headroom := mbToBytes(swapDiskHeadroomMB)
	if freeBytes+reclaim < need+headroom {
		return fmt.Errorf("not enough free disk space: need %d MB, have %d MB",
			bytesToMB(need+headroom), bytesToMB(freeBytes+reclaim))
	}

	// Stop using the old managed file before replacing it.
	if managedSwapActive() {
		if _, err := runSwapCmd(3*time.Minute, "swapoff", managedSwapPath); err != nil {
			return fmt.Errorf("could not release the current swap file (memory may not be able to absorb it): %w", err)
		}
	}
	if err := os.Remove(managedSwapPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("could not remove old swap file: %w", err)
	}

	cleanupFile := func() {
		_ = os.Remove(managedSwapPath)
	}

	// Create the file: fallocate first (instant), dd fallback for filesystems
	// where fallocate is unsupported.
	created := false
	if _, err := exec.LookPath("fallocate"); err == nil {
		if msg, err := runSwapCmd(2*time.Minute, "fallocate", "-l", fmt.Sprintf("%dM", sizeMB), managedSwapPath); err == nil {
			created = true
		} else {
			logger.Warning("swap: fallocate failed, falling back to dd:", err, msg)
			cleanupFile()
		}
	}
	if !created {
		if _, err := runSwapCmd(15*time.Minute, "dd", "if=/dev/zero", "of="+managedSwapPath,
			"bs=1M", "count="+strconv.Itoa(sizeMB), "status=none", "conv=fsync"); err != nil {
			cleanupFile()
			return fmt.Errorf("could not create swap file: %w", err)
		}
	}
	if err := os.Chmod(managedSwapPath, 0600); err != nil {
		cleanupFile()
		return fmt.Errorf("could not set permissions on swap file: %w", err)
	}
	if msg, err := runSwapCmd(2*time.Minute, "mkswap", managedSwapPath); err != nil {
		cleanupFile()
		return fmt.Errorf("mkswap failed: %w (%s)", err, msg)
	}

	// Persist before activating so a failure cannot leave active-but-unrecorded swap.
	if err := writeManagedFstab(true); err != nil {
		cleanupFile()
		return fmt.Errorf("could not update %s: %w", swapFstabPath, err)
	}

	if _, err := runSwapCmd(time.Minute, "swapon", managedSwapPath); err != nil {
		_ = writeManagedFstab(false)
		cleanupFile()
		return fmt.Errorf("swapon failed: %w", err)
	}
	if !managedSwapActive() {
		_ = writeManagedFstab(false)
		return errors.New("swapon reported success but the swap file is not active")
	}
	logger.Info("swap: managed swap file is now", sizeMB, "MB")
	return nil
}
