package fetch

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KevinCFechtel/RSSProxy/internal/feed"
)

func authenticatedProxyURL(raw string) string {
	u, _ := url.Parse(raw)
	u.User = url.UserPassword("proxy-user", "secret@password")
	return u.String()
}

func checkProxyAuth(t *testing.T, r *http.Request) {
	t.Helper()
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("proxy-user:secret@password"))
	if r.Header.Get("Proxy-Authorization") != want {
		t.Error("proxy authentication missing or incorrect")
	}
	if r.Header.Get("Authorization") != "" {
		t.Error("proxy credentials were sent as source authentication")
	}
}

func TestHTTPProxyRedirectsAndValidators(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		checkProxyAuth(t, r)
		if !r.URL.IsAbs() || !strings.HasPrefix(r.RequestURI, "http://") {
			t.Error("HTTP proxy did not receive an absolute request target")
		}
		switch r.URL.Host {
		case "feed.invalid":
			http.Redirect(w, r, "http://redirected.invalid/rss", http.StatusFound)
		case "redirected.invalid":
			if r.Header.Get("If-None-Match") == `"v1"` {
				if r.Header.Get("If-Modified-Since") != "Mon, 16 Nov 2026 12:00:00 GMT" {
					t.Error("Last-Modified validator missing")
				}
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"v1"`)
			w.Header().Set("Last-Modified", "Mon, 16 Nov 2026 12:00:00 GMT")
			_, _ = io.WriteString(w, "proxied feed")
		default:
			t.Error("unexpected proxy target")
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	defer proxy.Close()
	f := localFetcher(1024)
	c := feed.Config{URL: "http://feed.invalid/rss", ProxyURL: authenticatedProxyURL(proxy.URL)}
	first, err := f.Get(context.Background(), c, Validators{})
	if err != nil || string(first.Body) != "proxied feed" {
		t.Fatalf("HTTP proxy fetch failed: %v", err)
	}
	second, err := f.Get(context.Background(), c, first.Validators)
	if err != nil || !second.NotModified || second.Validators != first.Validators || calls.Load() != 4 {
		t.Fatalf("proxy redirect/revalidation failed: calls=%d err=%v", calls.Load(), err)
	}
}

func TestHTTPProxyCONNECTAndTLSVerification(t *testing.T) {
	t.Parallel()
	var originCalls, connectCalls atomic.Int32
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originCalls.Add(1)
		if r.Header.Get("Proxy-Authorization") != "" || r.Header.Get("Authorization") != "" {
			t.Error("proxy credentials leaked through CONNECT to the origin")
		}
		if r.TLS == nil || r.TLS.ServerName != "example.com" {
			t.Error("origin TLS/SNI was not retained")
		}
		if r.URL.Path == "/downgrade" {
			http.Redirect(w, r, "http://feed.invalid/rss", http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, "secure feed")
	}))
	defer origin.Close()
	_, port, _ := net.SplitHostPort(origin.Listener.Addr().String())
	target := "example.com:" + port
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connectCalls.Add(1)
		checkProxyAuth(t, r)
		if r.Method != http.MethodConnect || r.Host != target {
			t.Error("expected CONNECT to the original HTTPS host")
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		upstream, err := net.DialTimeout("tcp", origin.Listener.Addr().String(), time.Second)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer upstream.Close()
		conn, buffered, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, _ = buffered.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
		_ = buffered.Flush()
		done := make(chan struct{})
		go func() {
			_, _ = io.Copy(upstream, buffered)
			_ = upstream.Close()
			close(done)
		}()
		_, _ = io.Copy(conn, upstream)
		_ = conn.Close()
		<-done
	}))
	defer proxy.Close()
	f := localFetcher(1024)
	c := feed.Config{URL: "https://" + target + "/rss", ProxyURL: authenticatedProxyURL(proxy.URL)}
	// A CONNECT tunnel must not turn off origin certificate validation.
	if _, err := f.Get(context.Background(), c, Validators{}); err == nil {
		t.Fatal("untrusted origin certificate accepted through CONNECT")
	}
	roots := x509.NewCertPool()
	roots.AddCert(origin.Certificate())
	f.Client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: roots}
	result, err := f.Get(context.Background(), c, Validators{})
	if err != nil || string(result.Body) != "secure feed" || originCalls.Load() != 1 || connectCalls.Load() != 2 {
		t.Fatalf("CONNECT fetch failed: origin=%d connect=%d err=%v", originCalls.Load(), connectCalls.Load(), err)
	}
	c.URL = "https://" + target + "/downgrade"
	_, err = f.Get(context.Background(), c, Validators{})
	assertProxyError(t, err, http.StatusBadGateway)
	if originCalls.Load() != 2 || connectCalls.Load() != 3 {
		t.Fatal("HTTPS downgrade redirect reached the HTTP target")
	}
}

func TestProxyRoutingIsIsolatedBetweenConcurrentFeeds(t *testing.T) {
	t.Parallel()
	var directCalls, proxyCalls atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directCalls.Add(1)
		if r.Header.Get("Proxy-Authorization") != "" {
			t.Error("proxy credentials reached a direct feed")
		}
		_, _ = io.WriteString(w, "direct")
	}))
	defer origin.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyCalls.Add(1)
		checkProxyAuth(t, r)
		_, _ = io.WriteString(w, "proxy")
	}))
	defer proxy.Close()
	f := localFetcher(1024)
	defer f.Client.CloseIdleConnections()
	var wg sync.WaitGroup
	for range 10 {
		for _, proxied := range []bool{false, true} {
			wg.Go(func() {
				c, want := feed.Config{URL: origin.URL}, "direct"
				if proxied {
					c.ProxyURL, want = authenticatedProxyURL(proxy.URL), "proxy"
				}
				result, err := f.Get(context.Background(), c, Validators{})
				if err != nil || string(result.Body) != want {
					t.Errorf("feed routing changed: proxied=%t err=%v", proxied, err)
				}
			})
		}
	}
	wg.Wait()
	if directCalls.Load() != 10 || proxyCalls.Load() != 10 {
		t.Fatalf("unexpected routing counts: direct=%d proxy=%d", directCalls.Load(), proxyCalls.Load())
	}
}

func TestProxyFailuresNeverFallBackOrLeakCredentials(t *testing.T) {
	t.Parallel()
	var originCalls atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originCalls.Add(1)
		_, _ = io.WriteString(w, "must not be reached")
	}))
	defer origin.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Proxy-Authenticate", `Basic realm="private"`)
		w.WriteHeader(http.StatusProxyAuthRequired)
	}))
	deadProxy := proxy.URL
	proxy.Close()
	for _, tt := range []struct {
		name, proxyURL, sourceURL string
		allowLocal                bool
	}{
		{"unavailable proxy", authenticatedProxyURL(deadProxy), origin.URL, true},
		{"blocked private proxy", deadProxy, origin.URL, false},
		{"invalid scheme", "socks5://proxy-user:secret@localhost:1080", origin.URL, true},
		{"malformed credentials", "http://proxy-user:secret%xx@localhost:8080", origin.URL, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := New(time.Second, 1024, nil)
			if tt.allowLocal {
				f = localFetcher(1024)
			}
			_, err := f.Get(context.Background(), feed.Config{URL: tt.sourceURL, ProxyURL: tt.proxyURL}, Validators{})
			assertProxyError(t, err, http.StatusBadGateway)
		})
	}
	// Test 407 both as a normal HTTP response and during CONNECT negotiation.
	liveProxy := httptest.NewServer(proxy.Config.Handler)
	defer liveProxy.Close()
	for _, sourceURL := range []string{origin.URL, "https://feed.invalid/rss"} {
		_, err := localFetcher(1024).Get(context.Background(),
			feed.Config{URL: sourceURL, ProxyURL: authenticatedProxyURL(liveProxy.URL)}, Validators{})
		assertProxyError(t, err, http.StatusBadGateway)
	}
	if originCalls.Load() != 0 {
		t.Fatal("proxy failure silently fell back to the origin")
	}
}

func TestPrivateProxyNeedsNetworkAllowance(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(w, "proxied")
	}))
	defer proxy.Close()
	c := feed.Config{URL: "http://feed.invalid/rss", ProxyURL: proxy.URL}
	_, err := New(time.Second, 1024, nil).Get(context.Background(), c, Validators{})
	assertProxyError(t, err, http.StatusBadGateway)
	if calls.Load() != 0 {
		t.Fatal("private proxy was contacted without a network allowance")
	}
	result, err := localFetcher(1024).Get(context.Background(), c, Validators{})
	if err != nil || string(result.Body) != "proxied" || calls.Load() != 1 {
		t.Fatalf("explicit proxy allowance ignored: %v", err)
	}
}

func TestHTTPSProxy(t *testing.T) {
	t.Parallel()
	proxy := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkProxyAuth(t, r)
		if r.URL.String() != "http://feed.invalid/rss" || r.TLS == nil {
			t.Error("expected HTTP feed via TLS connection to proxy")
		}
		_, _ = io.WriteString(w, "TLS proxy")
	}))
	defer proxy.Close()
	f := localFetcher(1024)
	c := feed.Config{URL: "http://feed.invalid/rss", ProxyURL: authenticatedProxyURL(proxy.URL)}
	if _, err := f.Get(context.Background(), c, Validators{}); err == nil {
		t.Fatal("untrusted proxy certificate accepted")
	}
	roots := x509.NewCertPool()
	roots.AddCert(proxy.Certificate())
	f.Client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: roots}
	result, err := f.Get(context.Background(), c, Validators{})
	if err != nil || string(result.Body) != "TLS proxy" {
		t.Fatalf("HTTPS proxy failed: %v", err)
	}
}

func assertProxyError(t *testing.T, err error, status int) {
	t.Helper()
	var upstream *Error
	if !errors.As(err, &upstream) || upstream.Status != status {
		t.Fatalf("unexpected proxy error: %v; want status %d", err, status)
	}
	if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "proxy-user") {
		t.Fatal("proxy error exposed credentials")
	}
}

func TestProxyRetainsLimitsAndRedirectPolicy(t *testing.T) {
	t.Parallel()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/large":
			_, _ = io.WriteString(w, strings.Repeat("x", 2048))
		case "/slow":
			<-r.Context().Done()
		case "/redirect":
			http.Redirect(w, r, "http://feed.invalid/redirect", http.StatusFound)
		case "/invalid":
			http.Redirect(w, r, "file:///etc/passwd", http.StatusFound)
		case "/limited":
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer proxy.Close()
	for _, tt := range []struct {
		path   string
		status int
	}{
		{"/large", 502}, {"/slow", 504}, {"/redirect", 502},
		{"/invalid", 502}, {"/limited", 429}, {"/unavailable", 503},
	} {
		t.Run(tt.path, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			_, err := localFetcher(1024).Get(ctx,
				feed.Config{URL: "http://feed.invalid" + tt.path, ProxyURL: proxy.URL}, Validators{})
			assertProxyError(t, err, tt.status)
			if tt.status == 429 && err.(*Error).RetryAfter != "60" {
				t.Error("Retry-After not retained through proxy")
			}
		})
	}
}

func TestEnvironmentProxiesAreIgnored(t *testing.T) {
	var proxyCalls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyCalls.Add(1)
		_, _ = io.WriteString(w, "unexpected")
	}))
	defer proxy.Close()
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("ALL_PROXY", proxy.URL)
	t.Setenv("NO_PROXY", "*")
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "direct")
	}))
	defer origin.Close()
	f := localFetcher(1024)
	defer f.Client.CloseIdleConnections()
	result, err := f.Get(context.Background(), feed.Config{URL: origin.URL}, Validators{})
	if err != nil || string(result.Body) != "direct" || proxyCalls.Load() != 0 {
		t.Fatal("environment proxy affected direct fetching")
	}
	// A configured proxy also ignores NO_PROXY, even for a loopback source.
	result, err = f.Get(context.Background(), feed.Config{URL: origin.URL, ProxyURL: proxy.URL}, Validators{})
	if err != nil || string(result.Body) != "unexpected" || proxyCalls.Load() != 1 {
		t.Fatal("NO_PROXY bypassed the explicit feed proxy")
	}
}
