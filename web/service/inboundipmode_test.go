package service

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/util/json_util"
	"github.com/mhsanaei/3x-ui/v2/xray"
)

func TestNormalizeInboundIPMode(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"", InboundIPModeDefault, false},
		{"default", InboundIPModeDefault, false},
		{" Default ", InboundIPModeDefault, false},
		{"ipv4", InboundIPModeIPv4, false},
		{"IPv4", InboundIPModeIPv4, false},
		{"ipv6", InboundIPModeIPv6, false},
		{"v6", InboundIPModeIPv6, false},
		{"ipv5", "", true},
		{"bogus", "", true},
	}
	for _, tc := range cases {
		got, err := NormalizeInboundIPMode(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("NormalizeInboundIPMode(%q) = %q, nil; want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("NormalizeInboundIPMode(%q): %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("NormalizeInboundIPMode(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func decodeJSONList(t *testing.T, raw []byte) []map[string]any {
	t.Helper()
	var out []map[string]any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("unmarshal list %s: %v", string(raw), err)
		}
	}
	return out
}

func decodeJSONMap(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("unmarshal map %s: %v", string(raw), err)
		}
	}
	return out
}

func ruleTags(t *testing.T, routing []byte) []string {
	t.Helper()
	m := decodeJSONMap(t, routing)
	rules, _ := m["rules"].([]any)
	out := make([]string, 0, len(rules))
	for _, r := range rules {
		rm, _ := r.(map[string]any)
		switch {
		case rm["inboundTag"] != nil:
			tags, _ := rm["inboundTag"].([]any)
			for _, tag := range tags {
				out = append(out, "in:"+tag.(string))
			}
		case rm["ip"] != nil:
			out = append(out, "ip:block")
		case rm["protocol"] != nil:
			out = append(out, "proto:block")
		default:
			out = append(out, "rule")
		}
	}
	return out
}

func TestApplyInboundIPModesSynthesizesForcedEgress(t *testing.T) {
	const origOutbounds = `[{"tag":"direct","protocol":"freedom","settings":{"domainStrategy":"AsIs"}},{"tag":"blocked","protocol":"blackhole","settings":{}}]`
	const origRouting = `{"domainStrategy":"AsIs","rules":[{"type":"field","inboundTag":["api"],"outboundTag":"api"},{"type":"field","outboundTag":"blocked","ip":["geoip:private"]},{"type":"field","inboundTag":["in-any"],"outboundTag":"proxy"}]}`

	cfg := &xray.Config{
		OutboundConfigs: json_util.RawMessage(origOutbounds),
		RouterConfig:    json_util.RawMessage(origRouting),
	}
	inbounds := []*model.Inbound{
		{Id: 1, Tag: "in-v4", Enable: true, IPMode: InboundIPModeIPv4},
		{Id: 2, Tag: "in-v6", Enable: true, IPMode: "IPv6"},
		{Id: 3, Tag: "in-def", Enable: true, IPMode: InboundIPModeDefault},
		{Id: 4, Tag: "in-off", Enable: false, IPMode: InboundIPModeIPv4},
		{Id: 5, Tag: "in-bad", Enable: true, IPMode: "ipv9"},
	}
	if err := applyInboundIPModes(cfg, inbounds); err != nil {
		t.Fatalf("applyInboundIPModes: %v", err)
	}

	outbounds := decodeJSONList(t, cfg.OutboundConfigs)
	byTag := map[string]map[string]any{}
	for _, ob := range outbounds {
		if tag, _ := ob["tag"].(string); tag != "" {
			byTag[tag] = ob
		}
	}
	if len(outbounds) != 4 {
		t.Fatalf("outbounds = %d (%v), want 4 (direct, blocked + 2 synthesized)", len(outbounds), byTag)
	}

	check := func(tag, force, send string) {
		t.Helper()
		ob, ok := byTag[tag]
		if !ok {
			t.Fatalf("missing synthesized outbound %q", tag)
		}
		if ob["protocol"] != "freedom" {
			t.Errorf("%s protocol = %v, want freedom", tag, ob["protocol"])
		}
		if ob["sendThrough"] != send {
			t.Errorf("%s sendThrough = %v, want %s", tag, ob["sendThrough"], send)
		}
		if ob["targetStrategy"] != force {
			t.Errorf("%s top-level targetStrategy = %v, want %s", tag, ob["targetStrategy"], force)
		}
		settings, _ := ob["settings"].(map[string]any)
		if settings["domainStrategy"] != force || settings["targetStrategy"] != force {
			t.Errorf("%s settings = %v, want both strategies %s", tag, settings, force)
		}
		stream, _ := ob["streamSettings"].(map[string]any)
		sockopt, _ := stream["sockopt"].(map[string]any)
		if sockopt["domainStrategy"] != force {
			t.Errorf("%s sockopt = %v, want domainStrategy %s", tag, sockopt, force)
		}
	}
	check("inbound-ipmode-ipv4-in-v4", "ForceIPv4", "0.0.0.0")
	check("inbound-ipmode-ipv6-in-v6", "ForceIPv6", "::")

	// Routing order: operator blackhole rule first, then our two mode rules,
	// then the rest (api rule, generic proxy rule). Default/disabled/bad rows
	// must not get a rule.
	wantOrder := []string{"ip:block", "in:in-v4", "in:in-v6", "in:api", "in:in-any"}
	if got := ruleTags(t, cfg.RouterConfig); !reflect.DeepEqual(got, wantOrder) {
		t.Errorf("rule order = %v, want %v", got, wantOrder)
	}

	// Idempotence: a rebuild must not accumulate duplicates nor reorder bytes.
	outBefore := string(cfg.OutboundConfigs)
	routingBefore := string(cfg.RouterConfig)
	if err := applyInboundIPModes(cfg, inbounds); err != nil {
		t.Fatalf("second applyInboundIPModes: %v", err)
	}
	if string(cfg.OutboundConfigs) != outBefore {
		t.Errorf("outbounds changed on rebuild:\n%s\n%s", outBefore, cfg.OutboundConfigs)
	}
	if string(cfg.RouterConfig) != routingBefore {
		t.Errorf("routing changed on rebuild:\n%s\n%s", routingBefore, cfg.RouterConfig)
	}

	// Turning the selectors back to default removes every synthesized piece and
	// restores the operator's rules in their original order.
	if err := applyInboundIPModes(cfg, []*model.Inbound{
		{Tag: "in-v4", Enable: true, IPMode: InboundIPModeDefault},
		{Tag: "in-v6", Enable: true, IPMode: ""},
	}); err != nil {
		t.Fatalf("applyInboundIPModes (default): %v", err)
	}
	if got := len(decodeJSONList(t, cfg.OutboundConfigs)); got != 2 {
		t.Errorf("outbounds after default = %d, want 2", got)
	}
	// The block rules had to be promoted ahead of the mode rules while a mode
	// was active, and dropping the mode rules afterwards keeps that order.
	if got, want := ruleTags(t, cfg.RouterConfig), []string{"ip:block", "in:api", "in:in-any"}; !reflect.DeepEqual(got, want) {
		t.Errorf("rules after default = %v, want %v", got, want)
	}
}

func TestApplyInboundIPModesLeavesDefaultConfigUntouched(t *testing.T) {
	const origOutbounds = `[{"tag":"direct","protocol":"freedom","settings":{"domainStrategy":"AsIs"}}]`
	const origRouting = `{"domainStrategy":"AsIs","rules":[{"type":"field","outboundTag":"blocked","ip":["geoip:private"]}]}`
	cfg := &xray.Config{
		OutboundConfigs: json_util.RawMessage(origOutbounds),
		RouterConfig:    json_util.RawMessage(origRouting),
	}
	if err := applyInboundIPModes(cfg, []*model.Inbound{
		{Tag: "in-a", Enable: true, IPMode: InboundIPModeDefault},
		{Tag: "in-b", Enable: true},
	}); err != nil {
		t.Fatalf("applyInboundIPModes: %v", err)
	}
	if string(cfg.OutboundConfigs) != origOutbounds || string(cfg.RouterConfig) != origRouting {
		t.Errorf("default config was rewritten: out=%s routing=%s", cfg.OutboundConfigs, cfg.RouterConfig)
	}
}

func TestApplyInboundIPModesCreatesRoutingWhenTemplateHasNone(t *testing.T) {
	cfg := &xray.Config{
		OutboundConfigs: json_util.RawMessage(`[{"tag":"direct","protocol":"freedom"}]`),
	}
	if err := applyInboundIPModes(cfg, []*model.Inbound{
		{Tag: "in-v6", Enable: true, IPMode: InboundIPModeIPv6},
	}); err != nil {
		t.Fatalf("applyInboundIPModes: %v", err)
	}
	if got, want := ruleTags(t, cfg.RouterConfig), []string{"in:in-v6"}; !reflect.DeepEqual(got, want) {
		t.Errorf("rules = %v, want %v", got, want)
	}
	// The synthesized outbound must not become the default outbound: the template's
	// first outbound stays first.
	obs := decodeJSONList(t, cfg.OutboundConfigs)
	if len(obs) != 2 || obs[0]["tag"] != "direct" || obs[1]["tag"] != "inbound-ipmode-ipv6-in-v6" {
		t.Errorf("outbounds order/content wrong: %v", obs)
	}
}
