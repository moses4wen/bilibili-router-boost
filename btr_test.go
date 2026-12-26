package main

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestRangeAndURLParsing(t *testing.T) {
	br, ok := ParseRequestRange("bytes=0-1023")
	if !ok || br.Start != 0 || br.End != 1023 || !br.HasEnd {
		t.Fatalf("unexpected bounded range: %+v %v", br, ok)
	}
	br, ok = ParseRequestRange("bytes=4096-")
	if !ok || br.Start != 4096 || br.HasEnd {
		t.Fatalf("unexpected open range: %+v %v", br, ok)
	}
	cr, ok := ParseContentRange("bytes 100-199/1000")
	if !ok || cr.Start != 100 || cr.End != 199 || cr.Total != 1000 {
		t.Fatalf("unexpected content-range: %+v %v", cr, ok)
	}
	if !IsAcceleratableMedia("upos-sz-mirroraliov.bilivideo.com", "/upgcxcode/1/2/3.m4s", "") {
		t.Fatal("expected upgcxcode bilivideo to accelerate")
	}
	if !IsAcceleratableMedia("upos-bstar1-mirrorakam.akamaized.net", "/upgcxcode/1/2/3.m4s", "") {
		t.Fatal("expected upos akamaized to accelerate")
	}
	if IsAcceleratableMedia("upos-sz-static.bilivideo.com", "/ssaxcode/y7/splash.mp4", "") {
		t.Fatal("must not accelerate /ssaxcode/ splash ads")
	}
	if IsAcceleratableMedia("apple.akamaized.net", "/upgcxcode/1.m4s", "") {
		t.Fatal("must not match non-upos akamaized host")
	}
	if IsAcceleratableMedia("xy111x222.mcdn.bilivideo.cn", "/upgcxcode/1.m4s", "") {
		t.Fatal("must not accelerate mcdn relay")
	}
	if !IsAcceleratableMedia("203.0.113.10", "/upgcxcode/1/2/3.m4s", "") {
		t.Fatal("expected IP-direct upgcxcode to accelerate")
	}
}

func TestCAAndLeafIssuance(t *testing.T) {
	dir := t.TempDir()
	ca, err := LoadOrCreateCA(dir)
	if err != nil {
		t.Fatalf("LoadOrCreateCA: %v", err)
	}
	cert, err := ca.GetCertificate(&tls.ClientHelloInfo{ServerName: "upos-sz-mirroraliov.bilivideo.com"})
	if err != nil || cert == nil {
		t.Fatalf("GetCertificate: %v", err)
	}
	ca2, err := LoadOrCreateCA(dir)
	if err != nil {
		t.Fatalf("reload CA: %v", err)
	}
	if !bytes.Equal(ca.CertPEM(), ca2.CertPEM()) {
		t.Fatal("reloaded CA PEM mismatch")
	}
}

func TestBlockAlignedRangePrefetchAndStreaming(t *testing.T) {
	payload := make([]byte, 2*1024*1024+12345)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}

	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		br, ok := ParseRequestRange(r.Header.Get("Range"))
		if !ok {
			http.Error(w, "need range", http.StatusBadRequest)
			return
		}
		end := br.End
		if !br.HasEnd || end >= int64(len(payload)) {
			end = int64(len(payload)) - 1
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", br.Start, end, len(payload)))
		w.Header().Set("Content-Length", fmt.Sprintf("%d", end-br.Start+1))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload[br.Start : end+1])
	}))
	defer upstream.Close()

	u, _ := url.Parse(upstream.URL)
	pool := NewCDNPool([]string{u.Host})
	cache := NewBlockCache(16 * 1024 * 1024)
	dl := NewDownloader(NewDirectDNS(nil), pool, cache, 8)
	dl.client = upstream.Client()
	dl.proxyClient = upstream.Client()

	// 1. Small init segment (non-block-aligned)
	rec0 := httptest.NewRecorder()
	req0 := httptest.NewRequest(http.MethodGet, upstream.URL+"/upgcxcode/test.m4s", nil)
	req0.Header.Set("Range", "bytes=0-1613")
	dl.ServeAccelerated(rec0, req0, upstream.URL+"/upgcxcode/test.m4s")
	body0, _ := io.ReadAll(rec0.Result().Body)
	if !bytes.Equal(body0, payload[0:1614]) {
		t.Fatalf("init segment mismatch: got %d", len(body0))
	}

	// Give background prefetcher a moment to warm next blocks
	time.Sleep(150 * time.Millisecond)

	// 2. Unaligned sequential segment (simulating Chrome dash.js 479 KB request)
	rec1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodGet, upstream.URL+"/upgcxcode/test.m4s", nil)
	req1.Header.Set("Range", "bytes=1614-490000")
	dl.ServeAccelerated(rec1, req1, upstream.URL+"/upgcxcode/test.m4s")
	body1, _ := io.ReadAll(rec1.Result().Body)
	if !bytes.Equal(body1, payload[1614:490001]) {
		t.Fatalf("sequential segment mismatch: got %d want %d", len(body1), 490001-1614)
	}
	if _, hits, _ := cache.Stats(); hits == 0 {
		t.Fatal("expected cache hits from aligned block prefetch")
	}

	// 3. Open-ended streaming range
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, upstream.URL+"/upgcxcode/test.m4s", nil)
	req2.Header.Set("Range", "bytes=500000-")
	dl.ServeAccelerated(rec2, req2, upstream.URL+"/upgcxcode/test.m4s")
	body2, _ := io.ReadAll(rec2.Result().Body)
	if !bytes.Equal(body2, payload[500000:]) {
		t.Fatalf("stream mismatch: got %d want %d", len(body2), len(payload)-500000)
	}
}

func TestHybridEdgeAndStartupCandidates(t *testing.T) {
	pool := NewCDNPool([]string{
		"upos-sz-mirror08c.bilivideo.com",
		"upos-sz-mirror14b.bilivideo.com",
		"upos-sz-mirrorbd.bilivideo.com",
		"upos-sz-mirrorcos.bilivideo.com",
		"upos-sz-mirrorbos.bilivideo.com",
	})
	origURL := "https://upos-sz-mirrorcosov.bilivideo.com/upgcxcode/1/2/test.m4s?sig=1"

	// Record faster speed on overseas edge than mainland mirrors
	pool.RecordSuccess("upos-sz-mirrorcosov.bilivideo.com", 128*1024, 60*time.Millisecond)
	pool.RecordSuccess("upos-sz-mirror08c.bilivideo.com", 128*1024, 400*time.Millisecond)
	pool.RecordSuccess("upos-sz-mirror14b.bilivideo.com", 128*1024, 700*time.Millisecond)

	// Startup blocks (0..15) must try fast origHost first
	cStartup := pool.Candidates(origURL, 2, true)
	if len(cStartup) < 2 || cStartup[0] != origURL {
		t.Fatalf("expected startup candidate[0] to be origURL, got %v", cStartup)
	}

	// Steady state when origHost is >=1.5x faster than mainland must still prioritize origHost
	cSteady := pool.Candidates(origURL, 25, false)
	if len(cSteady) < 2 || cSteady[0] != origURL {
		t.Fatalf("expected fast origHost to lead steady candidates, got %v", cSteady)
	}

	// When origHost enters cooldown, mainland mirrors take over immediately
	pool.RecordFailure("upos-sz-mirrorcosov.bilivideo.com", 403, 0)
	cCooldown := pool.Candidates(origURL, 2, true)
	if len(cCooldown) == 0 || cCooldown[0] == origURL {
		t.Fatalf("expected cooldown origHost to be deprioritized, got %v", cCooldown)
	}

	// Snapshot should include dynamically measured origHost
	foundOrig := false
	for _, s := range pool.Snapshot() {
		if s.Host == "upos-sz-mirrorcosov.bilivideo.com" {
			foundOrig = true
		}
	}
	if !foundOrig {
		t.Fatal("expected Snapshot() to include dynamically measured origHost")
	}
}
