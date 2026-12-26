package main

import (
	"context"
	"math"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Mainland mirror CDN pool directly from Bilibili-thread-ripper (src/cdn-resolver.js).
var MainlandHosts = []string{
	"upos-sz-mirrorali.bilivideo.com",
	"upos-sz-mirrorhw.bilivideo.com",
	"upos-sz-mirrorbos.bilivideo.com",
	"upos-sz-mirror08c.bilivideo.com",
	"upos-sz-mirrorbd.bilivideo.com",
	"upos-sz-mirror14b.bilivideo.com",
	"upos-sz-estgoss.bilivideo.com",
	"upos-sz-mirrorcos.bilivideo.com",
	"upos-sz-mirrorcoso1.bilivideo.com",
}

var (
	mediaSuffixRE = regexp.MustCompile(`(?i)\.(?:m4s|mp4|flv)$`)
	mediaHostRE   = regexp.MustCompile(`(?i)(?:^|\.)(?:bilivideo\.(?:com|cn|net)|akamaized\.net|szbdyd\.com|hdslb\.com|xycdn\.com|mountaintoys\.cn|nexusedgeio\.com|ahdohpiechei\.com)$`)
	mcdnHostRE    = regexp.MustCompile(`(?i)(?:^|\.)mcdn\.`)
)

func IsBilibiliMediaHost(host string) bool {
	h := stripPort(strings.ToLower(strings.TrimSpace(host)))
	if h == "" {
		return false
	}
	if strings.HasSuffix(h, ".akamaized.net") {
		return strings.HasPrefix(h, "upos-")
	}
	return mediaHostRE.MatchString(h)
}

func IsMediaPath(path string) bool {
	return mediaSuffixRE.MatchString(path)
}

// IsAcceleratableMedia returns true only for real Bilibili VOD mirror files (/upgcxcode/*.m4s|mp4|flv),
// excluding static splash ads (/ssaxcode/) that do not exist on mainland mirror nodes.
func IsAcceleratableMedia(host, path, rawQuery string) bool {
	if !IsMediaPath(path) || IsRelayURL(host, path, rawQuery) {
		return false
	}
	if !strings.Contains(path, "/upgcxcode/") {
		return false
	}
	return IsBilibiliMediaHost(host) || IsBilibiliIPDirectMedia(host, path)
}

// IsBilibiliIPDirectMedia detects mobile/TV App requests that resolved a Bilibili CDN
// via internal HTTPDNS and sent an IP literal in the Host header for /upgcxcode/*.m4s.
func IsBilibiliIPDirectMedia(host, path string) bool {
	h := stripPort(strings.TrimSpace(host))
	if net.ParseIP(h) == nil {
		return false
	}
	return strings.Contains(path, "/upgcxcode/") && IsMediaPath(path)
}

func IsRelayURL(host, path, rawQuery string) bool {
	h := stripPort(strings.ToLower(host))
	if mcdnHostRE.MatchString(h) {
		return true
	}
	if strings.HasPrefix(strings.ToLower(path), "/v1/resource/") {
		return true
	}
	if q, err := url.ParseQuery(rawQuery); err == nil {
		if strings.EqualFold(q.Get("os"), "mcdn") {
			return true
		}
	}
	return false
}

func SwapHost(rawURL, targetHost string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	u.Scheme = "https"
	u.Host = targetHost
	return u.String()
}

func stripPort(hostport string) string {
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return h
	}
	return hostport
}

// DirectDNS resolves upstream hostnames directly via public resolvers,
// completely bypassing local AdGuardHome/dnsmasq to prevent DNS loops.
type DirectDNS struct {
	servers []string
	mu      sync.RWMutex
	cache   map[string]dnsEntry
}

type dnsEntry struct {
	ips     []string
	expires time.Time
}

func NewDirectDNS(servers []string) *DirectDNS {
	if len(servers) == 0 {
		servers = []string{"1.1.1.1:53", "8.8.8.8:53", "223.5.5.5:53"}
	}
	return &DirectDNS{
		servers: servers,
		cache:   make(map[string]dnsEntry),
	}
}

func (d *DirectDNS) LookupIPv4First(ctx context.Context, host string) ([]string, error) {
	if ip := net.ParseIP(host); ip != nil {
		return []string{ip.String()}, nil
	}
	host = strings.ToLower(strings.TrimSpace(host))

	d.mu.RLock()
	if ent, ok := d.cache[host]; ok && time.Now().Before(ent.expires) && len(ent.ips) > 0 {
		d.mu.RUnlock()
		return ent.ips, nil
	}
	d.mu.RUnlock()

	var lastErr error
	for _, srv := range d.servers {
		r := &net.Resolver{
			PreferGo: true,
			Dial: func(dctx context.Context, network, _ string) (net.Conn, error) {
				dialer := &net.Dialer{Timeout: 2 * time.Second}
				return dialer.DialContext(dctx, "udp", srv)
			},
		}
		lctx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
		addrs, err := r.LookupIPAddr(lctx, host)
		cancel()
		if err != nil || len(addrs) == 0 {
			lastErr = err
			continue
		}
		var v4, v6 []string
		for _, a := range addrs {
			if a.IP.To4() != nil {
				v4 = append(v4, a.IP.String())
			} else {
				v6 = append(v6, a.IP.String())
			}
		}
		ips := append(v4, v6...)
		if len(ips) > 0 {
			d.mu.Lock()
			if len(d.cache) > 512 {
				d.cache = make(map[string]dnsEntry)
			}
			d.cache[host] = dnsEntry{ips: ips, expires: time.Now().Add(5 * time.Minute)}
			d.mu.Unlock()
			return ips, nil
		}
	}
	if lastErr == nil {
		lastErr = &net.DNSError{Err: "no upstream DNS answer", Name: host}
	}
	return nil, lastErr
}

// CDNPool tracks node speeds, failure backoffs, and exploration rotation.
type CDNPool struct {
	mu           sync.Mutex
	hosts        []string
	stats        map[string]*NodeStat
	exploreIndex int
}

type NodeStat struct {
	Host           string    `json:"host"`
	Bps            float64   `json:"bps"`
	AvgPieceMs     float64   `json:"avgPieceMs"`
	Successes      int64     `json:"successes"`
	Failures       int64     `json:"failures"`
	ConsecFailures int       `json:"consecFailures"`
	Bytes          int64     `json:"bytes"`
	BlockedUntil   time.Time `json:"blockedUntil"`
	LastSuccessAt  time.Time `json:"lastSuccessAt"`
	LastMeasuredAt time.Time `json:"lastMeasuredAt"`
}

type NodeSnapshot struct {
	Host      string  `json:"host"`
	State     string  `json:"state"`
	Mbps      float64 `json:"mbps"`
	Successes int64   `json:"successes"`
	Failures  int64   `json:"failures"`
	BytesMB   float64 `json:"bytesMB"`
}

const (
	// Keep historical speed rankings for 20 minutes so idle pauses don't forget which nodes are fast.
	measurementTTL      = 20 * time.Minute
	speedSampleMinBytes = 48 * 1024
)

func NewCDNPool(hosts []string) *CDNPool {
	if len(hosts) == 0 {
		hosts = MainlandHosts
	}
	p := &CDNPool{
		hosts: append([]string(nil), hosts...),
		stats: make(map[string]*NodeStat, len(hosts)),
	}
	for _, h := range hosts {
		p.stats[h] = &NodeStat{Host: h}
	}
	return p
}

func (p *CDNPool) getOrCreateLocked(host string) *NodeStat {
	st, ok := p.stats[host]
	if !ok {
		st = &NodeStat{Host: host}
		p.stats[host] = st
	}
	return st
}

func (p *CDNPool) RecordSuccess(host string, bytes int64, elapsed time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.getOrCreateLocked(host)
	now := time.Now()
	st.Successes++
	st.ConsecFailures = 0
	st.BlockedUntil = time.Time{}
	st.LastSuccessAt = now
	st.Bytes += bytes
	if bytes >= speedSampleMinBytes && elapsed > 0 {
		bps := float64(bytes) / elapsed.Seconds()
		ms := float64(elapsed.Milliseconds())
		if st.Bps == 0 {
			st.Bps = bps
			st.AvgPieceMs = ms
		} else {
			st.Bps = st.Bps*0.65 + bps*0.35
			st.AvgPieceMs = st.AvgPieceMs*0.65 + ms*0.35
		}
		st.LastMeasuredAt = now
	}
}

func (p *CDNPool) RecordFailure(host string, statusCode int, receivedBytes int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.getOrCreateLocked(host)
	st.Failures++
	st.ConsecFailures++
	exp := st.ConsecFailures
	if exp > 4 {
		exp = 4
	}
	cooldown := time.Duration(3*int(math.Pow(2, float64(exp)))) * time.Second
	if statusCode >= 400 && statusCode < 500 && receivedBytes == 0 {
		cooldown = 60 * time.Second
	}
	if cooldown > 60*time.Second {
		cooldown = 60 * time.Second
	}
	st.BlockedUntil = time.Now().Add(cooldown)
}

func (p *CDNPool) AvgPieceDuration() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	var sum float64
	var cnt int
	now := time.Now()
	for _, st := range p.stats {
		if st.AvgPieceMs > 0 && now.Sub(st.LastMeasuredAt) < measurementTTL {
			sum += st.AvgPieceMs
			cnt++
		}
	}
	if cnt == 0 {
		return 0
	}
	return time.Duration(sum/float64(cnt)) * time.Millisecond
}

// Candidates returns ordered candidate URLs across the original non-relay edge host
// and healthy mainland mirror nodes.
// - During startup (first 2 MiB), origHost (e.g., nearby overseas edge) is tried FIRST
//   for ~150-300ms instant TTFB, hedged rapidly against the fastest mainland mirrors.
// - During steady state, origHost competes dynamically by real measured throughput alongside
//   the top mainland mirrors so hot videos stay blazing fast while cold/throttled videos
//   automatically shift load onto multi-threaded mainland mirrors.
func (p *CDNPool) Candidates(origURL string, pieceIdx int, startup bool) []string {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()

	// Check if origURL points to a usable non-relay, non-IP edge host (e.g. cosov / akam / aliov).
	var origHTTPS, origHost string
	var origStat *NodeStat
	if u, err := url.Parse(origURL); err == nil {
		h := strings.ToLower(strings.TrimSpace(u.Hostname()))
		if h != "" && net.ParseIP(h) == nil && !IsRelayURL(h, u.Path, u.RawQuery) {
			origHost = h
			u.Scheme = "https"
			u.Host = h
			origHTTPS = u.String()
			origStat = p.getOrCreateLocked(h)
		}
	}
	origHealthy := origStat != nil && !origStat.BlockedUntil.After(now)

	var available, blocked []*NodeStat
	for _, h := range p.hosts {
		if h == origHost {
			continue
		}
		st := p.getOrCreateLocked(h)
		if st.BlockedUntil.After(now) {
			blocked = append(blocked, st)
		} else {
			available = append(available, st)
		}
	}
	pool := available
	if len(pool) == 0 {
		pool = blocked
	}

	var measured, untested []*NodeStat
	for _, st := range pool {
		if st.Bps > 0 && now.Sub(st.LastMeasuredAt) < measurementTTL {
			measured = append(measured, st)
		} else {
			untested = append(untested, st)
		}
	}
	sort.Slice(measured, func(i, j int) bool {
		return measured[i].Bps > measured[j].Bps
	})

	ordered := make([]string, 0, len(pool)+2)
	if len(measured) > 0 {
		// Concentrate steady traffic across the top 4 fastest mainland mirrors to avoid slow-tail stalls.
		topN := len(measured)
		if topN > 4 {
			topN = 4
		}
		start := pieceIdx % topN
		for i := 0; i < topN; i++ {
			ordered = append(ordered, measured[(start+i)%topN].Host)
		}
		if len(untested) > 0 {
			expHost := untested[p.exploreIndex%len(untested)].Host
			p.exploreIndex++
			ordered = append(ordered, expHost)
		}
		for i := topN; i < len(measured); i++ {
			ordered = append(ordered, measured[i].Host)
		}
		for _, st := range untested {
			if !containsString(ordered, st.Host) {
				ordered = append(ordered, st.Host)
			}
		}
	} else if len(untested) > 0 {
		start := pieceIdx % len(untested)
		for i := 0; i < len(untested); i++ {
			ordered = append(ordered, untested[(start+i)%len(untested)].Host)
		}
	}

	urls := make([]string, 0, len(ordered)+2)
	seen := make(map[string]struct{}, len(ordered)+2)
	addURL := func(u string) {
		if u == "" {
			return
		}
		if _, ok := seen[u]; !ok {
			seen[u] = struct{}{}
			urls = append(urls, u)
		}
	}

	if origHealthy {
		origFresh := origStat.Bps > 0 && now.Sub(origStat.LastMeasuredAt) < measurementTTL
		topMainlandBps := 0.0
		if len(measured) > 0 {
			topMainlandBps = measured[0].Bps
		}
		if startup {
			// Startup (first 2 MiB): always try the nearby edge first for sub-300ms first-byte!
			addURL(origHTTPS)
		} else if !origFresh || topMainlandBps == 0 || origStat.Bps >= topMainlandBps*0.85 {
			// Steady state: when origHost is fast (e.g. nearby overseas edge vs mainland mirrors),
			// let it carry 2/3 of steady blocks while top mainland mirrors carry the rest & act as hedges.
			if origStat.Bps >= topMainlandBps*1.5 || pieceIdx%2 == 0 {
				addURL(origHTTPS)
			}
		}
	}

	for _, h := range ordered {
		addURL(SwapHost(origURL, h))
	}
	if origHTTPS != "" {
		addURL(origHTTPS)
	}
	addURL(origURL)
	return urls
}

func (p *CDNPool) Snapshot() []NodeSnapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	included := make(map[string]struct{}, len(p.stats))
	out := make([]NodeSnapshot, 0, len(p.stats))
	addStat := func(st *NodeStat) {
		if _, ok := included[st.Host]; ok {
			return
		}
		included[st.Host] = struct{}{}
		state := "untested"
		if st.BlockedUntil.After(now) {
			state = "cooldown"
		} else if !st.LastSuccessAt.IsZero() {
			state = "healthy"
		}
		out = append(out, NodeSnapshot{
			Host:      st.Host,
			State:     state,
			Mbps:      math.Round(st.Bps*8/1_000_000*100) / 100,
			Successes: st.Successes,
			Failures:  st.Failures,
			BytesMB:   math.Round(float64(st.Bytes)/1024/1024*100) / 100,
		})
	}
	for _, h := range p.hosts {
		addStat(p.getOrCreateLocked(h))
	}
	// Also include dynamically measured edge hosts (e.g. cosov / akam) that have real traffic.
	for _, st := range p.stats {
		if st.Successes > 0 || st.Failures > 0 {
			addStat(st)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Mbps > out[j].Mbps
	})
	return out
}

func containsString(slice []string, target string) bool {
	for _, s := range slice {
		if s == target {
			return true
		}
	}
	return false
}
