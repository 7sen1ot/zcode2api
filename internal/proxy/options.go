package proxy

import (
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"zcode2api/internal/shared"
)

func ProxyDefaults() shared.M {
	return shared.M{"enabled": false, "source": "manual", "urls": []any{}, "subscription_url": "", "subscription_filter": "", "preferred_node": "", "mihomo_path": "mihomo", "refresh_interval_sec": 3600}
}

func ValidateOutboundProxyFields(options shared.M) error {
	for key, value := range options {
		switch key {
		case "enabled":
			if _, ok := value.(bool); !ok {
				return fmt.Errorf("outbound_proxy.%s 必须为布尔值", key)
			}
		case "source":
			if value != "manual" && value != "subscription" {
				return fmt.Errorf("代理来源须为 manual 或 subscription")
			}
		case "urls":
			list, ok := value.([]any)
			if !ok || len(list) > 64 {
				return fmt.Errorf("代理列表须为数组，最多 64 个地址")
			}
			for i, item := range list {
				address, ok := item.(string)
				if !ok || len(address) > 4096 || !ValidProxy(address) {
					return fmt.Errorf("第 %d 个代理地址无效，仅支持 http(s)://[用户名:密码@]主机:端口；订阅链接请使用订阅模式", i+1)
				}
			}
		case "subscription_url":
			address, ok := value.(string)
			if !ok || len(address) > 8192 || strings.ContainsAny(address, "\r\n\x00") {
				return fmt.Errorf("订阅地址无效")
			}
			if address != "" {
				u, err := url.Parse(address)
				if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
					return fmt.Errorf("订阅地址必须为 HTTPS URL，访问参数可放在查询字符串中")
				}
			}
		case "subscription_filter":
			pattern, ok := value.(string)
			if !ok || len(pattern) > 512 {
				return fmt.Errorf("节点筛选表达式过长或格式无效")
			}
			if pattern != "" {
				if _, err := regexp.Compile(pattern); err != nil {
					return fmt.Errorf("节点筛选须为有效的正则表达式")
				}
			}
		case "preferred_node":
			identity, ok := value.(string)
			if !ok || identity != "" && !shared.HexIDPattern.MatchString(identity) {
				return fmt.Errorf("指定代理节点标识无效，请重新选择")
			}
		case "mihomo_path":
			path, ok := value.(string)
			if !ok || strings.TrimSpace(path) == "" || strings.ContainsAny(path, "\r\n\x00") {
				return fmt.Errorf("Mihomo 可执行文件路径无效")
			}
		case "refresh_interval_sec":
			if !shared.IntegerInRange(value, 60, 86400) {
				return fmt.Errorf("订阅刷新间隔须为 60 到 86400 的整数秒")
			}
		default:
			return fmt.Errorf("未知代理设置 outbound_proxy.%s", key)
		}
	}
	return nil
}

// Resolve the complete draft before checking it. Older consoles can still send
// retired rotation fields, which must not affect the active route.
func ResolveOutboundProxy(base shared.M, value any) (shared.M, error) {
	changes, ok := value.(shared.M)
	if !ok {
		return nil, fmt.Errorf("outbound_proxy 必须为配置对象")
	}
	options := ProxyDefaults()
	maps.Copy(options, base)
	maps.Copy(options, changes)
	delete(options, "rotation_enabled")
	delete(options, "rotation_interval_sec")
	if err := ValidateOutboundProxyFields(options); err != nil {
		return nil, err
	}
	if options["enabled"] == true {
		if options["source"] == "manual" && len(shared.Arr(options["urls"])) == 0 {
			return nil, fmt.Errorf("启用代理时至少填写一个 HTTP/HTTPS 代理地址")
		}
		if options["source"] == "subscription" && shared.Str(options["subscription_url"]) == "" {
			return nil, fmt.Errorf("启用订阅代理时须填写订阅地址")
		}
	}
	return options, nil
}

func ValidProxy(s string) bool {
	u, e := url.Parse(s)
	if e != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(s, "\r\n\x00") {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		return err == nil && n > 0 && n <= 65535
	}
	return !strings.HasSuffix(u.Host, ":")
}
