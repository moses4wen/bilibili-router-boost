package main

import (
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"strings"
	"time"
)

var version = "v0.1.0"

type StatsResponse struct {
	Version         string         `json:"version"`
	Mode            string         `json:"mode"`
	HTTPSEnabled    bool           `json:"httpsEnabled"`
	UptimeSeconds   int64          `json:"uptimeSeconds"`
	AcceleratedReqs int64          `json:"acceleratedReqs"`
	PassthroughReqs int64          `json:"passthroughReqs"`
	FallbackReqs    int64          `json:"fallbackReqs"`
	ActiveStreams   int64          `json:"activeStreams"`
	PrefetchBlocks  int64          `json:"prefetchBlocks"`
	DeliveredMB     float64        `json:"deliveredMB"`
	CacheUsedMB     float64        `json:"cacheUsedMB"`
	CacheHits       int64          `json:"cacheHits"`
	CacheMisses     int64          `json:"cacheMisses"`
	Nodes           []NodeSnapshot `json:"nodes"`
	Recent          []RecentReq    `json:"recent"`
}

func main() {
	httpAddr := flag.String("http", ":9080", "transparent plain HTTP proxy listen address (empty to disable)")
	httpsAddr := flag.String("https", "", "transparent HTTPS proxy listen address, e.g. :9443 (empty = zero-CA HTTP-only mode)")
	adminAddr := flag.String("admin", ":9888", "admin & status dashboard HTTP listen address")
	virtualIP := flag.String("virtual-ip", "198.18.254.1", "virtual IP rewritten by AdGuardHome/dnsmasq in full-HTTPS mode")
	caDir := flag.String("ca-dir", "/etc/bilibili-router-boost", "directory to store ca.crt and ca.key (used only when -https is set)")
	concurrency := flag.Int("concurrency", 24, "max concurrent upstream CDN connections")
	cacheMB := flag.Int("cache-mb", 128, "in-memory LRU block cache size in MiB")
	dnsServers := flag.String("dns", "1.1.1.1:53,8.8.8.8:53,223.5.5.5:53", "comma-separated upstream DNS servers")
	flag.Parse()

	httpsEnabled := strings.TrimSpace(*httpsAddr) != ""
	httpEnabled := strings.TrimSpace(*httpAddr) != ""
	if !httpEnabled && !httpsEnabled {
		log.Fatalf("at least one of -http or -https must be set")
	}

	modeName := "zero-ca-http-only"
	if httpsEnabled && httpEnabled {
		modeName = "full-http+https"
	} else if httpsEnabled {
		modeName = "https-only"
	}

	var ca *CAManager
	if httpsEnabled {
		var err error
		ca, err = LoadOrCreateCA(*caDir)
		if err != nil {
			log.Fatalf("init CA failed: %v", err)
		}
		log.Printf("HTTPS mode enabled: Local CA ready in %s", *caDir)
	} else {
		log.Printf("Zero-CA HTTP-only mode enabled: no Local CA generated or loaded")
	}

	var servers []string
	for _, s := range strings.Split(*dnsServers, ",") {
		if t := strings.TrimSpace(s); t != "" {
			servers = append(servers, t)
		}
	}
	dns := NewDirectDNS(servers)
	pool := NewCDNPool(MainlandHosts)
	cache := NewBlockCache(int64(*cacheMB) * 1024 * 1024)
	dl := NewDownloader(dns, pool, cache, *concurrency)
	startedAt := time.Now()

	// Admin & status server (:9888)
	adminMux := http.NewServeMux()
	adminMux.HandleFunc("/ca.crt", func(w http.ResponseWriter, r *http.Request) {
		if ca == nil {
			http.Error(w, "HTTPS mode is disabled (running in zero-CA HTTP-only mode; no CA certificate exists).", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/x-x509-ca-cert")
		w.Header().Set("Content-Disposition", `attachment; filename="bilibili-router-boost-ca.crt"`)
		_, _ = w.Write(ca.CertPEM())
	})
	adminMux.HandleFunc("/api/stats", func(w http.ResponseWriter, r *http.Request) {
		usedMB, hits, misses := cache.Stats()
		resp := StatsResponse{
			Version:         version,
			Mode:            modeName,
			HTTPSEnabled:    httpsEnabled,
			UptimeSeconds:   int64(time.Since(startedAt).Seconds()),
			AcceleratedReqs: dl.accelReqs.Load(),
			PassthroughReqs: dl.passthroughReqs.Load(),
			FallbackReqs:    dl.fallbackReqs.Load(),
			ActiveStreams:   dl.activeStreams.Load(),
			PrefetchBlocks:  dl.prefetchDone.Load(),
			DeliveredMB:     math.Round(float64(dl.bytesDelivered.Load())/1024/1024*100) / 100,
			CacheUsedMB:     math.Round(usedMB*100) / 100,
			CacheHits:       hits,
			CacheMisses:     misses,
			Nodes:           pool.Snapshot(),
			Recent:          dl.Recent(),
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(resp)
	})
	adminMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(adminPageHTML))
	})

	go func() {
		log.Printf("Admin dashboard listening on %s", *adminAddr)
		if err := http.ListenAndServe(*adminAddr, adminMux); err != nil {
			log.Fatalf("admin server failed: %v", err)
		}
	}()

	proxyHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if host == "" && r.TLS != nil {
			host = r.TLS.ServerName
		}
		if host == "" {
			http.Error(w, "missing host", http.StatusBadRequest)
			return
		}
		scheme := "https"
		if r.TLS == nil {
			scheme = "http"
		}
		origURL := fmt.Sprintf("%s://%s%s", scheme, host, r.URL.RequestURI())
		if r.Method == http.MethodGet && IsAcceleratableMedia(host, r.URL.Path, r.URL.RawQuery) {
			dl.ServeAccelerated(w, r, origURL)
			return
		}
		dl.ServePassthrough(w, r, origURL)
	})

	errCh := make(chan error, 2)

	if httpEnabled {
		go func() {
			rawLn, err := net.Listen("tcp", *httpAddr)
			if err != nil {
				errCh <- fmt.Errorf("listen %s: %w", *httpAddr, err)
				return
			}
			vip := ""
			if httpsEnabled {
				vip = *virtualIP
			}
			smartLn := startSmartPort80Listener(rawLn, vip)
			log.Printf("Bilibili Router Boost %s smart HTTP/splice gateway listening on %s (mode=%s, concurrency=%d, cache=%dMB)", version, *httpAddr, modeName, *concurrency, *cacheMB)
			httpSrv := &http.Server{
				Handler:           proxyHandler,
				ReadHeaderTimeout: 10 * time.Second,
			}
			errCh <- fmt.Errorf("http server: %w", httpSrv.Serve(smartLn))
		}()
	}

	if httpsEnabled {
		go func() {
			tlsCfg := &tls.Config{
				GetCertificate: ca.GetCertificate,
				MinVersion:     tls.VersionTLS12,
				NextProtos:     []string{"h2", "http/1.1"},
			}
			ln, err := net.Listen("tcp", *httpsAddr)
			if err != nil {
				errCh <- fmt.Errorf("listen %s: %w", *httpsAddr, err)
				return
			}
			tlsLn := tls.NewListener(ln, tlsCfg)
			srv := &http.Server{
				Handler:           proxyHandler,
				ReadHeaderTimeout: 10 * time.Second,
			}
			log.Printf("Bilibili Router Boost %s HTTPS gateway listening on %s (concurrency=%d, cache=%dMB, block=128KB, prefetch=6MB)", version, *httpsAddr, *concurrency, *cacheMB)
			errCh <- fmt.Errorf("https server: %w", srv.Serve(tlsLn))
		}()
	}

	log.Fatal(<-errCh)
}

const adminPageHTML = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>Bilibili Router Boost</title>
<style>
  :root { color-scheme: light dark; font-family: -apple-system, BlinkMacSystemFont, "SF Pro Text", sans-serif; }
  body { max-width: 820px; margin: 24px auto; padding: 0 16px; line-height: 1.55; }
  .card { border: 1px solid rgba(128,128,128,.25); border-radius: 12px; padding: 16px 20px; margin-bottom: 16px; }
  .btn { display: inline-block; background: #fb7299; color: #fff; text-decoration: none; padding: 10px 18px; border-radius: 8px; font-weight: 600; }
  .badge { display: inline-block; padding: 4px 10px; border-radius: 999px; font-size: 0.85em; font-weight: 600; background: rgba(22,163,74,.14); color: #16a34a; }
  .grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(130px, 1fr)); gap: 12px; }
  .stat { padding: 10px; border-radius: 8px; background: rgba(128,128,128,.08); }
  .stat b { display: block; font-size: 1.3em; }
  table { width: 100%; border-collapse: collapse; font-size: 0.9em; }
  th, td { text-align: left; padding: 6px 8px; border-bottom: 1px solid rgba(128,128,128,.2); }
  .healthy { color: #16a34a; font-weight: 600; }
  .cooldown { color: #dc2626; font-weight: 600; }
  .untested { color: #888; }
</style>
</head>
<body>
  <h2>Bilibili Router Boost（路由器透明加速网关）</h2>
  <div class="card" id="mode-card">正在检测运行模式...</div>
  <div class="card">
    <h3>实时加速统计</h3>
    <div class="grid" id="summary">加载中...</div>
  </div>
  <div class="card">
    <h3>CDN 节点动态测速状态（海外边缘 + 大陆镜像）</h3>
    <table>
      <thead><tr><th>节点</th><th>状态</th><th>速度 (Mbps)</th><th>成功/失败</th><th>流量 (MB)</th></tr></thead>
      <tbody id="nodes"></tbody>
    </table>
  </div>
  <div class="card">
    <h3>最近加速请求（按局域网设备 IP 实时查看）</h3>
    <table>
      <thead><tr><th>时间</th><th>设备 IP</th><th>协议</th><th>模式</th><th>大小</th><th>速度</th><th>说明</th></tr></thead>
      <tbody id="recent"></tbody>
    </table>
  </div>
<script>
async function refresh() {
  try {
    const d = await (await fetch('/api/stats')).json();
    const modeCard = document.getElementById('mode-card');
    if (d.httpsEnabled) {
      modeCard.innerHTML =
        '<p><span class="badge">全协议模式（HTTP 80 + HTTPS 443）</span></p>' +
        '<p><a class="btn" href="/ca.crt">下载局域网根证书 (bilibili-router-boost-ca.crt)</a></p>' +
        '<p><b>说明：</b>手机 / 平板 / 电视官方 B 站 App 走 HTTP 80 <b>无需安装证书</b>；电脑 / 移动浏览器网页版需信任该本地根证书以启用路由器层 HTTPS 多线程加速。</p>';
    } else {
      modeCard.innerHTML =
        '<p><span class="badge">零证书模式（Zero-CA HTTP-only）</span></p>' +
        '<p>当前未生成、也无需安装任何 Local CA 证书，443 端口直连不拦截。手机 / 平板 / 电视官方 B 站 App（HTTP 80）直接透明加速；如需网页版也在路由器层加速，可在 init 脚本中开启 <code>ENABLE_HTTPS="1"</code>。</p>';
    }
    document.getElementById('summary').innerHTML =
      '<div class="stat">版本<b>' + d.version + '</b></div>' +
      '<div class="stat">已加速请求<b>' + d.acceleratedReqs + '</b></div>' +
      '<div class="stat">活跃流<b>' + d.activeStreams + '</b></div>' +
      '<div class="stat">加速传输<b>' + d.deliveredMB + ' MB</b></div>' +
      '<div class="stat">预读块命中<b>' + d.cacheHits + ' / ' + (d.cacheHits + d.cacheMisses) + '</b></div>' +
      '<div class="stat">回退次数<b>' + d.fallbackReqs + '</b></div>';
    document.getElementById('nodes').innerHTML = d.nodes.map(n =>
      '<tr><td><code>' + n.host + '</code></td><td class="' + n.state + '">' + n.state + '</td><td>' + n.mbps.toFixed(1) + '</td><td>' + n.successes + '/' + n.failures + '</td><td>' + n.bytesMB.toFixed(1) + '</td></tr>'
    ).join('');
    document.getElementById('recent').innerHTML = (d.recent || []).map(r =>
      '<tr><td>' + r.time + '</td><td><code>' + r.client + '</code></td><td>' + r.proto + '</td><td>' + r.mode + '</td><td>' + (r.sizeKB >= 1024 ? (r.sizeKB/1024).toFixed(2)+' MB' : r.sizeKB.toFixed(0)+' KB') + '</td><td><b>' + r.mbps.toFixed(1) + ' Mbps</b></td><td><small>' + (r.note || r.host) + '</small></td></tr>'
    ).join('');
  } catch (e) {}
}
refresh();
setInterval(refresh, 2000);
</script>
</body>
</html>`
