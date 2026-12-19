package tunnel

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Mapping is one expanded forwarded port: the server listens on Listen and the
// client connects to Target when a user connects.
type Mapping struct {
	Raw    string `json:"raw"`
	Listen string `json:"listen"`
	Target string `json:"target"`
}

const maxExpandedMappings = 1024

// ParseMappings expands the forwarded-port syntax shared with BackPack's port
// mappings into concrete listen/target pairs. Supported forms:
//
//	443                          listen :443   -> 127.0.0.1:443
//	443=8443                     listen :443   -> 127.0.0.1:8443
//	443=127.0.0.1:8443           listen :443   -> 127.0.0.1:8443
//	127.0.0.1:443=8443           listen 127.0.0.1:443 -> 127.0.0.1:8443
//	[::]:443=10.0.0.5:8443       explicit hosts (IPv6 in brackets)
//	10000-10009=20000-20009      ranges, preserving the offset
//	10000-10009                  ranges, same port on both ends
//
// Entries may be separated by newlines, commas or semicolons.
func ParseMappings(items []string) ([]Mapping, error) {
	var out []Mapping
	seen := make(map[string]string)
	for _, item := range items {
		for _, raw := range splitMappingList(item) {
			raw = strings.TrimSpace(raw)
			if raw == "" || strings.HasPrefix(raw, "#") {
				continue
			}
			ms, err := expandMapping(raw)
			if err != nil {
				return nil, err
			}
			for _, m := range ms {
				if prev, ok := seen[m.Listen]; ok && prev != m.Target {
					return nil, fmt.Errorf("port %s is mapped to more than one target (%s and %s)", m.Listen, prev, m.Target)
				}
				seen[m.Listen] = m.Target
				out = append(out, m)
				if len(out) > maxExpandedMappings {
					return nil, fmt.Errorf("too many port mappings (limit %d)", maxExpandedMappings)
				}
			}
		}
	}
	return out, nil
}

func splitMappingList(item string) []string {
	return strings.FieldsFunc(item, func(r rune) bool {
		return r == '\n' || r == '\r' || r == ',' || r == ';'
	})
}

type sideSpec struct {
	host    string
	lo, hi  int
	hasHost bool
}

func parseSide(text string, defaultHost string, required bool) (sideSpec, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		if required {
			return sideSpec{}, errors.New("empty port")
		}
		return sideSpec{host: defaultHost}, nil
	}
	var host, ports string
	if strings.HasPrefix(text, "[") {
		end := strings.Index(text, "]")
		if end < 0 || end+1 >= len(text) || text[end+1] != ':' {
			return sideSpec{}, fmt.Errorf("%q is not a bracketed [host]:port", text)
		}
		host = text[1:end]
		ports = text[end+2:]
	} else if idx := strings.LastIndex(text, ":"); idx >= 0 {
		if strings.Count(text, ":") > 1 {
			return sideSpec{}, fmt.Errorf("%q looks like an IPv6 address; write it as [address]:port", text)
		}
		host = text[:idx]
		ports = text[idx+1:]
	} else {
		ports = text
	}
	lo, hi, err := parsePortSpan(ports)
	if err != nil {
		return sideSpec{}, err
	}
	hasHost := strings.TrimSpace(host) != ""
	if !hasHost {
		host = defaultHost
	}
	return sideSpec{host: host, lo: lo, hi: hi, hasHost: hasHost}, nil
}

func parsePortSpan(text string) (int, int, error) {
	parsePort := func(s string) (int, error) {
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil || n < 1 || n > 65535 {
			return 0, fmt.Errorf("%q is not a port between 1 and 65535", s)
		}
		return n, nil
	}
	loText, hiText, found := strings.Cut(text, "-")
	lo, err := parsePort(loText)
	if err != nil {
		return 0, 0, err
	}
	if !found {
		return lo, lo, nil
	}
	hi, err := parsePort(hiText)
	if err != nil {
		return 0, 0, err
	}
	if hi < lo {
		return 0, 0, fmt.Errorf("port range %q is reversed", text)
	}
	if hi-lo > maxExpandedMappings {
		return 0, 0, fmt.Errorf("port range %q is too large", text)
	}
	return lo, hi, nil
}

func joinHostPort(host string, port int) string {
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		return fmt.Sprintf("[%s]:%d", host, port)
	}
	return fmt.Sprintf("%s:%d", host, port)
}

func expandMapping(raw string) ([]Mapping, error) {
	left, right, hasRight := strings.Cut(raw, "=")
	listen, err := parseSide(left, "", true)
	if err != nil {
		return nil, fmt.Errorf("mapping %q: %w", raw, err)
	}
	target := sideSpec{host: "127.0.0.1", lo: listen.lo, hi: listen.hi}
	if hasRight {
		target, err = parseSide(right, "127.0.0.1", true)
		if err != nil {
			return nil, fmt.Errorf("mapping %q: %w", raw, err)
		}
	}
	listenCount := listen.hi - listen.lo + 1
	targetCount := target.hi - target.lo + 1
	if targetCount != 1 && targetCount != listenCount {
		return nil, fmt.Errorf("mapping %q: listen range has %d ports but target range has %d", raw, listenCount, targetCount)
	}
	out := make([]Mapping, 0, listenCount)
	for i := 0; i < listenCount; i++ {
		tp := target.lo
		if targetCount > 1 {
			tp = target.lo + i
		}
		out = append(out, Mapping{
			Raw:    raw,
			Listen: joinHostPort(listen.host, listen.lo+i),
			Target: joinHostPort(target.host, tp),
		})
	}
	return out, nil
}
