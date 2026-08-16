package main

import (
	"container/list"
	"context"
	"crypto/md5"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	defaultPort        = "3777"
	defaultCacheDir    = "./img"
	defaultMaxSizeMB   = 25
	defaultTimeoutSec  = 20
	defaultMaxMemItems = 500
	maxRedirects       = 5
	maxURLLength       = 2048
	cacheMaxAgeSeconds = 86400
)

// ---------------------------------------------------------------------------
// Configuration
// ---------------------------------------------------------------------------

type config struct {
	inMemory     bool
	allowPrivate bool
	cacheDir     string
	maxSize      int64
	timeout      time.Duration
	maxMemItems  int
}

// ---------------------------------------------------------------------------
// Bounded LRU cache (used in -in-memory mode)
// ---------------------------------------------------------------------------

type lruEntry struct {
	key         string
	img         []byte
	contentType string
}

type lruCache struct {
	mu       sync.Mutex
	maxItems int
	items    map[string]*list.Element
	order    *list.List
}

func newLRUCache(maxItems int) *lruCache {
	return &lruCache{
		maxItems: maxItems,
		items:    make(map[string]*list.Element),
		order:    list.New(),
	}
}

func (c *lruCache) get(key string) ([]byte, string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return nil, "", false
	}
	c.order.MoveToFront(el)
	e := el.Value.(*lruEntry)
	return e.img, e.contentType, true
}

func (c *lruCache) put(key string, img []byte, contentType string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		c.order.MoveToFront(el)
		e := el.Value.(*lruEntry)
		e.img = img
		e.contentType = contentType
		return
	}
	el := c.order.PushFront(&lruEntry{key: key, img: img, contentType: contentType})
	c.items[key] = el
	for c.order.Len() > c.maxItems {
		back := c.order.Back()
		if back == nil {
			break
		}
		c.order.Remove(back)
		delete(c.items, back.Value.(*lruEntry).key)
	}
}

// ---------------------------------------------------------------------------
// Single-flight fetch deduplication
// ---------------------------------------------------------------------------

type fetchCall struct {
	wg          sync.WaitGroup
	img         []byte
	contentType string
	err         error
}

type fetchGroup struct {
	mu    sync.Mutex
	calls map[string]*fetchCall
}

// do runs fn once for a given key, even when called concurrently, and shares
// the result with every caller.
func (g *fetchGroup) do(key string, fn func() ([]byte, string, error)) ([]byte, string, error) {
	g.mu.Lock()
	if g.calls == nil {
		g.calls = make(map[string]*fetchCall)
	}
	if c, ok := g.calls[key]; ok {
		g.mu.Unlock()
		c.wg.Wait()
		return c.img, c.contentType, c.err
	}
	c := &fetchCall{}
	c.wg.Add(1)
	g.calls[key] = c
	g.mu.Unlock()

	c.img, c.contentType, c.err = fn()
	c.wg.Done()

	g.mu.Lock()
	delete(g.calls, key)
	g.mu.Unlock()
	return c.img, c.contentType, c.err
}

// ---------------------------------------------------------------------------
// SSRF protection
// ---------------------------------------------------------------------------

// isDisallowedIP reports whether the IP belongs to a range we must never
// fetch on behalf of a client (loopback, private, link-local, etc.).
func isDisallowedIP(ip net.IP) bool {
	if ip4 := ip.To4(); ip4 != nil {
		ip = ip4
	}
	return ip.IsLoopback() ||
		ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsUnspecified()
}

// safeDialContext resolves the target host and refuses to connect when any
// resolved address falls in a disallowed range. Failing hard on mixed
// responses also mitigates DNS-rebalancing tricks.
func safeDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, fmt.Errorf("unsupported network %q", network)
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	var target net.IP
	for _, ipAddr := range ips {
		if isDisallowedIP(ipAddr.IP) {
			return nil, fmt.Errorf("refusing to connect to disallowed address %s", ipAddr.IP)
		}
		if target == nil {
			target = ipAddr.IP
		}
	}
	if target == nil {
		return nil, fmt.Errorf("no usable address for host %q", host)
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	return dialer.DialContext(ctx, network, net.JoinHostPort(target.String(), port))
}

func isAllowedScheme(u *url.URL) bool {
	return u.Scheme == "http" || u.Scheme == "https"
}

// ---------------------------------------------------------------------------
// Proxy server
// ---------------------------------------------------------------------------

type proxyServer struct {
	cfg    config
	client *http.Client
	mem    *lruCache
	group  fetchGroup
}

func newProxyServer(cfg config) *proxyServer {
	p := &proxyServer{cfg: cfg, mem: newLRUCache(cfg.maxMemItems)}

	client := &http.Client{
		Timeout:       cfg.timeout,
		CheckRedirect: p.checkRedirect,
	}
	if !cfg.allowPrivate {
		// Proxy: nil deliberately disables HTTP(S)_PROXY env vars so the
		// SSRF checks cannot be bypassed through a configured proxy.
		client.Transport = &http.Transport{
			Proxy:                 nil,
			DialContext:           safeDialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: cfg.timeout,
			MaxIdleConns:          100,
			IdleConnTimeout:       90 * time.Second,
		}
	}
	p.client = client
	return p
}

func (p *proxyServer) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	if !isAllowedScheme(req.URL) {
		return fmt.Errorf("redirect to disallowed scheme %q", req.URL.Scheme)
	}
	return nil
}

func setBrowserHeaders(req *http.Request) {
	// Note: Accept-Encoding is intentionally left unset so that Go's
	// transport negotiates gzip transparently and stores decompressed bytes.
	req.Header.Set("Accept", "image/avif,image/webp,image/apng,image/svg+xml,image/*,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-GB,en;q=0.9")
	req.Header.Set("Sec-Fetch-Dest", "image")
	req.Header.Set("Sec-Fetch-Mode", "no-cors")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.Header.Set("Upgrade-Insecure-Requests", "1")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/139.0.0.0 Safari/537.36")
}

// fetchImage downloads the image, enforces the size limit and only accepts
// successful (2xx) upstream responses.
func (p *proxyServer) fetchImage(ctx context.Context, rawURL string) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", err
	}
	setBrowserHeaders(req)

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("upstream returned status %d", resp.StatusCode)
	}

	limit := p.cfg.maxSize + 1
	img, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return nil, "", err
	}
	if int64(len(img)) >= limit {
		return nil, "", fmt.Errorf("upstream image exceeds the size limit of %d bytes", p.cfg.maxSize)
	}

	contentType := resp.Header.Get("Content-Type")
	if contentType == "" ||
		strings.HasPrefix(contentType, "application/octet-stream") ||
		strings.HasPrefix(contentType, "text/") {
		contentType = http.DetectContentType(img)
	}
	return img, contentType, nil
}

func (p *proxyServer) cachePath(hash string) string {
	return filepath.Join(p.cfg.cacheDir, hash)
}

func (p *proxyServer) cacheGet(hash string) ([]byte, string, bool) {
	if p.cfg.inMemory {
		return p.mem.get(hash)
	}
	img, err := os.ReadFile(p.cachePath(hash))
	if err != nil {
		return nil, "", false
	}
	return img, http.DetectContentType(img), true
}

// cachePut stores the image. Disk writes are atomic (temp file + rename) so
// concurrent readers never observe a partially written file. Write failures
// are logged but do not fail the request - the image was fetched fine.
func (p *proxyServer) cachePut(hash string, img []byte, contentType string) {
	if p.cfg.inMemory {
		p.mem.put(hash, img, contentType)
		return
	}
	final := p.cachePath(hash)
	tmp, err := os.CreateTemp(p.cfg.cacheDir, hash+".tmp-*")
	if err != nil {
		log.Printf("cache write error: %v", err)
		return
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(img); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		log.Printf("cache write error: %v", err)
		return
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		log.Printf("cache write error: %v", err)
		return
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		os.Remove(tmpName)
		log.Printf("cache write error: %v", err)
		return
	}
	if err := os.Rename(tmpName, final); err != nil {
		os.Remove(tmpName)
		log.Printf("cache write error: %v", err)
	}
}

func writeImage(w http.ResponseWriter, img []byte, contentType string, fromCache bool) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d", cacheMaxAgeSeconds))
	if fromCache {
		w.Header().Set("X-Proxy-Cache", "HIT")
	} else {
		w.Header().Set("X-Proxy-Cache", "MISS")
	}
	if _, err := w.Write(img); err != nil {
		log.Printf("response write error: %v", err)
	}
}

func (p *proxyServer) serveProxy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	rawURL := r.URL.Query().Get("url")
	if rawURL == "" {
		http.Error(w, "missing url query parameter", http.StatusBadRequest)
		return
	}
	if len(rawURL) > maxURLLength {
		http.Error(w, "url too long", http.StatusBadRequest)
		return
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || !isAllowedScheme(u) {
		http.Error(w, "only absolute http(s) urls are allowed", http.StatusBadRequest)
		return
	}

	hash := fmt.Sprintf("%x", md5.Sum([]byte(rawURL)))

	if img, contentType, ok := p.cacheGet(hash); ok {
		writeImage(w, img, contentType, true)
		return
	}

	// The shared fetch uses a background context: if the first requester
	// disconnects, waiters still get a completed result instead of an error.
	img, contentType, err := p.group.do(hash, func() ([]byte, string, error) {
		if img, contentType, ok := p.cacheGet(hash); ok {
			return img, contentType, nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), p.cfg.timeout)
		defer cancel()
		img, contentType, err := p.fetchImage(ctx, rawURL)
		if err != nil {
			return nil, "", err
		}
		p.cachePut(hash, img, contentType)
		return img, contentType, nil
	})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			http.Error(w, "upstream request timed out", http.StatusGatewayTimeout)
			return
		}
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeImage(w, img, contentType, false)
}

// ---------------------------------------------------------------------------
// main
// ---------------------------------------------------------------------------

func main() {
	inMemory := flag.Bool("in-memory", false, "store images in memory instead of on disk")
	port := flag.String("port", defaultPort, "the port number to listen on")
	cacheDir := flag.String("cache-dir", defaultCacheDir, "directory used for the on-disk image cache")
	maxSizeMB := flag.Int64("max-size", defaultMaxSizeMB, "maximum size of a proxied image in megabytes")
	timeoutSec := flag.Int("timeout", defaultTimeoutSec, "timeout in seconds for upstream requests")
	maxMemItems := flag.Int("max-memory-items", defaultMaxMemItems, "maximum number of images kept in the in-memory cache (LRU eviction)")
	allowPrivate := flag.Bool("allow-private-networks", false, "allow proxying to private/internal addresses (disables SSRF protection; local testing only)")
	flag.Parse()

	cfg := config{
		inMemory:     *inMemory,
		allowPrivate: *allowPrivate,
		cacheDir:     *cacheDir,
		maxSize:      *maxSizeMB * 1024 * 1024,
		timeout:      time.Duration(*timeoutSec) * time.Second,
		maxMemItems:  *maxMemItems,
	}
	if cfg.maxSize <= 0 {
		log.Fatalf("-max-size must be a positive number of megabytes, got %d", *maxSizeMB)
	}
	if cfg.maxMemItems <= 0 {
		log.Fatalf("-max-memory-items must be positive, got %d", *maxMemItems)
	}

	if !cfg.inMemory {
		if err := os.MkdirAll(cfg.cacheDir, 0o755); err != nil {
			log.Fatalf("unable to create cache directory %s: %v", cfg.cacheDir, err)
		}
	}

	srv := newProxyServer(cfg)

	mux := http.NewServeMux()
	mux.HandleFunc("/proxy", srv.serveProxy)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprintln(w, "ok")
	})

	httpServer := &http.Server{
		Addr:              ":" + *port,
		Handler:           mux,
		ReadHeaderTimeout: 15 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		<-ctx.Done()
		log.Println("shutting down gracefully...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			log.Printf("shutdown error: %v", err)
		}
	}()

	log.Printf("Running on port %s (in-memory=%t, cache-dir=%s, max-size=%dMB, timeout=%ds, ssrf-protection=%t)",
		*port, cfg.inMemory, cfg.cacheDir, *maxSizeMB, *timeoutSec, !cfg.allowPrivate)
	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("server error: %v", err)
	}
	log.Println("server stopped")
}
