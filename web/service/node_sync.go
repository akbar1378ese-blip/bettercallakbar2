package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// NodeSyncResult reports what one sync operation changed on the receiving panel.
type NodeSyncResult struct {
	Total     int      `json:"total"`
	Created   int      `json:"created"`
	Updated   int      `json:"updated"`
	Failed    int      `json:"failed"`
	Errors    []string `json:"errors,omitempty"`
	Restarted bool     `json:"restarted"`
}

// ExportInbounds returns the selected inbounds (all when ids is empty) in the
// shape used for sync and for the ctl `inbounds.export` command.
func (s *NodeService) ExportInbounds(ids []int) ([]model.Inbound, error) {
	var inboundService InboundService
	all, err := inboundService.GetAllInbounds()
	if err != nil {
		return nil, err
	}
	want := make(map[int]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	out := make([]model.Inbound, 0, len(all))
	for _, ib := range all {
		if ib == nil {
			continue
		}
		if len(want) > 0 && !want[ib.Id] {
			continue
		}
		cp := *ib
		// ClientStats is a live runtime view, not configuration; never ship it.
		cp.ClientStats = nil
		out = append(out, cp)
	}
	return out, nil
}

func syncedInboundTag(ib *model.Inbound) string {
	if t := strings.TrimSpace(ib.Tag); t != "" {
		return t
	}
	if ib.Listen == "" || ib.Listen == "0.0.0.0" || ib.Listen == "::" || ib.Listen == "::0" {
		return fmt.Sprintf("inbound-%d", ib.Port)
	}
	return fmt.Sprintf("inbound-%s:%d", ib.Listen, ib.Port)
}

// ApplyInboundSync upserts a batch of inbound configurations into THIS panel.
// Matching is by tag first (stable across panels), then by id only when the row
// with that id already carries the same tag. Each inbound goes through the same
// AddInbound/UpdateInbound validation as the UI; Xray is restarted once at the
// end if any change asked for it. Per-inbound failures do not abort the rest.
func (s *NodeService) ApplyInboundSync(items []model.Inbound) (NodeSyncResult, error) {
	var inboundService InboundService
	res := NodeSyncResult{Total: len(items), Errors: []string{}}
	if len(items) == 0 {
		return res, nil
	}
	db := database.GetDB()
	needRestart := false
	for i := range items {
		src := items[i]
		src.ClientStats = nil
		tag := syncedInboundTag(&src)
		src.Tag = tag

		var existing model.Inbound
		err := db.Where("tag = ?", tag).First(&existing).Error
		if err != nil && src.Id > 0 {
			// Fall back to id match only if that row carries the same tag.
			if e := db.First(&existing, src.Id).Error; e == nil && strings.TrimSpace(existing.Tag) == tag {
				err = nil
			}
		}
		if err == nil {
			// Update the existing row in place, preserving owning admin and the
			// node's own traffic counters.
			src.Id = existing.Id
			src.UserId = existing.UserId
			src.Up = existing.Up
			src.Down = existing.Down
			src.AllTime = existing.AllTime
			src.LastTrafficResetTime = existing.LastTrafficResetTime
			_, nr, uerr := inboundService.UpdateInbound(&src)
			if uerr != nil {
				res.Failed++
				res.Errors = append(res.Errors, fmt.Sprintf("%s: %v", tag, uerr))
				continue
			}
			res.Updated++
			if nr {
				needRestart = true
			}
			continue
		}
		src.Id = 0
		src.UserId = 0
		src.Up, src.Down, src.AllTime = 0, 0, 0
		src.LastTrafficResetTime = 0
		_, nr, aerr := inboundService.AddInbound(&src)
		if aerr != nil {
			res.Failed++
			res.Errors = append(res.Errors, fmt.Sprintf("%s: %v", tag, aerr))
			continue
		}
		res.Created++
		if nr {
			needRestart = true
		}
	}
	if needRestart {
		var xrayService XrayService
		if rerr := xrayService.RestartXray(true); rerr != nil {
			res.Failed++
			res.Errors = append(res.Errors, "xray restart: "+rerr.Error())
		} else {
			res.Restarted = true
		}
	}
	if res.Created+res.Updated == 0 {
		if len(res.Errors) > 0 {
			return res, errors.New(strings.Join(res.Errors, "; "))
		}
		return res, errors.New("no inbounds were applied")
	}
	return res, nil
}

// PushInbounds sends the selected master inbounds to the node (through its node
// API or through `ctl inbounds.import` over SSH).
func (s *NodeService) PushInbounds(id int, inboundIds []int) (NodeSyncResult, error) {
	n, err := s.loadNode(id)
	if err != nil {
		return NodeSyncResult{}, err
	}
	items, err := s.ExportInbounds(inboundIds)
	if err != nil {
		return NodeSyncResult{}, err
	}
	if len(items) == 0 {
		return NodeSyncResult{}, errors.New("no inbounds selected")
	}
	payload, err := json.Marshal(items)
	if err != nil {
		return NodeSyncResult{}, err
	}
	if n.Method == NodeMethodSSH {
		client, err := s.dialSSH(n)
		if err != nil {
			return NodeSyncResult{}, err
		}
		defer client.Close()
		out, _, err := s.runSSHCommand(client, remoteCommand(`"$BIN" ctl inbounds.import --stdin --json`), payload, 45*time.Second)
		if err != nil {
			return NodeSyncResult{}, err
		}
		return decodeCtlSync(out)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	req, err := s.newNodeAPIRequest(ctx, n, http.MethodPost, "/inbounds/import", bytes.NewReader(payload), "application/json")
	if err != nil {
		return NodeSyncResult{}, err
	}
	resp, err := newNodeHTTPClient(45 * time.Second).Do(req)
	if err != nil {
		return NodeSyncResult{}, err
	}
	env, err := decodeNodeAPIEnvelope(resp)
	if err != nil {
		return NodeSyncResult{}, err
	}
	var res NodeSyncResult
	if len(env.Obj) > 0 {
		_ = json.Unmarshal(env.Obj, &res)
	}
	return res, nil
}

// PullInbounds fetches the node's inbounds and applies them to this master panel.
func (s *NodeService) PullInbounds(id int) (NodeSyncResult, error) {
	items, err := s.NodeInbounds(id)
	if err != nil {
		return NodeSyncResult{}, err
	}
	if len(items) == 0 {
		return NodeSyncResult{Errors: []string{}}, nil
	}
	return s.ApplyInboundSync(items)
}

func decodeCtlSync(out []byte) (NodeSyncResult, error) {
	var resp struct {
		OK    bool           `json:"ok"`
		Error string         `json:"error"`
		Sync  NodeSyncResult `json:"sync"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		return NodeSyncResult{}, fmt.Errorf("invalid ctl response: %w", err)
	}
	if !resp.OK {
		if resp.Error == "" {
			resp.Error = "remote inbound import failed"
		}
		return resp.Sync, errors.New(resp.Error)
	}
	return resp.Sync, nil
}

// readNodeBody is a helper for handlers that need a bounded body read.
func readNodeBody(r io.Reader, limit int64) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, limit+1))
}
