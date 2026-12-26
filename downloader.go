package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	reqRangeRE     = regexp.MustCompile(`(?i)^bytes=(\d+)-(\d*)$`)
	contentRangeRE = regexp.MustCompile(`(?i)^bytes\s+(\d+)-(\d+)/(\d+|\*)$`)
)

type ByteRange struct {
	Start  int64
	End    int64
	HasEnd bool
}

func ParseRequestRange(header string) (ByteRange, bool) {
	m := reqRangeRE.FindStringSubmatch(strings.TrimSpace(header))
	if m == nil {
		return ByteRange{}, false
	}
	start, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || start < 0 {
		return ByteRange{}, false
	}
	if m[2] == "" {
		return ByteRange{Start: start, End: -1, HasEnd: false}, true
	}
	end, err := strconv.ParseInt(m[2], 10, 64)
	if err != nil || end < start {
		return ByteRange{}, false
	}
	return ByteRange{Start: start, End: end, HasEnd: true}, true
}

type ParsedContentRange struct {
	Start int64
	End   int64
	Total int64
}

func ParseContentRange(header string) (ParsedContentRange, bool) {
	m := contentRangeRE.FindStringSubmatch(strings.TrimSpace(header))
	if m == nil {
		return ParsedContentRange{}, false
	}
	start, err1 := strconv.ParseInt(m[1], 10, 64)
	end, err2 := strconv.ParseInt(m[2], 10, 64)
	if err1 != nil || err2 != nil || start < 0 || end < start {
		return ParsedContentRange{}, false
	}
	var total int64 = -1
	if m[3] != "*" {
		t, err := strconv.ParseInt(m[3], 10, 64)
		if err != nil || t <= end {
			return ParsedContentRange{}, false
		}
		total = t
	}
	return ParsedContentRange{Start: start, End: end, Total: total}, true
}

type BlockResult struct {
	Data        []byte
	Total       int64
	ContentType string
	Host        string
	FromCache   bool
}

type inflightCall struct {
	done chan struct{}
	res  *BlockResult
	err  error
}

type RecentReq struct {
	Time      string  `json:"time"`
	Client    string  `json:"client"`
	Proto     string  `json:"proto"`
	Host      string  `json:"host"`
	Mode      string  `json:"mode"`
	SizeKB    float64 `json:"sizeKB"`
	ElapsedMs int64   `json:"elapsedMs"`
	Mbps      float64 `json:"mbps"`
	Note      string  `json:"note,omitempty"`
}

type prefetchState struct {
	gen    uint64
	cancel context.CancelFunc
}

const (
	// First 2 MiB (16 x 128 KiB blocks) are startup-critical: prioritize nearby edge + aggressive 250ms hedging.
	startupBlockLimit = 16
	// Prefetch 6 MiB (48 x 128 KiB blocks) ahead of the playhead in the background!
	prefetchBlocksAhead        = 48
	prefetchBlocksInitProbe    = 4 // Only 512 KiB on tiny moov/sidx header probes (avoids wasting traffic on hover previews)
	maxConcurrentPrefetchFiles = 3
)

type Downloader struct {
	dns         *DirectDNS
	pool        *CDNPool
	cache       *BlockCache
	client      *http.Client
	proxyClient *http.Client
	concurrency int
	hedgeDelay  time.Duration

	// Global semaphore bounding total concurrent upstream CDN sockets across foreground + prefetch.
	fgSem chan struct{}
	bgSem chan struct{}

	// Per-block singleflight deduplication so foreground player requests instantly join in-flight prefetches!
	flightMu sync.Mutex
	flights  map[string]*inflightCall

	// Per-file prefetch cancellation + bounded active file tracking so maps never leak
	// and rapid video switching never piles up background workers.
	prefetchMu    sync.Mutex
	prefetches    map[string]prefetchState
	prefetchOrder []string
	prefetchGen   uint64

	accelReqs       atomic.Int64
	passthroughReqs atomic.Int64
	fallbackReqs    atomic.Int64
	bytesDelivered  atomic.Int64
	activeStreams   atomic.Int64
	prefetchDone    atomic.Int64

	logMu  sync.Mutex
	recent []RecentReq
}

func NewDownloader(dns *DirectDNS, pool *CDNPool, cache *BlockCache, concurrency int) *Downloader {
	if concurrency <= 0 {
		concurrency = 24
	}
	dialCtx := func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		ips, err := dns.LookupIPv4First(ctx, host)
		if err != nil {
			return nil, err
		}
		dialer := &net.Dialer{
			Timeout:   4 * time.Second,
			KeepAlive: 30 * time.Second,
		}
		var lastErr error
		for i, ip := range ips {
			if i >= 3 {
				break
			}
			conn, derr := dialer.DialContext(ctx, "tcp", net.JoinHostPort(ip, port))
			if derr == nil {
				return conn, nil
			}
			lastErr = derr
		}
		return nil, lastErr
	}

	// Force HTTP/1.1 on upstream CDN fetches so each worker gets its own independent TCP socket.
	cdnTransport := &http.Transport{
		DialContext:           dialCtx,
		ForceAttemptHTTP2:     false,
		TLSNextProto:          make(map[string]func(authority string, c *tls.Conn) http.RoundTripper),
		MaxIdleConns:          160,
		MaxIdleConnsPerHost:   24,
		MaxConnsPerHost:       32,
		IdleConnTimeout:       180 * time.Second,
		TLSHandshakeTimeout:   4 * time.Second,
		ResponseHeaderTimeout: 5 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}

	proxyTransport := &http.Transport{
		DialContext:         dialCtx,
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        64,
		IdleConnTimeout:     60 * time.Second,
		TLSHandshakeTimeout: 6 * time.Second,
	}

	bgSlots := concurrency - 6
	if bgSlots < 8 {
		bgSlots = 8
	}

	cdnClient := &http.Client{
		Transport: cdnTransport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return errors.New("too many redirects")
			}
			if IsRelayURL(req.URL.Hostname(), req.URL.Path, req.URL.RawQuery) {
				return errors.New("refusing redirect to mcdn relay")
			}
			if len(via) > 0 {
				if rng := via[0].Header.Get("Range"); rng != "" {
					req.Header.Set("Range", rng)
				}
				if ua := via[0].Header.Get("User-Agent"); ua != "" {
					req.Header.Set("User-Agent", ua)
				}
			}
			return nil
		},
	}

	return &Downloader{
		dns:         dns,
		pool:        pool,
		cache:       cache,
		client:      cdnClient,
		proxyClient: &http.Client{Transport: proxyTransport},
		concurrency: concurrency,
		hedgeDelay:  450 * time.Millisecond,
		fgSem:       make(chan struct{}, concurrency),
		bgSem:       make(chan struct{}, bgSlots),
		flights:     make(map[string]*inflightCall),
		prefetches:  make(map[string]prefetchState),
	}
}

func (d *Downloader) recordReq(r *http.Request, mode string, bytes int64, elapsed time.Duration, note string) {
	clientIP := stripPort(r.RemoteAddr)
	proto := "HTTPS"
	if r.TLS == nil {
		proto = "HTTP"
	}
	mbps := 0.0
	if bytes > 0 && elapsed > 0 {
		mbps = float64(bytes) * 8 / elapsed.Seconds() / 1_000_000
	}
	entry := RecentReq{
		Time:      time.Now().Format("15:04:05"),
		Client:    clientIP,
		Proto:     proto,
		Host:      stripPort(r.Host),
		Mode:      mode,
		SizeKB:    float64(bytes) / 1024,
		ElapsedMs: elapsed.Milliseconds(),
		Mbps:      mbps,
		Note:      note,
	}
	d.logMu.Lock()
	d.recent = append(d.recent, entry)
	if len(d.recent) > 25 {
		d.recent = d.recent[len(d.recent)-25:]
	}
	d.logMu.Unlock()
	if strings.HasPrefix(mode, "fallback") {
		log.Printf("[%s] %s %s %s %s %.1fKB %.1fMbps (%s)", mode, clientIP, proto, stripPort(r.Host), r.Header.Get("Range"), entry.SizeKB, mbps, note)
	}
}

func (d *Downloader) Recent() []RecentReq {
	d.logMu.Lock()
	defer d.logMu.Unlock()
	out := make([]RecentReq, len(d.recent))
	for i := range d.recent {
		out[len(d.recent)-1-i] = d.recent[i]
	}
	return out
}

func fileKeyOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	p := u.Path
	if idx := strings.LastIndex(p, "/"); idx >= 0 {
		return p[idx+1:]
	}
	return p
}

func (d *Downloader) upstreamHeaders(r *http.Request) http.Header {
	h := make(http.Header)
	if ref := r.Header.Get("Referer"); ref != "" {
		h.Set("Referer", ref)
	}
	h.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36")
	if orig := r.Header.Get("Origin"); orig != "" {
		h.Set("Origin", orig)
	}
	return h
}

func writeCORSHeaders(w http.ResponseWriter, r *http.Request) {
	origin := r.Header.Get("Origin")
	if origin != "" {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Vary", "Origin")
	} else {
		w.Header().Set("Access-Control-Allow-Origin", "*")
	}
	w.Header().Set("Access-Control-Expose-Headers", "Content-Length, Content-Range, Accept-Ranges")
}

func (d *Downloader) fetchAttempt(ctx context.Context, targetURL string, start, end int64, baseHeaders http.Header, isBG bool) (*BlockResult, error) {
	sem := d.fgSem
	if isBG {
		sem = d.bgSem
	}
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	u, err := url.Parse(targetURL)
	if err != nil {
		return nil, err
	}
	host := u.Hostname()
	attemptCtx, cancel := context.WithTimeout(ctx, 14*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(attemptCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	for k, vv := range baseHeaders {
		for _, v := range vv {
			req.Header.Add(k, v)
		}
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))

	started := time.Now()
	resp, err := d.client.Do(req)
	if err != nil {
		if !errors.Is(ctx.Err(), context.Canceled) {
			d.pool.RecordFailure(host, 0, 0)
		}
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusPartialContent {
		if !errors.Is(ctx.Err(), context.Canceled) {
			d.pool.RecordFailure(host, resp.StatusCode, 0)
		}
		return nil, fmt.Errorf("http %d from %s", resp.StatusCode, host)
	}

	cr, ok := ParseContentRange(resp.Header.Get("Content-Range"))
	eofClamped := ok && cr.Total > 0 && cr.End == cr.Total-1 && cr.End <= end
	if !ok || cr.Start != start || (!eofClamped && cr.End != end) || cr.Total <= 0 {
		d.pool.RecordFailure(host, resp.StatusCode, 0)
		return nil, fmt.Errorf("bad content-range %q from %s", resp.Header.Get("Content-Range"), host)
	}
	expectedLen := cr.End - cr.Start + 1

	buf := make([]byte, 0, expectedLen)
	tmp := make([]byte, 32*1024)
	var received int64
	for {
		stallTimer := time.AfterFunc(4000*time.Millisecond, cancel)
		n, rerr := resp.Body.Read(tmp)
		stallTimer.Stop()
		if n > 0 {
			buf = append(buf, tmp[:n]...)
			received += int64(n)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			if !errors.Is(ctx.Err(), context.Canceled) {
				d.pool.RecordFailure(host, 0, received)
			}
			return nil, rerr
		}
		if received > expectedLen {
			d.pool.RecordFailure(host, 0, received)
			return nil, fmt.Errorf("body overflow from %s", host)
		}
	}
	if received != expectedLen {
		if !errors.Is(ctx.Err(), context.Canceled) {
			d.pool.RecordFailure(host, 0, received)
		}
		return nil, fmt.Errorf("short read %d/%d from %s", received, expectedLen, host)
	}

	d.pool.RecordSuccess(host, received, time.Since(started))
	return &BlockResult{
		Data:        buf,
		Total:       cr.Total,
		ContentType: resp.Header.Get("Content-Type"),
		Host:        host,
	}, nil
}

// GetBlock fetches an aligned 128 KiB block with LRU caching + in-flight singleflight dedup.
func (d *Downloader) GetBlock(ctx context.Context, origURL, fk string, blockIdx int64, baseHeaders http.Header, startup bool, isBG bool) (*BlockResult, error) {
	if data, total, ct, ok := d.cache.GetBlock(fk, blockIdx); ok {
		return &BlockResult{Data: data, Total: total, ContentType: ct, Host: "cache", FromCache: true}, nil
	}

	key := blockKey(fk, blockIdx)
	d.flightMu.Lock()
	if call, ok := d.flights[key]; ok {
		d.flightMu.Unlock()
		select {
		case <-call.done:
			if call.err != nil {
				return nil, call.err
			}
			// Return a copy of metadata marking cache/shared hit
			cp := *call.res
			return &cp, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &inflightCall{done: make(chan struct{})}
	d.flights[key] = call
	d.flightMu.Unlock()

	// Always give each in-flight block its own bounded timeout context (never tied to a
	// background prefetch context that a subsequent sequential request could cancel mid-flight
	// while a foreground reader is awaiting the same singleflight block!).
	fetchCtx, cancel := context.WithTimeout(context.Background(), 16*time.Second)
	go func() {
		defer cancel()
		start := blockIdx * BlockSize
		end := start + BlockSize - 1
		if knownTotal := d.cache.FileTotal(fk); knownTotal > 0 && end >= knownTotal {
			if start >= knownTotal {
				call.err = fmt.Errorf("block %d past EOF %d", blockIdx, knownTotal)
				close(call.done)
				d.flightMu.Lock()
				delete(d.flights, key)
				d.flightMu.Unlock()
				return
			}
			end = knownTotal - 1
		}
		res, err := d.downloadBlock(fetchCtx, origURL, int(blockIdx), start, end, baseHeaders, startup, isBG)
		if err == nil && res != nil {
			d.cache.PutBlock(fk, blockIdx, res.Data, res.Total, res.ContentType)
			if isBG {
				d.prefetchDone.Add(1)
			}
		}
		call.res = res
		call.err = err
		close(call.done)
		d.flightMu.Lock()
		delete(d.flights, key)
		d.flightMu.Unlock()
	}()

	select {
	case <-call.done:
		return call.res, call.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (d *Downloader) downloadBlock(ctx context.Context, origURL string, pieceIdx int, start, end int64, baseHeaders http.Header, startup bool, isBG bool) (*BlockResult, error) {
	isStartupBlock := startup || pieceIdx < startupBlockLimit
	candidates := d.pool.Candidates(origURL, pieceIdx, isStartupBlock)
	if len(candidates) == 0 {
		return nil, errors.New("no candidate CDN URLs")
	}

	// Block 0 (init/moov/sidx): immediate 2-way race (nearby edge + fastest mainland mirror) for instant start!
	if isStartupBlock && start == 0 && len(candidates) >= 2 {
		if res, err := d.raceImmediate(ctx, candidates[:2], start, end, baseHeaders, isBG); err == nil {
			return res, nil
		}
	}

	hedgeDelay := d.hedgeDelay
	if avg := d.pool.AvgPieceDuration(); avg > 0 {
		dyn := time.Duration(float64(avg) * 1.4)
		if dyn < 250*time.Millisecond {
			dyn = 250 * time.Millisecond
		}
		if dyn < hedgeDelay {
			hedgeDelay = dyn
		}
	}
	if isStartupBlock {
		hedgeDelay = 250 * time.Millisecond
	}

	var lastErr error
	maxPairs := 4
	if isBG && !isStartupBlock {
		maxPairs = 2 // keep deep background prefetch lightweight
	}
	for offset := 0; offset < len(candidates) && offset < maxPairs*2; offset += 2 {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		pair := candidates[offset:]
		if len(pair) > 2 {
			pair = pair[:2]
		}
		res, err := d.racePair(ctx, pair, start, end, baseHeaders, hedgeDelay, isBG)
		if err == nil {
			return res, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

func (d *Downloader) raceImmediate(ctx context.Context, urls []string, start, end int64, baseHeaders http.Header, isBG bool) (*BlockResult, error) {
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type outcome struct {
		res *BlockResult
		err error
	}
	ch := make(chan outcome, len(urls))
	for _, u := range urls {
		go func(target string) {
			res, err := d.fetchAttempt(rctx, target, start, end, baseHeaders, isBG)
			ch <- outcome{res: res, err: err}
		}(u)
	}
	var lastErr error
	for range urls {
		out := <-ch
		if out.err == nil && out.res != nil {
			cancel()
			return out.res, nil
		}
		lastErr = out.err
	}
	return nil, lastErr
}

func (d *Downloader) racePair(ctx context.Context, pair []string, start, end int64, baseHeaders http.Header, hedgeDelay time.Duration, isBG bool) (*BlockResult, error) {
	if len(pair) == 1 {
		return d.fetchAttempt(ctx, pair[0], start, end, baseHeaders, isBG)
	}
	pairCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	type outcome struct {
		res *BlockResult
		err error
	}
	ch := make(chan outcome, 2)
	firstFailed := make(chan struct{})

	go func() {
		res, err := d.fetchAttempt(pairCtx, pair[0], start, end, baseHeaders, isBG)
		if err != nil {
			close(firstFailed)
		}
		ch <- outcome{res: res, err: err}
	}()

	go func() {
		timer := time.NewTimer(hedgeDelay)
		defer timer.Stop()
		select {
		case <-pairCtx.Done():
			ch <- outcome{err: pairCtx.Err()}
			return
		case <-firstFailed:
		case <-timer.C:
		}
		if pairCtx.Err() != nil {
			ch <- outcome{err: pairCtx.Err()}
			return
		}
		res, err := d.fetchAttempt(pairCtx, pair[1], start, end, baseHeaders, isBG)
		ch <- outcome{res: res, err: err}
	}()

	var lastErr error
	for i := 0; i < 2; i++ {
		out := <-ch
		if out.err == nil && out.res != nil {
			cancel()
			return out.res, nil
		}
		lastErr = out.err
	}
	return nil, lastErr
}

func (d *Downloader) hasActivePrefetch(fk string) bool {
	d.prefetchMu.Lock()
	defer d.prefetchMu.Unlock()
	_, ok := d.prefetches[fk]
	return ok
}

// triggerPrefetch asynchronously warms upcoming 128 KiB blocks into router RAM
// so sequential DASH / mobile App requests hit RAM at 200+ Mbps!
func (d *Downloader) triggerPrefetch(origURL, fk string, nextBlock int64, total int64, baseHeaders http.Header, count int) {
	if total <= 0 || count <= 0 {
		return
	}
	maxBlock := (total - 1) / BlockSize
	if nextBlock > maxBlock {
		return
	}
	endBlock := nextBlock + int64(count) - 1
	if endBlock > maxBlock {
		endBlock = maxBlock
	}

	hdrCopy := baseHeaders.Clone()

	d.prefetchMu.Lock()
	if old, ok := d.prefetches[fk]; ok {
		old.cancel()
	} else {
		d.prefetchOrder = append(d.prefetchOrder, fk)
		for len(d.prefetchOrder) > maxConcurrentPrefetchFiles {
			evict := d.prefetchOrder[0]
			d.prefetchOrder = d.prefetchOrder[1:]
			if ev, ok := d.prefetches[evict]; ok {
				ev.cancel()
				delete(d.prefetches, evict)
			}
		}
	}
	d.prefetchGen++
	gen := d.prefetchGen
	pctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	d.prefetches[fk] = prefetchState{gen: gen, cancel: cancel}
	d.prefetchMu.Unlock()

	go func() {
		defer func() {
			cancel()
			d.prefetchMu.Lock()
			if cur, ok := d.prefetches[fk]; ok && cur.gen == gen {
				delete(d.prefetches, fk)
				for i, name := range d.prefetchOrder {
					if name == fk {
						d.prefetchOrder = append(d.prefetchOrder[:i], d.prefetchOrder[i+1:]...)
						break
					}
				}
			}
			d.prefetchMu.Unlock()
		}()

		// Phase 1 (QUEUE_STARTUP): warm startup blocks (< 2 MiB) first with focused 4-way
		// concurrency so deep prefetch blocks never contend with the first seconds of playback!
		runBatch := func(from, to int64, workers int, startupPhase bool) {
			if from > to || pctx.Err() != nil {
				return
			}
			jobs := make(chan int64, to-from+1)
			queued := 0
			for b := from; b <= to; b++ {
				if !d.cache.HasBlock(fk, b) {
					jobs <- b
					queued++
				}
			}
			close(jobs)
			if queued == 0 {
				return
			}
			if queued < workers {
				workers = queued
			}
			var wg sync.WaitGroup
			for i := 0; i < workers; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for b := range jobs {
						if pctx.Err() != nil {
							return
						}
						_, _ = d.GetBlock(pctx, origURL, fk, b, hdrCopy, startupPhase, !startupPhase)
					}
				}()
			}
			wg.Wait()
		}

		startupEnd := int64(startupBlockLimit - 1)
		if endBlock < startupEnd {
			startupEnd = endBlock
		}
		if nextBlock <= startupEnd {
			runBatch(nextBlock, startupEnd, 4, true)
			nextBlock = startupEnd + 1
		}
		if nextBlock <= endBlock {
			runBatch(nextBlock, endBlock, 10, false)
		}
	}()
}

func (d *Downloader) ServeAccelerated(w http.ResponseWriter, r *http.Request, origURL string) {
	d.activeStreams.Add(1)
	defer d.activeStreams.Add(-1)

	baseHeaders := d.upstreamHeaders(r)
	rangeHdr := r.Header.Get("Range")
	if rangeHdr != "" {
		br, ok := ParseRequestRange(rangeHdr)
		if !ok {
			d.ServePassthrough(w, r, origURL)
			return
		}
		if br.HasEnd {
			d.serveBoundedRange(w, r, origURL, br.Start, br.End, baseHeaders)
			return
		}
		d.serveStreaming(w, r, origURL, br.Start, true, baseHeaders)
		return
	}
	d.serveStreaming(w, r, origURL, 0, false, baseHeaders)
}

func (d *Downloader) serveBoundedRange(w http.ResponseWriter, r *http.Request, origURL string, start, end int64, baseHeaders http.Header) {
	startedAt := time.Now()
	fk := fileKeyOf(origURL)

	firstBlock := start / BlockSize
	lastBlock := end / BlockSize
	if knownTotal := d.cache.FileTotal(fk); knownTotal > 0 && end >= knownTotal {
		end = knownTotal - 1
		lastBlock = end / BlockSize
	}
	numBlocks := int(lastBlock - firstBlock + 1)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	results := make([]*BlockResult, numBlocks)
	errs := make([]error, numBlocks)
	ready := make([]chan struct{}, numBlocks)
	for i := range ready {
		ready[i] = make(chan struct{})
	}

	workers := d.concurrency
	if numBlocks < workers {
		workers = numBlocks
	}
	jobs := make(chan int, numBlocks)
	for i := 0; i < numBlocks; i++ {
		jobs <- i
	}
	close(jobs)

	var wg sync.WaitGroup
	for wIdx := 0; wIdx < workers; wIdx++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				if ctx.Err() != nil {
					errs[i] = ctx.Err()
					close(ready[i])
					continue
				}
				bIdx := firstBlock + int64(i)
				res, err := d.GetBlock(ctx, origURL, fk, bIdx, baseHeaders, bIdx < startupBlockLimit, false)
				results[i] = res
				errs[i] = err
				if err != nil {
					cancel()
				}
				close(ready[i])
			}
		}()
	}

	flusher, _ := w.(http.Flusher)
	headersSent := false
	actualEnd := end
	var fileTotal int64
	var sentTotal int64
	allCache := true

	for i := 0; i < numBlocks; i++ {
		bIdx := firstBlock + int64(i)
		bStart := bIdx * BlockSize
		if headersSent && bStart > actualEnd {
			cancel()
			break
		}
		<-ready[i]
		if errs[i] != nil {
			cancel()
			wg.Wait()
			if !headersSent && r.Context().Err() == nil {
				d.fallbackReqs.Add(1)
				d.recordReq(r, "fallback", 0, time.Since(startedAt), errs[i].Error())
				d.ServePassthrough(w, r, origURL)
			}
			return
		}
		res := results[i]
		if !res.FromCache {
			allCache = false
		}
		if !headersSent {
			d.accelReqs.Add(1)
			fileTotal = res.Total
			if fileTotal > 0 && fileTotal-1 < actualEnd {
				actualEnd = fileTotal - 1
			}
			ct := res.ContentType
			if ct == "" {
				ct = "application/octet-stream"
			}
			writeCORSHeaders(w, r)
			w.Header().Set("Content-Type", ct)
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, actualEnd, fileTotal))
			w.Header().Set("Content-Length", strconv.FormatInt(actualEnd-start+1, 10))
			w.Header().Set("X-BTR-Gateway", fmt.Sprintf("v2-blk-%d", numBlocks))
			w.WriteHeader(http.StatusPartialContent)
			headersSent = true
			// Kick off background read-ahead prefetch:
			// - For tiny header probes (moov or sidx within the first 64 KiB), warm 4 startup blocks (512 KiB)
			//   without cancelling an already-running warm-up when sidx arrives right after moov!
			// - Once actual media playback starts (actualEnd >= 64 KiB), trigger full 6 MiB staged prefetch.
			if actualEnd < 64*1024 {
				if !d.hasActivePrefetch(fk) {
					d.triggerPrefetch(origURL, fk, (actualEnd/BlockSize)+1, fileTotal, baseHeaders, prefetchBlocksInitProbe)
				}
			} else {
				d.triggerPrefetch(origURL, fk, (actualEnd/BlockSize)+1, fileTotal, baseHeaders, prefetchBlocksAhead)
			}
		}

		// Slice exact bytes needed from this 128 KiB block
		sliceStart := int64(0)
		if start > bStart {
			sliceStart = start - bStart
		}
		sliceEnd := int64(len(res.Data))
		if wantEnd := actualEnd - bStart + 1; wantEnd < sliceEnd {
			sliceEnd = wantEnd
		}
		if sliceStart < sliceEnd {
			n, werr := w.Write(res.Data[sliceStart:sliceEnd])
			d.bytesDelivered.Add(int64(n))
			sentTotal += int64(n)
			if flusher != nil {
				flusher.Flush()
			}
			if werr != nil {
				cancel()
				wg.Wait()
				d.recordReq(r, fmt.Sprintf("v2-%d", numBlocks), sentTotal, time.Since(startedAt), "client-closed")
				return
			}
		}
		results[i] = nil
	}
	wg.Wait()
	mode := fmt.Sprintf("v2-multi-%d", numBlocks)
	note := ""
	if allCache {
		mode = "ram-prefetch"
		note = "cache-hit"
	}
	d.recordReq(r, mode, sentTotal, time.Since(startedAt), note)
}

func (d *Downloader) serveStreaming(w http.ResponseWriter, r *http.Request, origURL string, start int64, isRange bool, baseHeaders http.Header) {
	startedAt := time.Now()
	fk := fileKeyOf(origURL)
	firstBlock := start / BlockSize

	first, err := d.GetBlock(r.Context(), origURL, fk, firstBlock, baseHeaders, firstBlock == 0, false)
	if err != nil {
		if r.Context().Err() == nil {
			d.fallbackReqs.Add(1)
			d.recordReq(r, "fallback-stream", 0, time.Since(startedAt), err.Error())
			d.ServePassthrough(w, r, origURL)
		}
		return
	}

	total := first.Total
	end := total - 1
	remainingLen := total - start
	ct := first.ContentType
	if ct == "" {
		ct = "application/octet-stream"
	}

	d.accelReqs.Add(1)
	writeCORSHeaders(w, r)
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Length", strconv.FormatInt(remainingLen, 10))
	w.Header().Set("X-BTR-Gateway", "v2-stream")
	if isRange {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.WriteHeader(http.StatusOK)
	}

	flusher, _ := w.(http.Flusher)
	bStart := firstBlock * BlockSize
	offsetInFirst := start - bStart
	var sentTotal int64
	if offsetInFirst < int64(len(first.Data)) {
		n, werr := w.Write(first.Data[offsetInFirst:])
		d.bytesDelivered.Add(int64(n))
		sentTotal += int64(n)
		if flusher != nil {
			flusher.Flush()
		}
		if werr != nil {
			d.recordReq(r, "v2-stream", sentTotal, time.Since(startedAt), "client-closed")
			return
		}
	}

	maxBlock := end / BlockSize
	if firstBlock >= maxBlock {
		d.recordReq(r, "v2-stream", sentTotal, time.Since(startedAt), "")
		return
	}

	const windowSlots = 48 // 6 MiB lookahead window
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	type slot struct {
		bIdx int64
		done chan struct{}
		res  *BlockResult
		err  error
	}
	jobs := make(chan *slot, windowSlots)
	inFlight := make(chan *slot, windowSlots)

	var wg sync.WaitGroup
	workers := d.concurrency
	if workers > 16 {
		workers = 16
	}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for s := range jobs {
				if ctx.Err() != nil {
					s.err = ctx.Err()
					close(s.done)
					continue
				}
				res, ferr := d.GetBlock(ctx, origURL, fk, s.bIdx, baseHeaders, false, false)
				s.res = res
				s.err = ferr
				if ferr != nil {
					cancel()
				}
				close(s.done)
			}
		}()
	}

	go func() {
		defer close(jobs)
		defer close(inFlight)
		for b := firstBlock + 1; b <= maxBlock; b++ {
			if ctx.Err() != nil {
				return
			}
			s := &slot{bIdx: b, done: make(chan struct{})}
			select {
			case inFlight <- s:
			case <-ctx.Done():
				return
			}
			select {
			case jobs <- s:
			case <-ctx.Done():
				return
			}
		}
	}()

	for s := range inFlight {
		<-s.done
		if s.err != nil {
			cancel()
			break
		}
		nw, err := w.Write(s.res.Data)
		d.bytesDelivered.Add(int64(nw))
		sentTotal += int64(nw)
		s.res = nil
		if flusher != nil {
			flusher.Flush()
		}
		if err != nil {
			cancel()
			break
		}
	}
	cancel()
	wg.Wait()
	d.recordReq(r, "v2-stream", sentTotal, time.Since(startedAt), "")
}

func isHopByHop(k string) bool {
	switch strings.ToLower(k) {
	case "connection", "keep-alive", "proxy-authenticate", "proxy-authorization", "te", "trailers", "transfer-encoding", "upgrade":
		return true
	}
	return false
}

func (d *Downloader) ServePassthrough(w http.ResponseWriter, r *http.Request, origURL string) {
	d.passthroughReqs.Add(1)
	req, err := http.NewRequestWithContext(r.Context(), r.Method, origURL, r.Body)
	if err != nil {
		http.Error(w, "bad upstream url", http.StatusBadGateway)
		return
	}
	for k, vv := range r.Header {
		if strings.EqualFold(k, "Host") || isHopByHop(k) {
			continue
		}
		for _, v := range vv {
			req.Header.Add(k, v)
		}
	}
	resp, err := d.proxyClient.Do(req)
	if err != nil {
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for k, vv := range resp.Header {
		if isHopByHop(k) {
			continue
		}
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}
