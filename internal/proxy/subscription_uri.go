package proxy

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"zcode2api/internal/shared"
)

func decodeURISubscription(text string, pattern *regexp.Regexp) ([]SubscriptionNode, error) {
	seen := map[string]bool{}
	nodes := []SubscriptionNode{}
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		name, config, ok := parseProxyURI(line, len(nodes)+1)
		if !ok {
			continue
		}
		if pattern != nil && !pattern.MatchString(name) || strings.ContainsAny(name, "\r\n\x00") {
			continue
		}
		if err := appendUniqueSubscriptionNode(&nodes, seen, name, config); err != nil {
			return nil, err
		}
	}
	return nodes, nil
}

func parseProxyURI(line string, fallbackIndex int) (string, shared.M, bool) {
	lower := strings.ToLower(line)
	if strings.HasPrefix(lower, "vmess://") {
		return parseVMessURI(line[len("vmess://"):], fallbackIndex)
	}
	if strings.HasPrefix(lower, "ss://") {
		return parseShadowsocksURI(line, fallbackIndex)
	}
	u, err := url.Parse(line)
	if err != nil || u.Hostname() == "" {
		return "", nil, false
	}
	scheme := strings.ToLower(u.Scheme)
	name := u.Fragment
	if name == "" {
		name = fmt.Sprintf("节点 %d", fallbackIndex)
	}
	port := 443
	if u.Port() != "" {
		port, err = strconv.Atoi(u.Port())
		if err != nil || port < 1 || port > 65535 {
			return "", nil, false
		}
	} else if scheme == "http" {
		port = 80
	}
	query := u.Query()
	config := shared.M{"server": u.Hostname(), "port": port, "udp": true}
	flag := func(key string) bool { return query.Get(key) == "1" || strings.EqualFold(query.Get(key), "true") }

	switch scheme {
	case "vless":
		if !populateVLESSConfig(u, query, flag, config) {
			return "", nil, false
		}
	case "hysteria2", "hy2":
		if !populateHysteria2Config(u, query, flag, config) {
			return "", nil, false
		}
	case "trojan":
		if !populateTrojanConfig(u, query, flag, config) {
			return "", nil, false
		}
	case "anytls":
		if !populateAnyTLSConfig(u, query, flag, config) {
			return "", nil, false
		}
	case "http", "https":
		config["type"], config["tls"] = "http", scheme == "https"
		if u.User != nil {
			config["username"] = u.User.Username()
			config["password"], _ = u.User.Password()
		}
		if flag("insecure") || flag("allowInsecure") {
			config["skip-cert-verify"] = true
		}
		if sni := query.Get("sni"); sni != "" {
			config["sni"] = sni
		}
	default:
		return "", nil, false
	}
	return name, config, true
}

func populateVLESSConfig(u *url.URL, query url.Values, flag func(string) bool, config shared.M) bool {
	if u.User == nil || u.User.Username() == "" {
		return false
	}
	config["type"], config["uuid"] = "vless", u.User.Username()
	network := query.Get("type")
	if network == "" || network == "raw" {
		network = "tcp"
	}
	if network != "tcp" && network != "ws" && network != "grpc" {
		return false
	}
	config["network"] = network
	security := query.Get("security")
	config["tls"] = security == "tls" || security == "reality"
	config["skip-cert-verify"] = flag("insecure") || flag("allowInsecure")
	for from, to := range map[string]string{"flow": "flow", "sni": "servername", "fp": "client-fingerprint"} {
		if value := query.Get(from); value != "" {
			config[to] = value
		}
	}
	if security == "reality" {
		if query.Get("pbk") == "" {
			return false
		}
		config["reality-opts"] = shared.M{"public-key": query.Get("pbk"), "short-id": query.Get("sid")}
	}
	applyURITransport(network, query, config)
	if value := query.Get("alpn"); value != "" {
		config["alpn"] = strings.Split(value, ",")
	}
	return true
}

func populateHysteria2Config(u *url.URL, query url.Values, flag func(string) bool, config shared.M) bool {
	password, ok := uriPassword(u)
	if !ok {
		return false
	}
	config["type"], config["password"] = "hysteria2", password
	config["sni"] = shared.Fallback(query.Get("sni"), shared.Fallback(query.Get("peer"), u.Hostname()))
	config["skip-cert-verify"] = flag("insecure") || flag("allowInsecure")
	if pin := query.Get("pinSHA256"); pin != "" {
		config["fingerprint"] = strings.ReplaceAll(pin, ":", "")
	}
	if obfs := query.Get("obfs"); obfs != "" {
		config["obfs"], config["obfs-password"] = obfs, query.Get("obfs-password")
	}
	return true
}

func populateTrojanConfig(u *url.URL, query url.Values, flag func(string) bool, config shared.M) bool {
	password, ok := uriPassword(u)
	if !ok {
		return false
	}
	config["type"], config["password"] = "trojan", password
	config["skip-cert-verify"] = flag("insecure") || flag("allowInsecure")
	if sni := shared.Fallback(query.Get("sni"), query.Get("peer")); sni != "" {
		config["sni"] = sni
	}
	if fp := query.Get("fp"); fp != "" {
		config["client-fingerprint"] = fp
	}
	if value := query.Get("alpn"); value != "" {
		config["alpn"] = strings.Split(value, ",")
	}
	network := query.Get("type")
	if network == "ws" || network == "grpc" {
		config["network"] = network
		applyURITransport(network, query, config)
	}
	return true
}

func populateAnyTLSConfig(u *url.URL, query url.Values, flag func(string) bool, config shared.M) bool {
	password, ok := uriPassword(u)
	if !ok {
		return false
	}
	config["type"], config["password"] = "anytls", password
	config["skip-cert-verify"] = flag("insecure") || flag("allowInsecure")
	if sni := shared.Fallback(query.Get("sni"), query.Get("peer")); sni != "" {
		config["sni"] = sni
	}
	if fp := query.Get("fp"); fp != "" {
		config["client-fingerprint"] = fp
	}
	if value := query.Get("alpn"); value != "" {
		config["alpn"] = strings.Split(value, ",")
	}
	return true
}

func uriPassword(u *url.URL) (string, bool) {
	if u.User == nil || u.User.Username() == "" {
		return "", false
	}
	password := u.User.Username()
	if value, present := u.User.Password(); present {
		password += ":" + value
	}
	return password, true
}

func applyURITransport(network string, query url.Values, config shared.M) {
	switch network {
	case "ws":
		options := shared.M{"path": shared.Fallback(query.Get("path"), "/")}
		if host := query.Get("host"); host != "" {
			options["headers"] = shared.M{"Host": host}
		}
		config["ws-opts"] = options
	case "grpc":
		if service := query.Get("serviceName"); service != "" {
			config["grpc-opts"] = shared.M{"grpc-service-name": service}
		}
	}
}

func parseShadowsocksURI(line string, fallbackIndex int) (string, shared.M, bool) {
	raw := line[len("ss://"):]
	name := ""
	if idx := strings.IndexByte(raw, '#'); idx >= 0 {
		if decoded, err := url.PathUnescape(raw[idx+1:]); err == nil {
			name = decoded
		} else {
			name = raw[idx+1:]
		}
		raw = raw[:idx]
	}
	if idx := strings.IndexByte(raw, '?'); idx >= 0 {
		raw = raw[:idx]
	}
	if !strings.Contains(raw, "@") {
		decoded, err := decodeBase64Flexible(raw)
		if err != nil {
			return "", nil, false
		}
		raw = string(decoded)
	}
	at := strings.LastIndexByte(raw, '@')
	if at <= 0 || at >= len(raw)-1 {
		return "", nil, false
	}
	userPart, hostPort := raw[:at], raw[at+1:]
	if !strings.Contains(userPart, ":") {
		decoded, err := decodeBase64Flexible(userPart)
		if err != nil {
			return "", nil, false
		}
		userPart = string(decoded)
	}
	cipher, password, ok := strings.Cut(userPart, ":")
	if !ok || cipher == "" || password == "" {
		return "", nil, false
	}
	host, portStr, err := net.SplitHostPort(hostPort)
	if err != nil || host == "" {
		return "", nil, false
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return "", nil, false
	}
	if name == "" {
		name = fmt.Sprintf("节点 %d", fallbackIndex)
	}
	config := shared.M{
		"type":     "ss",
		"server":   host,
		"port":     port,
		"cipher":   cipher,
		"password": password,
		"udp":      true,
	}
	return name, config, true
}

func parseVMessURI(payload string, fallbackIndex int) (string, shared.M, bool) {
	decoded, err := decodeBase64Flexible(payload)
	if err != nil {
		return "", nil, false
	}
	var raw map[string]any
	if err := json.Unmarshal(decoded, &raw); err != nil {
		return "", nil, false
	}
	server := strings.TrimSpace(shared.Str(raw["add"]))
	port, portOK := parsePortValue(raw["port"])
	uuid := strings.TrimSpace(shared.Str(raw["id"]))
	if server == "" || !portOK || uuid == "" {
		return "", nil, false
	}
	alterID := 0
	if aid, ok := parsePortValue(raw["aid"]); ok {
		alterID = aid
	} else if s := strings.TrimSpace(shared.Str(raw["aid"])); s == "0" {
		alterID = 0
	}
	cipher := strings.TrimSpace(shared.Str(raw["scy"]))
	if cipher == "" {
		cipher = "auto"
	}
	name := strings.TrimSpace(shared.Str(raw["ps"]))
	if name == "" {
		name = fmt.Sprintf("节点 %d", fallbackIndex)
	}
	config := shared.M{
		"type":    "vmess",
		"server":  server,
		"port":    port,
		"uuid":    uuid,
		"alterId": alterID,
		"cipher":  cipher,
		"udp":     true,
	}
	tlsEnabled := strings.EqualFold(strings.TrimSpace(shared.Str(raw["tls"])), "tls")
	config["tls"] = tlsEnabled
	if sni := shared.Fallback(strings.TrimSpace(shared.Str(raw["sni"])), strings.TrimSpace(shared.Str(raw["host"]))); tlsEnabled && sni != "" {
		config["servername"] = sni
	}
	if fp := strings.TrimSpace(shared.Str(raw["fp"])); fp != "" {
		config["client-fingerprint"] = fp
	}
	if alpn := strings.TrimSpace(shared.Str(raw["alpn"])); alpn != "" {
		config["alpn"] = strings.Split(alpn, ",")
	}
	if shared.Truth(raw["skip-cert-verify"]) {
		config["skip-cert-verify"] = true
	}
	netType := strings.ToLower(strings.TrimSpace(shared.Str(raw["net"])))
	switch netType {
	case "ws":
		config["network"] = "ws"
		wsOpts := shared.M{"path": shared.Fallback(strings.TrimSpace(shared.Str(raw["path"])), "/")}
		if host := strings.TrimSpace(shared.Str(raw["host"])); host != "" {
			wsOpts["headers"] = shared.M{"Host": host}
		}
		config["ws-opts"] = wsOpts
	case "grpc":
		config["network"] = "grpc"
		if path := strings.TrimSpace(shared.Str(raw["path"])); path != "" {
			config["grpc-opts"] = shared.M{"grpc-service-name": path}
		}
	case "h2":
		config["network"] = "h2"
		h2Opts := shared.M{"path": shared.Fallback(strings.TrimSpace(shared.Str(raw["path"])), "/")}
		if host := strings.TrimSpace(shared.Str(raw["host"])); host != "" {
			h2Opts["host"] = strings.Split(host, ",")
		}
		config["h2-opts"] = h2Opts
	}
	return name, config, true
}
