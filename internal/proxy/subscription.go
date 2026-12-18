package proxy

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"zcode2api/internal/shared"
)

const maxSubscriptionNodes = 64

type SubscriptionNode struct {
	ID     string   `json:"-"`
	Name   string   `json:"-"`
	Config shared.M `json:"-"`
}

func SubscriptionFingerprint(nodes []SubscriptionNode) string {
	summary := make([][2]string, len(nodes))
	for i, node := range nodes {
		summary[i] = [2]string{node.ID, node.Name}
	}
	return shared.JSONHash(summary)
}

type clashSubscriptionDoc struct {
	Proxies *[]map[string]any `yaml:"proxies"`
}

func DecodeSubscription(body []byte, filter string) ([]SubscriptionNode, error) {
	var pattern *regexp.Regexp
	if filter != "" {
		var err error
		pattern, err = regexp.Compile(filter)
		if err != nil {
			return nil, ProxyFailure("proxy_subscription_invalid", "节点筛选表达式无效")
		}
	}

	text := strings.TrimSpace(strings.TrimPrefix(string(body), "\ufeff"))
	if nodes, isClash, err := decodeClashSubscription(text, pattern); err != nil {
		return nil, err
	} else if isClash {
		return finalizeSubscriptionNodes(nodes)
	}

	if !strings.Contains(text, "://") {
		decoded, err := decodeBase64Flexible(text)
		if err != nil {
			return nil, ProxyFailure("proxy_subscription_invalid", "订阅不是有效的 Clash YAML、URI 或 Base64 订阅")
		}
		text = strings.TrimSpace(strings.TrimPrefix(string(decoded), "\ufeff"))
		if nodes, isClash, err := decodeClashSubscription(text, pattern); err != nil {
			return nil, err
		} else if isClash {
			return finalizeSubscriptionNodes(nodes)
		}
	}

	nodes, err := decodeURISubscription(text, pattern)
	if err != nil {
		return nil, err
	}
	return finalizeSubscriptionNodes(nodes)
}

func finalizeSubscriptionNodes(nodes []SubscriptionNode) ([]SubscriptionNode, error) {
	if len(nodes) == 0 {
		return nil, ProxyFailure(
			"proxy_subscription_empty",
			"没有匹配的受支持节点；支持 Clash/Mihomo YAML 及 VLESS、Hysteria2、Trojan、SS、VMess、AnyTLS、HTTP/HTTPS URI 订阅",
		)
	}
	return nodes, nil
}

func decodeBase64Flexible(text string) ([]byte, error) {
	compact := strings.Join(strings.Fields(text), "")
	var err error
	for _, encoding := range []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	} {
		var decoded []byte
		decoded, err = encoding.DecodeString(compact)
		if err == nil {
			return decoded, nil
		}
	}
	return nil, err
}

func decodeClashSubscription(text string, pattern *regexp.Regexp) ([]SubscriptionNode, bool, error) {
	var doc clashSubscriptionDoc
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil || doc.Proxies == nil {
		return nil, false, nil
	}
	seen := map[string]bool{}
	nodes := make([]SubscriptionNode, 0, min(len(*doc.Proxies), maxSubscriptionNodes))
	for _, rawProxy := range *doc.Proxies {
		name, config, ok := normalizeClashProxy(rawProxy, len(nodes)+1)
		if !ok {
			continue
		}
		if pattern != nil && !pattern.MatchString(name) || strings.ContainsAny(name, "\r\n\x00") {
			continue
		}
		if err := appendUniqueSubscriptionNode(&nodes, seen, name, config); err != nil {
			return nil, true, err
		}
	}
	return nodes, true, nil
}

var supportedClashProxyTypes = map[string]bool{
	"vless":     true,
	"vmess":     true,
	"trojan":    true,
	"ss":        true,
	"hysteria2": true,
	"hysteria":  true,
	"tuic":      true,
	"anytls":    true,
	"http":      true,
	"socks5":    true,
}

func normalizeClashProxy(raw map[string]any, fallbackIndex int) (string, shared.M, bool) {
	if len(raw) == 0 {
		return "", nil, false
	}
	normalized, ok := normalizeYAMLValue(raw).(shared.M)
	if !ok {
		return "", nil, false
	}
	proxyType := strings.ToLower(strings.TrimSpace(shared.Str(normalized["type"])))
	switch proxyType {
	case "hy2":
		proxyType = "hysteria2"
	case "shadowsocks":
		proxyType = "ss"
	case "https":
		proxyType = "http"
		normalized["tls"] = true
	}
	if !supportedClashProxyTypes[proxyType] {
		return "", nil, false
	}
	server := strings.TrimSpace(shared.Str(normalized["server"]))
	port, portOK := parsePortValue(normalized["port"])
	if server == "" || strings.ContainsAny(server, "\r\n\x00") || !portOK {
		return "", nil, false
	}

	name := strings.TrimSpace(shared.Str(normalized["name"]))
	if name == "" {
		name = fmt.Sprintf("节点 %d", fallbackIndex)
	}
	normalized["type"] = proxyType
	normalized["server"] = server
	normalized["port"] = port
	for _, stripped := range []string{"name", "sub_tag", "dialer-proxy", "interface-name", "routing-mark"} {
		delete(normalized, stripped)
	}

	if _, err := json.Marshal(normalized); err != nil {
		return "", nil, false
	}
	return name, normalized, true
}

func normalizeYAMLValue(v any) any {
	switch value := v.(type) {
	case map[string]any:
		out := make(shared.M, len(value))
		for k, item := range value {
			out[k] = normalizeYAMLValue(item)
		}
		return out
	case map[any]any:
		out := make(shared.M, len(value))
		for k, item := range value {
			out[fmt.Sprint(k)] = normalizeYAMLValue(item)
		}
		return out
	case []any:
		out := make([]any, len(value))
		for i, item := range value {
			out[i] = normalizeYAMLValue(item)
		}
		return out
	default:
		return value
	}
}

func parsePortValue(v any) (int, bool) {
	switch value := v.(type) {
	case int:
		return value, value >= 1 && value <= 65535
	case int64:
		return int(value), value >= 1 && value <= 65535
	case uint64:
		return int(value), value >= 1 && value <= 65535
	case float64:
		n := int(value)
		return n, float64(n) == value && n >= 1 && n <= 65535
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(value))
		return n, err == nil && n >= 1 && n <= 65535
	default:
		return 0, false
	}
}

func appendUniqueSubscriptionNode(nodes *[]SubscriptionNode, seen map[string]bool, name string, config shared.M) error {
	identity := shared.JSONHash(config)
	if !seen[identity] {
		config["name"] = fmt.Sprintf("node-%d", len(*nodes)+1)
		*nodes = append(*nodes, SubscriptionNode{ID: identity, Name: name, Config: config})
		seen[identity] = true
	}
	if len(*nodes) > maxSubscriptionNodes {
		return ProxyFailure("proxy_subscription_too_large", "匹配节点超过 64 个，请收紧节点筛选条件")
	}
	return nil
}
