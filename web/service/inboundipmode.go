package service

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/xray"
)

// Per-inbound outbound address family.
//
// Xray has no per-inbound dialer socket option: sockopt.domainStrategy and
// sendThrough live on an OUTBOUND. So an inbound that asks for IPv4 or IPv6 is
// given a synthesized freedom outbound carrying that family (ForceIPv4 /
// ForceIPv6 in both the freedom settings and the dialer sockopt, plus a
// family-specific sendThrough) and a routing rule that sends that inbound's
// traffic to it.
//
// The rule is placed AFTER any existing rule that targets a blackhole outbound
// and BEFORE every other rule. Two reasons:
//   - The operator's block lists (private ranges, bittorrent, ad domains routed
//     to a blackhole) must keep winning, or an inbound set to IPv4 would become
//     a way around them.
//   - A catch-all "send everything to my proxy" rule must not swallow the mode
//     select, which is the whole point of setting it; the family outbound is a
//     direct egress, so selecting IPv4/IPv6 explicitly outranks a generic proxy
//     rule for that inbound.
//
// "default" adds nothing at all: no outbound, no rule and no re-marshal, so a
// panel that never touches the selector keeps a byte-identical config.
const (
	InboundIPModeDefault = "default"
	InboundIPModeIPv4    = "ipv4"
	InboundIPModeIPv6    = "ipv6"

	inboundIPModeTagPrefix = "inbound-ipmode-"
)

// NormalizeInboundIPMode canonicalizes the selector value and rejects typos so
// a bad API body cannot be stored and then silently ignored at config build.
func NormalizeInboundIPMode(mode string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", InboundIPModeDefault, "auto":
		return InboundIPModeDefault, nil
	case InboundIPModeIPv4, "v4", "4":
		return InboundIPModeIPv4, nil
	case InboundIPModeIPv6, "v6", "6":
		return InboundIPModeIPv6, nil
	}
	return "", fmt.Errorf("invalid inbound IP mode %q (want default, ipv4 or ipv6)", mode)
}

func inboundIPModeForce(mode string) (force string, sendThrough string, ok bool) {
	switch mode {
	case InboundIPModeIPv4:
		return "ForceIPv4", "0.0.0.0", true
	case InboundIPModeIPv6:
		return "ForceIPv6", "::", true
	}
	return "", "", false
}

type inboundIPModeTarget struct {
	inboundTag  string
	mode        string
	outboundTag string
}

// applyInboundIPModes synthesizes the per-inbound family outbounds and routing
// rules into an already-built Xray config. It is idempotent: every call strips
// the pieces it wrote on the previous build before writing the current set, and
// leaves OutboundConfigs/RouterConfig untouched when no inbound selects a mode.
func applyInboundIPModes(config *xray.Config, inbounds []*model.Inbound) error {
	if config == nil {
		return nil
	}

	targets := make([]inboundIPModeTarget, 0)
	seenTag := map[string]bool{}
	for _, inbound := range inbounds {
		if inbound == nil || !inbound.Enable || inbound.Tag == "" || seenTag[inbound.Tag] {
			continue
		}
		mode, err := NormalizeInboundIPMode(inbound.IPMode)
		if err != nil {
			// A hand-edited / imported row with a bad value must not break config
			// generation; it simply behaves as default.
			continue
		}
		if mode == InboundIPModeDefault {
			continue
		}
		seenTag[inbound.Tag] = true
		targets = append(targets, inboundIPModeTarget{
			inboundTag:  inbound.Tag,
			mode:        mode,
			outboundTag: inboundIPModeTagPrefix + mode + "-" + inbound.Tag,
		})
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].inboundTag < targets[j].inboundTag })

	var outbounds []map[string]any
	if len(config.OutboundConfigs) > 0 {
		if err := json.Unmarshal(config.OutboundConfigs, &outbounds); err != nil {
			return err
		}
	}

	blockedTags := map[string]bool{}
	keptOutbounds := make([]map[string]any, 0, len(outbounds)+len(targets))
	staleOutbound := false
	for _, ob := range outbounds {
		tag, _ := ob["tag"].(string)
		if strings.HasPrefix(tag, inboundIPModeTagPrefix) {
			staleOutbound = true
			continue
		}
		if proto, _ := ob["protocol"].(string); strings.EqualFold(proto, "blackhole") || strings.EqualFold(proto, "block") {
			blockedTags[tag] = true
		}
		keptOutbounds = append(keptOutbounds, ob)
	}
	for _, t := range targets {
		force, sendThrough, ok := inboundIPModeForce(t.mode)
		if !ok {
			continue
		}
		keptOutbounds = append(keptOutbounds, map[string]any{
			"tag":            t.outboundTag,
			"protocol":       "freedom",
			"sendThrough":    sendThrough,
			"targetStrategy": force,
			"settings": map[string]any{
				"domainStrategy": force,
				"targetStrategy": force,
			},
			"streamSettings": map[string]any{
				"sockopt": map[string]any{
					"domainStrategy": force,
				},
			},
		})
	}
	if len(targets) > 0 || staleOutbound {
		raw, err := json.Marshal(keptOutbounds)
		if err != nil {
			return err
		}
		config.OutboundConfigs = raw
	}

	var rules []any
	if len(config.RouterConfig) > 0 {
		routing := map[string]any{}
		if err := json.Unmarshal(config.RouterConfig, &routing); err != nil {
			return err
		}
		rules, _ = routing["rules"].([]any)
		if len(targets) == 0 && !staleOutbound {
			// Nothing of ours was there; leave the operator's routing bytes alone.
			hasStale := false
			for _, r := range rules {
				if m, ok := r.(map[string]any); ok {
					if out, _ := m["outboundTag"].(string); strings.HasPrefix(out, inboundIPModeTagPrefix) {
						hasStale = true
						break
					}
				}
			}
			if !hasStale {
				return nil
			}
		}

		mine := make([]any, 0, len(targets))
		for _, t := range targets {
			mine = append(mine, map[string]any{
				"type":        "field",
				"inboundTag":  []any{t.inboundTag},
				"outboundTag": t.outboundTag,
			})
		}

		// When only dropping stale rules (all selectors are default), filter in place
		// and keep the operator's remaining order untouched.
		if len(mine) == 0 {
			keptRules := make([]any, 0, len(rules))
			for _, r := range rules {
				if m, ok := r.(map[string]any); ok {
					if out, _ := m["outboundTag"].(string); strings.HasPrefix(out, inboundIPModeTagPrefix) {
						continue
					}
				}
				keptRules = append(keptRules, r)
			}
			routing["rules"] = keptRules
			raw, err := json.Marshal(routing)
			if err != nil {
				return err
			}
			config.RouterConfig = raw
			return nil
		}

		// Keep blackhole rules first, then ours, then everything else.
		keptRules := make([]any, 0, len(rules)+len(mine))
		others := make([]any, 0, len(rules))
		for _, r := range rules {
			m, ok := r.(map[string]any)
			if !ok {
				others = append(others, r)
				continue
			}
			out, _ := m["outboundTag"].(string)
			if strings.HasPrefix(out, inboundIPModeTagPrefix) {
				continue
			}
			if blockedTags[out] {
				keptRules = append(keptRules, r)
			} else {
				others = append(others, r)
			}
		}
		keptRules = append(keptRules, mine...)
		keptRules = append(keptRules, others...)
		routing["rules"] = keptRules

		raw, err := json.Marshal(routing)
		if err != nil {
			return err
		}
		config.RouterConfig = raw
		return nil
	}

	// No routing section existed and there are targets: create one so the rules
	// have somewhere to live.
	if len(targets) > 0 {
		mine := make([]any, 0, len(targets))
		for _, t := range targets {
			mine = append(mine, map[string]any{
				"type":        "field",
				"inboundTag":  []any{t.inboundTag},
				"outboundTag": t.outboundTag,
			})
		}
		raw, err := json.Marshal(map[string]any{"rules": mine})
		if err != nil {
			return err
		}
		config.RouterConfig = raw
	}
	return nil
}
