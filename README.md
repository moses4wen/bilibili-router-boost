# Bilibili Router Boost

**OpenWrt / Linux 路由器端 B 站透明加速网关** — 让同一局域网下的手机、平板、电视、电脑等多设备共享 B 站视频起播加速与多线程并发下载。

> Inspired by [MrTangLuyao/Bilibili-thread-ripper](https://github.com/MrTangLuyao/Bilibili-thread-ripper).  
> 上游 BTR 是非常优秀的浏览器插件/油猴脚本；本项目将其核心加速思路（PCDN 屏蔽、多节点并发分片、动态测速与对冲重试）搬到了**路由器网关层**，并针对海外网络环境加入了**海外边缘 + 国内镜像混合动态测速池**与 **128 KiB 块级内存预读引擎**，解决浏览器插件无法覆盖移动端/电视端官方 App 与多设备局域网的问题。

---

## 关于 Local CA 证书的特别说明（默认零证书，按需可选）

**你完全不需要为了使用本项目而在设备上安装任何自签证书。**

本项目默认以**零证书模式（Zero-CA HTTP-only）**运行，不生成 CA、不碰 443 端口；同时将 HTTPS + Local CA 能力保留为**显式可选的进阶模式**。区别如下：

| 对比维度 | 模式 A：零证书模式（**默认推荐**） | 模式 B：全协议加速模式（**可选**） |
| --- | --- | --- |
| 启动开关 | `ENABLE_HTTPS="0"`（`-https ""`） | `ENABLE_HTTPS="1"`（`-https :9443`） |
| 是否生成/安装 Local CA | **否**（完全不生成，443 端口原样直连） | **是**（仅在路由器本地生成，仅拦截 B 站媒体域名） |
| **手机 / 平板 / 电视官方 App** | **满血加速**（App 视频流默认走 HTTP 80，免证书直接多线程 + RAM 预读） | **满血加速**（同样免证书走 HTTP 80） |
| **电脑 / 移动浏览器网页版** | 享受全局 **PCDN/P2P 屏蔽**；如需网页版也多线并发，可搭配上游 BTR 浏览器插件 | **零浏览器插件**，网页版也直接在路由器层走多节点并发 + RAM 预读 |
| 适用人群 | 注重零证书部署、主要看 App，或电脑已装 BTR 插件的用户 | 希望网页版也不装插件、局域网全设备统一靠路由器加速的用户 |

**为什么保留可选的 Local CA + HTTPS 模式，而不是彻底删除？**
1. 浏览器网页版（`https://www.bilibili.com`）受浏览器 **HTTPS Mixed Content** 安全策略限制，视频流强制走 **HTTPS 443**；如果希望路由器直接接管网页版的分片并发与内存预读，协议层就需要本地 CA 信任。
2. 移动端官方 App 目前视频流走明文 HTTP 80，但未来不排除改走 HTTPS 443；将 HTTPS 引擎保留为可插拔开关（默认关闭），既保证绝大多数用户的零证书安全体验，也为未来协议变化留好扩展空间。
3. 开启模式 B 时，根证书私钥仅随机生成并保存在你自己的路由器本地（`/etc/bilibili-router-boost/ca.key`，权限 `0600`），且 DNS 仅重写 B 站媒体 CDN 域名（`bilivideo.*` / `upos-*akam`），**绝不触碰银行、登录、主站或其他任何网站的 HTTPS 流量**。

---

## 核心特性

- **默认零证书，多设备零折腾**：OpenWrt / Linux 路由器部署一次，局域网设备自动受益。
- **海外边缘 + 国内镜像混合动态测速（Fast-Start）**：
  - **起播前 2 MB（Block 0–15）**：优先走低延迟的海外边缘节点，若 250 ms 未响应立即对冲国内最快镜像，显著改善热门视频头几秒缓冲卡顿；
  - **稳态与冷门视频**：海外边缘与 9 个国内官方镜像节点动态测速竞争，遇到冷门回源慢或晚高峰限速时自动多线并发拉满带宽，慢节点/403 自动冷却。
- **128 KiB 对齐块缓存 + 6 MB 两阶段后台预读**：
  - 路由器内存中维护 LRU 块缓存（默认 128 MB，按路由器内存可调），顺序播放与进度条回拖直接命中局域网 RAM；
  - 区分 `moov`/`sidx` 轻量探测与正式起播，避免首页悬停预览浪费流量，且起播阶段不受后台深预取抢占连接。
- **80 端口智能分流，零误伤非 B 站流量**：
  - 通过 Linux `SO_ORIGINAL_DST` + 首包嗅探，仅对 `/upgcxcode/*.m4s|mp4|flv` 启用加速；
  - **微信 `mmtls`、WebSocket、APT 及其他所有非 B 站 80 端口流量全部底层原始 TCP 透明拼接（raw TCP splice）**，零 HTTP 解析、零副作用。
- **零外部依赖，单二进制文件**：纯 Go 标准库静态编译（约 6 MB），支持 `arm64` / `amd64` / `armv7` / `mipsle`；OpenWrt `fw4` 防火墙重载自动持久化，自带实时 Web 状态面板（`http://<路由器IP>:9888/`）。

---

## 架构原理

```mermaid
flowchart LR
    Client["局域网多设备\nApp / 浏览器"] -->|"DNS 查询"| DNS["AdGuardHome / dnsmasq\n屏蔽 PCDN/P2P\n(全协议模式再重写媒体域名)"]
    Client -->|"HTTP 80 (App)\n可选 HTTPS 443 (Web)"| NFT["nftables 透明转发\n80 -> :9080 | 可选 443 -> :9443"]
    NFT --> GW["Bilibili Router Boost\n128KB 块缓存 + 6MB 分层预读 + 单飞去重"]
    GW -->|"非 B 站 80 端口流量"| SPLICE["SO_ORIGINAL_DST\nRaw TCP 透明拼接"]
    GW -->|"起播前 2MB 优先 + 动态测速"| EDGE["海外边缘节点"]
    GW -->|"250-450ms 快速对冲 + 多线并发"| CN["国内官方镜像池\n9 个 UPOS 镜像节点"]
```

---

## 支持的平台与系统

| 平台 / 路由系统 | 支持情况 | 部署方式 |
| --- | --- | --- |
| **OpenWrt 22.03+ / ImmortalWrt / iStoreOS**（`fw4` / `nftables`） | **原生一键支持** | [deploy/openwrt/install.sh](deploy/openwrt/install.sh) |
| **老版本 OpenWrt (`fw3`) / Asuswrt-Merlin（梅林） / Linux 旁路由** | **参考脚本支持** | 二进制 + [deploy/linux/iptables-rules.sh](deploy/linux/iptables-rules.sh) + [systemd 服务](deploy/linux/bilibili-router-boost.service) |
| **Docker（爱快容器 / NAS / 软路由容器）** | **支持** | [Dockerfile](Dockerfile)（需 `--network host` 配合宿主转发规则） |
| **OPNsense / pfSense（FreeBSD）等其他系统** | 暂未内置 | 欢迎社区 PR 适配 |

---

## 快速开始（OpenWrt / ImmortalWrt / iStoreOS）

### 模式 A：零证书模式（默认，推荐起步）

1. **SSH 登录路由器一键安装**（支持 OpenWrt 22.03+ / `fw4` nftables）：

```sh
curl -fsSL https://raw.githubusercontent.com/moses4wen/bilibili-router-boost/main/deploy/openwrt/install.sh | sh
```

2. **配置 PCDN/P2P 屏蔽规则（二选一）**：
   - **AdGuardHome**：过滤器 → 自定义过滤规则，粘贴 [deploy/adguardhome-rules-zero-ca.txt](deploy/adguardhome-rules-zero-ca.txt)。
   - **dnsmasq**：
     ```sh
     curl -fsSL https://raw.githubusercontent.com/moses4wen/bilibili-router-boost/main/deploy/dnsmasq-zero-ca.conf \
       -o /etc/dnsmasq.d/99-bilibili-router-boost.conf
     /etc/init.d/dnsmasq restart
     ```

3. **完成！** 无需在任何设备上安装证书，打开 `http://<路由器IP>:9888/` 即可查看实时加速状态。

---

### 模式 B：全协议加速模式（可选，同时在路由器层加速网页版 HTTPS 443）

1. **安装时开启 `ENABLE_HTTPS=1`**（或安装后在 `/etc/init.d/bilibili-router-boost` 把 `ENABLE_HTTPS="0"` 改为 `"1"` 并重启）：

```sh
curl -fsSL https://raw.githubusercontent.com/moses4wen/bilibili-router-boost/main/deploy/openwrt/install.sh | ENABLE_HTTPS=1 sh
```

2. **配置全协议 DNS 规则（二选一）**：
   - **AdGuardHome**：粘贴 [deploy/adguardhome-rules-full-https.txt](deploy/adguardhome-rules-full-https.txt)。
   - **dnsmasq**：
     ```sh
     curl -fsSL https://raw.githubusercontent.com/moses4wen/bilibili-router-boost/main/deploy/dnsmasq-full-https.conf \
       -o /etc/dnsmasq.d/99-bilibili-router-boost.conf
     /etc/init.d/dnsmasq restart
     ```

3. **仅在需要加速网页版的设备上信任本地 CA**（移动端官方 App 仍免证书）：
   - 访问 `http://<路由器IP>:9888/` 下载 `bilibili-router-boost-ca.crt`；
   - **macOS**：双击导入“系统”钥匙串 → 双击证书 → 信任 → 设为 **始终信任**；
   - **Windows**：双击导入“受信任的根证书颁发机构”；
   - **iOS / iPadOS（网页版）**：安装描述文件 → **设置 → 通用 → 关于本机 → 证书信任设置** → 开启完全信任。

> **小内存路由器提示**：默认 `-cache-mb 128` 适合 512 MB 及以上内存设备；如路由器内存较小（如 256 MB），可在 `/etc/init.d/bilibili-router-boost` 将 `CACHE_MB` 改为 `32` 或 `48`。

---

## 常见问题与进阶配置

### 局域网中有自定义非 RFC1918 内网段怎么办？
init 脚本默认已排除全部 RFC1918 内网段与 `100.64.0.0/10`（CGNAT）。如果你的内网还有其他非 RFC1918 网段走明文 80 端口，可在 `/etc/init.d/bilibili-router-boost` 中添加：

```sh
EXTRA_EXCLUDE_CIDRS=", 198.51.100.0/24"
```

然后执行 `/etc/init.d/bilibili-router-boost restart`。

### Docker 运行（适用于支持容器的路由 / Linux 旁路由）

```sh
docker build -t bilibili-router-boost .
docker run -d --name bilibili-router-boost \
  --network host --restart unless-stopped \
  -v /etc/bilibili-router-boost:/etc/bilibili-router-boost \
  bilibili-router-boost
```

> 默认零证书模式（`-https ""`）；如需开启全协议模式，在命令末尾传入 `-http :9080 -https :9443 -admin :9888`，并在宿主机/旁路由配置对应的 `nftables` 或 [deploy/linux/iptables-rules.sh](deploy/linux/iptables-rules.sh) 透明转发规则。

### 老版本 OpenWrt (`iptables`) / 梅林 / Linux 旁路由

本程序的 80 端口 `SO_ORIGINAL_DST` 智能分流同时兼容 `nftables` 与 `iptables REDIRECT`：

1. 从 [Releases](https://github.com/moses4wen/bilibili-router-boost/releases) 下载对应架构二进制放到 `/usr/local/bin/bilibili-router-boost`；
2. 通用 Linux 可参考 [deploy/linux/bilibili-router-boost.service](deploy/linux/bilibili-router-boost.service) 配置自启动；
3. 按需参考 [deploy/linux/iptables-rules.sh](deploy/linux/iptables-rules.sh) 加载转发规则（梅林常见 LAN 网桥为 `LAN_IF=br0`）。

### 手动编译

```sh
go test -v ./...
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags="-s -w" -o bilibili-router-boost-linux-arm64 .
```

### 卸载

```sh
/etc/bilibili-router-boost/uninstall.sh
```

---

## 致谢与协议

- 感谢 [MrTangLuyao/Bilibili-thread-ripper](https://github.com/MrTangLuyao/Bilibili-thread-ripper) 项目提供的国内镜像节点列表、PCDN/P2P 屏蔽思路以及起播分层调度启发。
- 本项目基于 [MIT License](LICENSE) 开源。
