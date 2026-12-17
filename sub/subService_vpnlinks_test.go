package sub

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func seedRawSubInbound(t *testing.T, protocol model.Protocol, port int, remark, settings string) *model.Inbound {
	t.Helper()
	inbound := &model.Inbound{
		UserId: 1, Tag: "raw-" + string(protocol), Port: port, Remark: remark,
		Protocol: protocol, Enable: true, Settings: settings,
		StreamSettings: `{"network":"tcp","security":"none"}`,
	}
	if err := database.GetDB().Create(inbound).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}
	return inbound
}

// A native Xray `wireguard` inbound stores peers as clients[] (the wgxray bridge),
// but the subscription query's protocol list used to omit "wireguard" entirely: a
// subscription containing only it answered 400 "Error!", and alongside Xray inbounds
// it was silently left out of the links.
func TestGetInboundsBySubIdIncludesNativeWireguard(t *testing.T) {
	newSubTestDB(t)
	const subId = "sub-wg-native"
	wg := seedSubInbound(t, model.WireGuard, 42001, "WG", subClient("wg@example.com", subId))

	got, err := subSvc().getInboundsBySubId(subId)
	if err != nil {
		t.Fatalf("getInboundsBySubId: %v", err)
	}
	if len(got) != 1 || got[0].Id != wg.Id {
		t.Fatalf("inbounds = %+v, want native wireguard inbound %d", got, wg.Id)
	}
}

// MirzaBot's GeturlNewx accepts a subscription link only when the first decoded line
// starts with a scheme it knows (vmess/vless/trojan/ss/hysteria/hysteria2/socks).
// Inbounds are rendered in id order, so WireGuard entries on lower ids used to make
// the first line wireguard:// and the bot rejected the whole subscription. Xray
// configs must lead while the WireGuard links stay in the output for clients and
// MirzaBot's WireGuard .conf splitter.
func TestGetSubsPutsMirzabotRecognisedSchemeFirstWithWireGuardAndOpenVPN(t *testing.T) {
	newSubTestDB(t)
	markAccountsMigrated(t)

	const email = "mix@example.com"
	const subId = "sub-mix"
	expiry := time.Now().Add(30 * 24 * time.Hour).UnixMilli()

	wgcSettings, err := json.Marshal(map[string]any{
		"serverPubKey": "W6WUZ4OXkeTjygoaWIlMnbZBqibaP2lSFzhUeOQ2kVY=",
		"mtu":          1420,
		"ipRanges":     []string{"10.7.0.2-10.7.0.254"},
		"clients": []map[string]any{{
			"email": email, "enable": true, "subId": subId,
			"privKey": "CBi/NbmtWR2Uk2jA0KAc4ZM+Q3WkKdBAm0jNs2K5XW4=",
			"devices": []map[string]any{
				{"privKey": "EHquh7LAo51hLXTKfT8NMXzsFe0ZxhSvy267C6gDlF8=", "pubKey": "IWSTPBD/PqehQA0RwU8L2BvPINNuI/huXD5KQ2YEyXU="},
			},
		}},
	})
	if err != nil {
		t.Fatalf("marshal wg-c settings: %v", err)
	}
	wgxSettings, err := json.Marshal(map[string]any{
		"pubKey": "W6WUZ4OXkeTjygoaWIlMnbZBqibaP2lSFzhUeOQ2kVY=",
		"mtu":    1420,
		"clients": []map[string]any{{
			"email": email, "enable": true, "subId": subId,
			"devices": []map[string]any{
				{"privKey": "CBi/NbmtWR2Uk2jA0KAc4ZM+Q3WkKdBAm0jNs2K5XW4=", "pubKey": "dVBgJcQqfo6rb1K+OKSqvr0IuOX21iRz/lFsfcZAdEg="},
			},
			"addresses": []string{"10.8.0.2/32"},
		}},
	})
	if err != nil {
		t.Fatalf("marshal wireguard settings: %v", err)
	}

	// WireGuard inbounds take the LOWEST ids so the unsorted first line would be
	// wireguard://.
	seedRawSubInbound(t, model.WGC, 42011, "WG-C", string(wgcSettings))
	seedRawSubInbound(t, model.WireGuard, 42012, "WG-Native", string(wgxSettings))
	vless := seedSubInbound(t, model.VLESS, 42013, "Germany", subClient(email, subId))
	seedSubInbound(t, model.OPENVPN, 42014, "OpenVPN", subClient(email, subId))

	seedTraffic(t, vless.Id, email, 0, 0, 10*gb, expiry)
	seedAccount(t, email, 10*gb, expiry, vless.Id)

	links, _, _, err := subSvc().GetSubs(subId, "vpn.example.com")
	if err != nil {
		t.Fatalf("GetSubs: %v", err)
	}
	if len(links) != 4 {
		t.Fatalf("links = %d, want 4 (wg-c + native wireguard + vless + openvpn): %q", len(links), links)
	}
	if !strings.HasPrefix(links[0], "vless://") {
		t.Fatalf("first link = %q, want the vless config first so MirzaBot accepts the subscription", links[0])
	}

	var wireguardLinks, nativeLinks []string
	for _, link := range links {
		if strings.HasPrefix(link, "wireguard://") {
			wireguardLinks = append(wireguardLinks, link)
			if strings.Contains(link, "address=10.8.0.2") {
				nativeLinks = append(nativeLinks, link)
			}
		}
	}
	if len(wireguardLinks) != 2 {
		t.Fatalf("wireguard links = %d, want 2 kept in the sub: %q", len(wireguardLinks), links)
	}
	if len(nativeLinks) != 1 {
		t.Fatalf("native wireguard link missing address/publickey params: %q", wireguardLinks)
	}
	if !strings.Contains(nativeLinks[0], "publickey=") || !strings.Contains(nativeLinks[0], "mtu=1420") {
		t.Errorf("native wireguard link is missing server key/MTU: %q", nativeLinks[0])
	}
	// The OpenVPN connection card is trojan:// (recognised), so it still follows.
	var sawTrojan bool
	for _, link := range links {
		if strings.HasPrefix(link, "trojan://") {
			sawTrojan = true
		}
	}
	if !sawTrojan {
		t.Errorf("OpenVPN connection card missing: %q", links)
	}
}

func TestSortSubscriptionLinksKeepsRecognisedSchemesFirst(t *testing.T) {
	links := []string{
		"wireguard://priv@host:51820?publickey=pub#wg",
		"tg://proxy?server=host&port=443&secret=abc",
		"vless://uuid@host:443?type=tcp#de",
		"trojan://pw@host:1194#OpenVPN",
		"wireguard://priv2@host:51821?publickey=pub#wg2",
	}
	sortSubscriptionLinks(links)
	if !strings.HasPrefix(links[0], "vless://") || !strings.HasPrefix(links[1], "trojan://") {
		t.Fatalf("recognised schemes not first: %q", links)
	}
	if !strings.HasPrefix(links[2], "wireguard://") || !strings.HasPrefix(links[3], "tg://") ||
		!strings.HasPrefix(links[4], "wireguard://") {
		t.Fatalf("unrecognised links lost their stable order: %q", links)
	}
}
