package feed

import (
	"strings"
	"testing"
)

func TestHTTPProxyURL(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"http://gost:8080", "http://192.168.10.15:8080/", "http://[::1]:8080",
		"https://proxy.example.org", "http://user:p%40ss%3Aword@gost:8080",
	} {
		if _, err := HTTPProxyURL(raw); err != nil {
			t.Errorf("valid proxy rejected: %v", err)
		}
	}
	for _, raw := range []string{
		"", "gost:8080", "//gost:8080", "socks5://gost:1080", "file:///etc/passwd",
		"http:///missing-host", "http://gost/path", "http://gost/?secret=1",
		"http://gost?", "http://gost/#fragment", "http://gost/#",
		"http://gost:", "http://gost:0", "http://gost:65536", "http://gost:abc",
		"http://user:secret%xx@gost", "http://gost/" + strings.Repeat("x", 4096),
	} {
		_, err := HTTPProxyURL(raw)
		if err == nil {
			t.Error("invalid proxy accepted")
		} else if strings.Contains(err.Error(), "secret") {
			t.Fatal("proxy credentials leaked in validation error")
		}
	}
}

func TestConfigProxy(t *testing.T) {
	t.Parallel()
	c := DefaultConfig()
	c.Name, c.Path, c.URL = "Example", "/example", "https://example.org/rss"
	for _, proxyURL := range []string{"", "http://gost:8080", "https://user:password@gost:8443"} {
		c.ProxyURL = proxyURL
		if err := c.Validate(); err != nil {
			t.Fatalf("valid feed rejected: %v", err)
		}
	}
	c.ProxyURL = "socks5://gost:1080"
	if err := c.Validate(); err == nil {
		t.Fatal("invalid feed proxy accepted")
	}
	c.Type, c.URL, c.SourceIDs, c.ProxyURL = "group", "", []int64{1}, "http://gost:8080"
	if err := c.Validate(); err == nil {
		t.Fatal("group proxy accepted instead of per-source settings")
	}
}
