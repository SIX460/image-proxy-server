package main

import (
	"bytes"
	"crypto/md5"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// 8-byte PNG signature followed by padding - enough for http.DetectContentType.
var tinyPNG = []byte{
	0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
	0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
}

func newTestConfig(t *testing.T, inMemory bool) config {
	t.Helper()
	return config{
		inMemory:     inMemory,
		allowPrivate: true, // the test upstream listens on 127.0.0.1
		cacheDir:     t.TempDir(),
		maxSize:      1 << 20,
		timeout:      5 * time.Second,
		maxMemItems:  10,
	}
}

func newUpstream(t *testing.T, hits *atomic.Int64) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/img.png":
			if hits != nil {
				hits.Add(1)
			}
			w.Header().Set("Content-Type", "image/png")
			w.Write(tinyPNG)
		case "/redirect":
			http.Redirect(w, r, "/img.png", http.StatusFound)
		case "/not-found":
			http.NotFound(w, r)
		case "/too-big":
			w.Header().Set("Content-Type", "image/png")
			w.Write(bytes.Repeat([]byte{0x41}, 100))
		default:
			http.NotFound(w, r)
		}
	}))
}

func doProxy(t *testing.T, p *proxyServer, target string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/proxy?url="+url.QueryEscape(target), nil)
	rec := httptest.NewRecorder()
	p.serveProxy(rec, req)
	return rec
}

func TestProxyFetchesAndCachesOnDisk(t *testing.T) {
	var hits atomic.Int64
	upstream := newUpstream(t, &hits)
	defer upstream.Close()

	cfg := newTestConfig(t, false)
	p := newProxyServer(cfg)

	rec := doProxy(t, p, upstream.URL+"/img.png")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), tinyPNG) {
		t.Fatalf("body mismatch")
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/png" {
		t.Fatalf("expected Content-Type image/png, got %q", ct)
	}
	if got := rec.Header().Get("X-Proxy-Cache"); got != "MISS" {
		t.Fatalf("expected X-Proxy-Cache MISS, got %q", got)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 upstream hit, got %d", hits.Load())
	}

	// Second request must be served from the disk cache.
	rec = doProxy(t, p, upstream.URL+"/img.png")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on second request, got %d", rec.Code)
	}
	if got := rec.Header().Get("X-Proxy-Cache"); got != "HIT" {
		t.Fatalf("expected X-Proxy-Cache HIT, got %q", got)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected cache to avoid a second upstream hit, got %d hits", hits.Load())
	}

	files, err := os.ReadDir(cfg.cacheDir)
	if err != nil {
		t.Fatalf("reading cache dir: %v", err)
	}
	if len(files) != 1 {
		t.Fatalf("expected exactly one cached file, found %d", len(files))
	}
}

func TestProxyInMemoryCache(t *testing.T) {
	var hits atomic.Int64
	upstream := newUpstream(t, &hits)
	defer upstream.Close()

	p := newProxyServer(newTestConfig(t, true))

	for i := 0; i < 3; i++ {
		rec := doProxy(t, p, upstream.URL+"/img.png")
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d: expected 200, got %d", i, rec.Code)
		}
		if !bytes.Equal(rec.Body.Bytes(), tinyPNG) {
			t.Fatalf("request %d: body mismatch", i)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("expected a single upstream hit, got %d", hits.Load())
	}
}

func TestProxyFollowsRedirects(t *testing.T) {
	upstream := newUpstream(t, nil)
	defer upstream.Close()

	p := newProxyServer(newTestConfig(t, true))
	rec := doProxy(t, p, upstream.URL+"/redirect")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 after redirect, got %d: %s", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), tinyPNG) {
		t.Fatalf("body mismatch after redirect")
	}
}

func TestMissingURL(t *testing.T) {
	p := newProxyServer(newTestConfig(t, true))
	req := httptest.NewRequest(http.MethodGet, "/proxy", nil)
	rec := httptest.NewRecorder()
	p.serveProxy(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}
}

func TestDisallowedScheme(t *testing.T) {
	p := newProxyServer(newTestConfig(t, true))
	for _, target := range []string{
		"file:///etc/passwd",
		"ftp://example.com/image.jpg",
		"javascript:alert(1)",
	} {
		rec := doProxy(t, p, target)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("target %q: expected 400, got %d", target, rec.Code)
		}
	}
}

func TestMethodNotAllowed(t *testing.T) {
	p := newProxyServer(newTestConfig(t, true))
	req := httptest.NewRequest(http.MethodPost, "/proxy?url=http://example.com/x.jpg", nil)
	rec := httptest.NewRecorder()
	p.serveProxy(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", rec.Code)
	}
}

func TestUpstreamErrorIsNotCached(t *testing.T) {
	upstream := newUpstream(t, nil)
	defer upstream.Close()

	cfg := newTestConfig(t, false)
	p := newProxyServer(cfg)

	rec := doProxy(t, p, upstream.URL+"/not-found")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d", rec.Code)
	}

	files, err := os.ReadDir(cfg.cacheDir)
	if err != nil {
		t.Fatalf("reading cache dir: %v", err)
	}
	if len(files) != 0 {
		t.Fatalf("failed upstream responses must not be cached, found %d files", len(files))
	}
}

func TestSizeLimitEnforced(t *testing.T) {
	upstream := newUpstream(t, nil)
	defer upstream.Close()

	cfg := newTestConfig(t, true)
	cfg.maxSize = 16
	p := newProxyServer(cfg)

	rec := doProxy(t, p, upstream.URL+"/too-big")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 for oversized image, got %d", rec.Code)
	}
	hash := fmt.Sprintf("%x", md5.Sum([]byte(upstream.URL+"/too-big")))
	if _, _, ok := p.mem.get(hash); ok {
		t.Fatalf("oversized image must not be cached")
	}
}

// SSRF protection: with the default (safe) transport the proxy must refuse
// to reach the loopback test upstream.
func TestSSRFProtectionBlocksLoopback(t *testing.T) {
	upstream := newUpstream(t, nil)
	defer upstream.Close()

	cfg := newTestConfig(t, true)
	cfg.allowPrivate = false
	p := newProxyServer(cfg)

	rec := doProxy(t, p, upstream.URL+"/img.png")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 when dialing loopback, got %d", rec.Code)
	}
}

func TestIsDisallowedIP(t *testing.T) {
	disallowed := []string{
		"127.0.0.1", "10.0.0.1", "192.168.1.1", "172.16.0.1",
		"169.254.169.254", "0.0.0.0", "::1", "fc00::1", "fe80::1", "ff02::1",
	}
	for _, s := range disallowed {
		if !isDisallowedIP(net.ParseIP(s)) {
			t.Errorf("expected %s to be disallowed", s)
		}
	}
	allowed := []string{"8.8.8.8", "1.1.1.1", "93.184.216.34", "2606:4700::1111"}
	for _, s := range allowed {
		if isDisallowedIP(net.ParseIP(s)) {
			t.Errorf("expected %s to be allowed", s)
		}
	}
}

func TestLRUEviction(t *testing.T) {
	c := newLRUCache(2)
	c.put("a", []byte("a"), "text/plain")
	c.put("b", []byte("b"), "text/plain")
	if _, _, ok := c.get("a"); !ok {
		t.Fatal("expected a to be present")
	}
	c.put("c", []byte("c"), "text/plain") // evicts b (least recently used)
	if _, _, ok := c.get("b"); ok {
		t.Fatal("expected b to be evicted")
	}
	if img, _, ok := c.get("a"); !ok || string(img) != "a" {
		t.Fatal("expected a to survive eviction")
	}
	if img, _, ok := c.get("c"); !ok || string(img) != "c" {
		t.Fatal("expected c to be present")
	}
}

func TestConcurrentRequestsFetchOnce(t *testing.T) {
	var hits atomic.Int64
	upstream := newUpstream(t, &hits)
	defer upstream.Close()

	p := newProxyServer(newTestConfig(t, true))

	const n = 8
	done := make(chan *httptest.ResponseRecorder, n)
	for i := 0; i < n; i++ {
		go func() {
			done <- doProxy(t, p, upstream.URL+"/img.png")
		}()
	}
	for i := 0; i < n; i++ {
		rec := <-done
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("expected single-flight to collapse concurrent fetches into 1 upstream hit, got %d", hits.Load())
	}
}

func TestCacheFileIsWrittenInsideCacheDir(t *testing.T) {
	upstream := newUpstream(t, nil)
	defer upstream.Close()

	cfg := newTestConfig(t, false)
	p := newProxyServer(cfg)

	rec := doProxy(t, p, upstream.URL+"/img.png")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	matches, err := filepath.Glob(filepath.Join(cfg.cacheDir, "*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 1 {
		t.Fatalf("expected one cache file, got %v", matches)
	}
	data, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, tinyPNG) {
		t.Fatal("cached bytes differ from upstream bytes")
	}
}
