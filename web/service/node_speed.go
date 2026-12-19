package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

const (
	DefaultNodeSpeedBytes = 8 << 20  // 8 MiB
	MaxNodeSpeedBytes     = 64 << 20 // 64 MiB cap so one click cannot saturate a link indefinitely
)

// NodeSpeedResult is one upload+download measurement against a node. Speeds
// are reported both in bytes/s and in megabits/s (the number operators read).
type NodeSpeedResult struct {
	NodeId          int     `json:"nodeId"`
	Bytes           int64   `json:"bytes"`
	UploadBps       float64 `json:"uploadBps"`
	DownloadBps     float64 `json:"downloadBps"`
	UploadMbps      float64 `json:"uploadMbps"`
	DownloadMbps    float64 `json:"downloadMbps"`
	UploadSeconds   float64 `json:"uploadSeconds"`
	DownloadSeconds float64 `json:"downloadSeconds"`
	CheckedAt       int64   `json:"checkedAt"`
}

// zeroReader yields size zero bytes without allocating them.
type zeroReader struct{ remaining int64 }

func (z *zeroReader) Read(p []byte) (int, error) {
	if z.remaining <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > z.remaining {
		p = p[:z.remaining]
	}
	for i := range p {
		p[i] = 0
	}
	z.remaining -= int64(len(p))
	return len(p), nil
}

func bpsToMbps(bps float64) float64 { return bps * 8.0 / 1_000_000.0 }

func (s *NodeService) apiSpeedUpload(n *model.Node, bytesN int64) (float64, float64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	body := &zeroReader{remaining: bytesN}
	req, err := s.newNodeAPIRequest(ctx, n, http.MethodPost, "/speed/upload", body, "application/octet-stream")
	if err != nil {
		return 0, 0, err
	}
	req.ContentLength = bytesN
	client := newNodeHTTPClient(90 * time.Second)
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return 0, 0, err
	}
	_, derr := decodeNodeAPIEnvelope(resp)
	elapsed := time.Since(start).Seconds()
	if derr != nil {
		return 0, 0, derr
	}
	if elapsed <= 0 {
		elapsed = 0.000001
	}
	return float64(bytesN) / elapsed, elapsed, nil
}

func (s *NodeService) apiSpeedDownload(n *model.Node, bytesN int64) (float64, float64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	req, err := s.newNodeAPIRequest(ctx, n, http.MethodGet, "/speed/download?bytes="+strconv.FormatInt(bytesN, 10), nil, "")
	if err != nil {
		return 0, 0, err
	}
	client := newNodeHTTPClient(90 * time.Second)
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, 0, fmt.Errorf("node speed download returned HTTP %d", resp.StatusCode)
	}
	copied, cerr := io.CopyN(io.Discard, resp.Body, bytesN)
	elapsed := time.Since(start).Seconds()
	if cerr != nil {
		return 0, 0, fmt.Errorf("speed download interrupted after %d/%d bytes: %w", copied, bytesN, cerr)
	}
	if elapsed <= 0 {
		elapsed = 0.000001
	}
	return float64(bytesN) / elapsed, elapsed, nil
}

func (s *NodeService) sshSpeedDownload(n *model.Node, bytesN int64) (float64, float64, error) {
	client, err := s.dialSSH(n)
	if err != nil {
		return 0, 0, err
	}
	defer client.Close()
	session, err := client.NewSession()
	if err != nil {
		return 0, 0, err
	}
	defer session.Close()
	stdout, err := session.StdoutPipe()
	if err != nil {
		return 0, 0, err
	}
	cmd := fmt.Sprintf("head -c %d /dev/zero", bytesN)
	start := time.Now()
	if err := session.Start(cmd); err != nil {
		return 0, 0, err
	}
	copied, cerr := io.CopyN(io.Discard, stdout, bytesN)
	waitErr := session.Wait()
	elapsed := time.Since(start).Seconds()
	if cerr != nil {
		return 0, 0, fmt.Errorf("SSH speed download interrupted after %d/%d bytes: %w", copied, bytesN, cerr)
	}
	if waitErr != nil {
		return 0, 0, waitErr
	}
	if elapsed <= 0 {
		elapsed = 0.000001
	}
	return float64(bytesN) / elapsed, elapsed, nil
}

func (s *NodeService) sshSpeedUpload(n *model.Node, bytesN int64) (float64, float64, error) {
	client, err := s.dialSSH(n)
	if err != nil {
		return 0, 0, err
	}
	defer client.Close()
	session, err := client.NewSession()
	if err != nil {
		return 0, 0, err
	}
	defer session.Close()
	stdin, err := session.StdinPipe()
	if err != nil {
		return 0, 0, err
	}
	if err := session.Start("cat > /dev/null"); err != nil {
		return 0, 0, err
	}
	start := time.Now()
	_, werr := io.Copy(stdin, &zeroReader{remaining: bytesN})
	closeErr := stdin.Close()
	waitErr := session.Wait()
	elapsed := time.Since(start).Seconds()
	if werr != nil {
		return 0, 0, werr
	}
	if closeErr != nil {
		return 0, 0, closeErr
	}
	if waitErr != nil {
		return 0, 0, waitErr
	}
	if elapsed <= 0 {
		elapsed = 0.000001
	}
	return float64(bytesN) / elapsed, elapsed, nil
}

// SpeedTestNode measures both directions over the node link. API nodes stream
// through the panel's speed endpoints; SSH nodes stream through `head -c` and
// `cat > /dev/null` over the SSH channel.
func (s *NodeService) SpeedTestNode(id int, sizeBytes int64) (NodeSpeedResult, error) {
	n, err := s.loadNode(id)
	if err != nil {
		return NodeSpeedResult{}, err
	}
	if sizeBytes <= 0 {
		sizeBytes = DefaultNodeSpeedBytes
	}
	if sizeBytes > MaxNodeSpeedBytes {
		return NodeSpeedResult{}, fmt.Errorf("speed test size cannot exceed %d MiB", MaxNodeSpeedBytes>>20)
	}
	res := NodeSpeedResult{NodeId: id, Bytes: sizeBytes}
	if n.Method == NodeMethodSSH {
		// Upload first so the download is not competing with its own upload.
		ub, us, uerr := s.sshSpeedUpload(n, sizeBytes)
		if uerr != nil {
			return res, fmt.Errorf("upload test failed: %w", uerr)
		}
		db, ds, derr := s.sshSpeedDownload(n, sizeBytes)
		if derr != nil {
			return res, fmt.Errorf("download test failed: %w", derr)
		}
		res.UploadBps, res.UploadSeconds = ub, us
		res.DownloadBps, res.DownloadSeconds = db, ds
	} else {
		ub, us, uerr := s.apiSpeedUpload(n, sizeBytes)
		if uerr != nil {
			return res, fmt.Errorf("upload test failed: %w", uerr)
		}
		db, ds, derr := s.apiSpeedDownload(n, sizeBytes)
		if derr != nil {
			return res, fmt.Errorf("download test failed: %w", derr)
		}
		res.UploadBps, res.UploadSeconds = ub, us
		res.DownloadBps, res.DownloadSeconds = db, ds
	}
	res.UploadMbps = bpsToMbps(res.UploadBps)
	res.DownloadMbps = bpsToMbps(res.DownloadBps)
	res.CheckedAt = time.Now().UnixMilli()
	return res, nil
}

// ParseSpeedSize is the exported entry point for the Nodes speed test form.
func ParseSpeedSize(raw string) (int64, error) { return parseSpeedSize(raw) }

// parseSpeedSize accepts "8MB", "8M", "1M", "1048576" or empty (default).
func parseSpeedSize(raw string) (int64, error) {
	raw = strings.ToUpper(strings.TrimSpace(raw))
	if raw == "" {
		return DefaultNodeSpeedBytes, nil
	}
	mult := int64(1)
	for _, suffix := range []struct {
		s string
		m int64
	}{{"MB", 1 << 20}, {"M", 1 << 20}, {"KB", 1 << 10}, {"K", 1 << 10}, {"B", 1}} {
		if strings.HasSuffix(raw, suffix.s) {
			mult = suffix.m
			raw = strings.TrimSuffix(raw, suffix.s)
			break
		}
	}
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || n <= 0 {
		return 0, errors.New("invalid speed test size")
	}
	return n * mult, nil
}
