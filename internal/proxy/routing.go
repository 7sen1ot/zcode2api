package proxy

import (
	"context"
	"net/url"

	"zcode2api/internal/shared"
)

type ProxyContextKey struct{}

type ProxyRoute struct{ URL string }

type ProxyEndpoint struct{ URL, Name, ID string }

func ManualProxyEndpoints(urls []any) []ProxyEndpoint {
	endpoints := []ProxyEndpoint{}
	seen := map[string]bool{}
	for _, value := range urls {
		address := shared.Str(value)
		if !seen[address] {
			endpoints = append(endpoints, ProxyEndpoint{URL: address, Name: maskedProxy(address)})
			seen[address] = true
		}
	}
	return endpoints
}

func (endpoint ProxyEndpoint) Identity() string {
	if endpoint.ID != "" {
		return endpoint.ID
	}
	return endpoint.URL
}

func (endpoint ProxyEndpoint) SelectionID() string {
	if endpoint.ID != "" {
		return endpoint.ID
	}
	return shared.Hash(endpoint.URL)
}

type ProxySelectionKey struct{}

type ProxySelection struct {
	Generation uint64 `json:"-"`
	Identity   string `json:"-"`
}

func SelectedProxy(ctx context.Context) string {
	if route, ok := ctx.Value(ProxyContextKey{}).(ProxyRoute); ok {
		return route.URL
	}
	return ""
}

func maskedProxy(address string) string {
	u, err := url.Parse(address)
	if err != nil {
		return "代理地址"
	}
	if u.User != nil {
		u.User = url.User("***")
	}
	return u.String()
}

// Background work must use the original request's exit.
func PinnedProxyContext(parent context.Context, proxyURL string) context.Context {
	return context.WithValue(parent, ProxyContextKey{}, ProxyRoute{URL: proxyURL})
}
