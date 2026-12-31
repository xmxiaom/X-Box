package main

// 在线音乐板块（v1.3.144）：让飞牛音乐播放器同时接入本地曲库与在线音乐。
//
// 思路借鉴开源项目 javycoder/fnos_music_ext（MIT）：飞牛音乐（trim.music）的
// Web/App 都经 nginx 的 unix socket /var/run/trim_music.socket 访问后端。
// 在不改 nginx、不改官方二进制、不写官方数据库的前提下，把该 socket 安全地
// 让位给本进程：
//
//   飞牛音乐 Web/App → 官方 nginx → /var/run/trim_music.socket（本进程代理）
//                                       ├─ 本地业务 / 未扩展接口 → 原 socket（已改名为 trim_music_upstream.socket）
//                                       ├─ 搜索：官方结果 + 追加在线曲目（guid 前缀 online:）
//                                       ├─ 播放：在线曲目 → 代理真实音频流（支持 Range 拖动）
//                                       └─ 歌词 / 元数据 / 封面：在线曲目按需适配
//
// 可逆：关闭板块时停止监听、把原 socket 改名回原位，飞牛音乐立刻恢复直连。
// 本进程以 root 运行（manifest run-as=root），具备 /var/run 下改名与监听权限。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// X-Box 在线音乐运行时常量
const (
	omDefaultTarget   = "/var/run/trim_music.socket"
	omDefaultUpstream = "/var/run/trim_music_upstream.socket"
	omConfigFile      = "online-music.json"
	omTracksFile      = "online-tracks.json"
	omMaxTracks       = 600
	omMaxLyrics       = 200
	omDefaultLimit    = 30
	omDefaultTimeout  = 8 // 等待在线搜索结果的最长秒数（Mitu 需逐首解析直链，留足 8s）
)

// omConfig 在线音乐配置（落盘到 ${XBOX_DATA}/online-music.json）
type omConfig struct {
	Enabled       bool            `json:"enabled"`       // 是否在启动时自动接管
	Sources       map[string]bool `json:"sources"`       // 各在线源开关（mitu/kuwo/netease/audius/jamendo）
	OnlineLimit   int             `json:"onlineLimit"`   // 单次搜索最多追加多少条在线结果
	ShowSourceTag bool            `json:"showSourceTag"` // 是否在标题前加来源标记（如 [Mitu]）
	TimeoutS      int             `json:"timeoutS"`      // 等待在线结果的最长秒数
	CacheEnabled  bool            `json:"cacheEnabled"`  // 在飞牛音乐里播放过的在线歌曲自动缓存到缓存目录（v1.3.148）
	CacheDir      string          `json:"cacheDir"`      // 音乐缓存目录（绝对路径）
}

// omStats 运行统计（前端状态卡片展示）
type omStats struct {
	Search  int64 `json:"search"`  // 合并过的在线搜索次数
	Merged  int64 `json:"merged"`  // 追加到官方结果的在线曲目总数
	Stream  int64 `json:"stream"`  // 在线音频流请求数
	Lyric   int64 `json:"lyric"`   // 在线歌词请求数
	UpBytes int64 `json:"upBytes"` // 在线音频代理总字节
}

// omTrack 一条在线曲目（注册表保存，guid = online:<source>:<id>）
type omTrack struct {
	GUID    string    `json:"guid"`
	Source  string    `json:"source"` // mitu / kuwo / netease / audius / jamendo
	ID      string    `json:"id"`     // 源内标识（mitu rid / kuwo MUSIC_xxx / netease songid / audius uuid / jamendo id）
	Name    string    `json:"name"`
	Artist  string    `json:"artist"`
	Album   string    `json:"album,omitempty"`
	DurMS   int       `json:"durMs,omitempty"`
	Quality int       `json:"quality,omitempty"`
	URL     string    `json:"url,omitempty"` // 已解析的直链（可失效，播放时自动刷新）
	At      time.Time `json:"at"`
}

// onlineMusic 在线音乐管理器（全局单例）
type onlineMusic struct {
	mu       sync.Mutex
	dataDir  string
	target   string // 官方音乐 socket 原路径
	upstream string // 让位后的上游 socket 路径

	cfg     omConfig
	running bool
	ln      net.Listener
	srv     *http.Server
	srvDone chan struct{}
	errMsg  string
	startAt time.Time
	stats   omStats

	tracks     map[string]*omTrack
	trackOrder []string // 插入顺序，超出上限时淘汰最旧
	lyrics     map[string]string

	upstreamCli *http.Client // 代理透传客户端（Dial 到 upstream unix socket）

	// searchHook 测试注入：替换真实多源在线搜索（生产恒为 nil）
	searchHook func(ctx context.Context, kw string) []*omTrack
}

var om = &onlineMusic{
	tracks: map[string]*omTrack{},
	lyrics: map[string]string{},
}

// omInit 初始化在线音乐子系统：加载配置与曲目注册表；若配置为开启则后台接管。
// 由 main 在启动阶段调用（dataDir = XBOX_DATA）。
func omInit(dataDir string) {
	om.mu.Lock()
	om.dataDir = dataDir
	om.target = strings.TrimSpace(os.Getenv("XBOX_ONLINE_TARGET_SOCKET"))
	if om.target == "" {
		om.target = omDefaultTarget
	}
	om.upstream = strings.TrimSpace(os.Getenv("XBOX_ONLINE_UPSTREAM_SOCKET"))
	if om.upstream == "" {
		om.upstream = omDefaultUpstream
	}
	om.cfg = omDefaultConfig()
	om.mu.Unlock()

	om.loadConfig()
	om.loadTracks()

	enabled := false
	om.mu.Lock()
	enabled = om.cfg.Enabled
	om.mu.Unlock()
	// 后台接管并带重试：开机时飞牛音乐可能比 X-Box 晚启动
	go func() {
		defer func() { _ = recover() }()
		if enabled {
			om.startWithRetry(12, 10*time.Second)
		}
		om.watchdog()
	}()
}

// omDefaultConfig 默认配置：启用实测可用的源，显示来源标记，单次 30 条、等待 6 秒
func omDefaultConfig() omConfig {
	return omConfig{
		Enabled:       false,
		Sources:       map[string]bool{"mitu": true, "kuwo": true, "netease": true, "audius": true, "jamendo": true},
		OnlineLimit:   omDefaultLimit,
		ShowSourceTag: true,
		TimeoutS:      omDefaultTimeout,
	}
}

// configPath 配置路径
func (o *onlineMusic) configPath() string { return filepath.Join(o.dataDir, omConfigFile) }
func (o *onlineMusic) tracksPath() string { return filepath.Join(o.dataDir, omTracksFile) }

// loadConfig 读取配置（缺失字段用默认值补齐）
func (o *onlineMusic) loadConfig() {
	b, err := os.ReadFile(o.configPath())
	if err == nil {
		var c omConfig
		if json.Unmarshal(b, &c) == nil {
			o.mu.Lock()
			o.cfg = omNormalizeConfig(c)
			o.mu.Unlock()
		}
	}
}

// omNormalizeConfig 归一化配置：缺省源补齐、数值裁剪到合法范围
func omNormalizeConfig(c omConfig) omConfig {
	def := omDefaultConfig()
	if c.Sources == nil {
		c.Sources = def.Sources
	} else {
		for _, k := range omSourceNames() {
			if _, ok := c.Sources[k]; !ok {
				c.Sources[k] = def.Sources[k]
			}
		}
	}
	if c.OnlineLimit <= 0 || c.OnlineLimit > 100 {
		c.OnlineLimit = omDefaultLimit
	}
	if c.TimeoutS <= 0 || c.TimeoutS > 20 {
		c.TimeoutS = omDefaultTimeout
	}
	c.CacheDir = strings.TrimSpace(c.CacheDir)
	return c
}

// saveConfigLocked 保存配置（调用方持锁）
func (o *onlineMusic) saveConfigLocked() {
	if o.dataDir == "" {
		return
	}
	b, err := json.MarshalIndent(o.cfg, "", "  ")
	if err != nil {
		return
	}
	tmp := o.configPath() + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		_ = os.Rename(tmp, o.configPath())
	}
}

// loadTracks 读取持久化的在线曲目与歌词缓存（重启后仍可继续播放已搜索过的在线曲目）
func (o *onlineMusic) loadTracks() {
	b, err := os.ReadFile(o.tracksPath())
	if err != nil {
		return
	}
	var doc struct {
		Tracks []*omTrack        `json:"tracks"`
		Lyrics map[string]string `json:"lyrics"`
	}
	if json.Unmarshal(b, &doc) != nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, t := range doc.Tracks {
		if t == nil || strings.TrimSpace(t.GUID) == "" {
			continue
		}
		o.tracks[t.GUID] = t
		o.trackOrder = append(o.trackOrder, t.GUID)
	}
	if doc.Lyrics != nil {
		o.lyrics = doc.Lyrics
	}
	o.trimTracksLocked()
}

// saveTracks 写盘在线曲目与歌词缓存（原子替换）
func (o *onlineMusic) saveTracks() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.saveTracksLocked()
}

func (o *onlineMusic) saveTracksLocked() {
	if o.dataDir == "" {
		return
	}
	tracks := make([]*omTrack, 0, len(o.trackOrder))
	for _, g := range o.trackOrder {
		if t := o.tracks[g]; t != nil {
			tracks = append(tracks, t)
		}
	}
	doc := map[string]any{"tracks": tracks, "lyrics": o.lyrics}
	b, err := json.Marshal(doc)
	if err != nil {
		return
	}
	tmp := o.tracksPath() + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		_ = os.Rename(tmp, o.tracksPath())
	}
}

// trimTracksLocked 控制注册表规模（淘汰最旧条目与歌词）
func (o *onlineMusic) trimTracksLocked() {
	for len(o.trackOrder) > omMaxTracks {
		g := o.trackOrder[0]
		o.trackOrder = o.trackOrder[1:]
		delete(o.tracks, g)
		delete(o.lyrics, g)
	}
	if len(o.lyrics) > omMaxLyrics {
		keys := make([]string, 0, len(o.lyrics))
		for k := range o.lyrics {
			keys = append(keys, k)
		}
		for i := 0; i < len(keys)-omMaxLyrics; i++ {
			delete(o.lyrics, keys[i])
		}
	}
}

// putTrack 登记在线曲目（同 guid 覆盖更新）
func (o *onlineMusic) putTrack(t *omTrack) {
	if t == nil || t.GUID == "" {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, exists := o.tracks[t.GUID]; !exists {
		o.trackOrder = append(o.trackOrder, t.GUID)
	}
	t.At = time.Now()
	o.tracks[t.GUID] = t
	o.trimTracksLocked()
}

// getTrack 按 guid 查注册表
func (o *onlineMusic) getTrack(guid string) *omTrack {
	o.mu.Lock()
	defer o.mu.Unlock()
	t := o.tracks[guid]
	if t == nil {
		return nil
	}
	cp := *t
	return &cp
}

// updateTrackURL 刷新曲目直链
func (o *onlineMusic) updateTrackURL(guid, u string) {
	o.mu.Lock()
	if t := o.tracks[guid]; t != nil {
		t.URL = u
		t.At = time.Now()
	}
	o.mu.Unlock()
}

// sourceEnabled 该在线源是否启用
func (o *onlineMusic) sourceEnabled(src string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.cfg.Sources[src]
}

// snapshotConfig 复制当前配置
func (o *onlineMusic) snapshotConfig() omConfig {
	o.mu.Lock()
	defer o.mu.Unlock()
	c := o.cfg
	c.Sources = map[string]bool{}
	for k, v := range o.cfg.Sources {
		c.Sources[k] = v
	}
	return c
}

// ---------- socket 接管 / 恢复 ----------

// omIsSocket path 是否为 socket 文件
func omIsSocket(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode()&os.ModeSocket != 0
}

// omDialProbe 尝试连接 unix socket 并发送一个极简 HTTP 请求，判断是否有进程在监听
func omDialProbe(path string, timeout time.Duration) bool {
	conn, err := net.DialTimeout("unix", path, timeout)
	if err != nil {
		return false
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))
	_, err = io.WriteString(conn, "GET /_xbox/online/healthz HTTP/1.0\r\nHost: localhost\r\n\r\n")
	if err != nil {
		return false
	}
	buf := make([]byte, 64)
	n, _ := conn.Read(buf)
	return n > 0 && strings.Contains(string(buf[:n]), "HTTP/")
}

// startWithRetry 启动接管，失败按间隔重试（最多 tries 次）
func (o *onlineMusic) startWithRetry(tries int, gap time.Duration) {
	for i := 0; i < tries; i++ {
		if err := o.enable(); err == nil {
			return
		} else {
			o.mu.Lock()
			o.errMsg = err.Error()
			o.mu.Unlock()
			log.Printf("在线音乐：接管飞牛音乐失败（第 %d 次）：%v", i+1, err)
		}
		// 仅在配置仍启用时继续重试
		o.mu.Lock()
		still := o.cfg.Enabled
		o.mu.Unlock()
		if !still {
			return
		}
		time.Sleep(gap)
	}
}

// enable 接管飞牛音乐 socket：把原 socket 让位给上游，本进程在原路径监听代理。
// 已接管时直接返回 nil（幂等）。
func (o *onlineMusic) enable() error {
	o.mu.Lock()
	if o.running {
		o.mu.Unlock()
		return nil
	}
	target, upstream := o.target, o.upstream
	o.mu.Unlock()

	// 1) 官方 socket 必须存在（且可能是我们上次异常退出残留的）
	targetExists := omIsSocket(target)
	upExists := omIsSocket(upstream)
	movedByUs := false
	if !targetExists && !upExists {
		return fmt.Errorf("未检测到飞牛音乐运行套接字（%s），请先安装并启动「飞牛音乐」", target)
	}
	if targetExists {
		// 目标路径有 socket：判断是否已有别的进程在服务（避免抢占正在运行的官方音乐或其它代理）
		if omDialProbe(target, 800*time.Millisecond) {
			if !upExists {
				// 官方音乐正在监听 → 让位：原 socket 改名到 upstream
				if err := os.Rename(target, upstream); err != nil {
					return fmt.Errorf("让位飞牛音乐 socket 失败：%v", err)
				}
				movedByUs = true
			} else {
				// upstream 已存在且 target 有进程：可能是其它扩展代理或上次残留的冲突
				// 若 target 响应是我们自己的健康检查则视为已接管（多实例保护）
				return fmt.Errorf("检测到 %s 已被其它代理占用，请先停止它（或重启飞牛音乐）后再试", target)
			}
		} else {
			// target 是无进程监听的残留 socket
			if upExists {
				// 上次异常退出残留：直接移除后接管
				_ = os.Remove(target)
			} else {
				// 官方音乐未监听（可能已停止）但 socket 文件残留：改名到 upstream 后接管，
				// 若上游不可用会在下方健康检查回滚
				if err := os.Rename(target, upstream); err != nil {
					return fmt.Errorf("让位飞牛音乐 socket 失败：%v", err)
				}
				movedByUs = true
			}
		}
	} else {
		// target 不存在但 upstream 存在：上次接管后 target 被外部清理，重建监听即可
		if !omDialProbe(upstream, 800*time.Millisecond) {
			return fmt.Errorf("上游 socket %s 不可用，无法接管", upstream)
		}
	}

	// 2) 建立上游客户端与监听
	cli := omUnixClient(upstream)
	ln, err := net.Listen("unix", target)
	if err != nil {
		// 回滚刚做的改名
		if movedByUs {
			_ = os.Remove(target)
			_ = os.Rename(upstream, target)
		}
		return fmt.Errorf("监听 %s 失败：%v", target, err)
	}
	// nginx 以其它用户访问该 socket，需要放宽权限
	_ = os.Chmod(target, 0o666)

	o.mu.Lock()
	o.upstreamCli = cli
	o.ln = ln
	o.srv = &http.Server{Handler: o}
	o.srvDone = make(chan struct{})
	o.running = true
	o.errMsg = ""
	o.startAt = time.Now()
	srv, done := o.srv, o.srvDone
	o.mu.Unlock()

	go func() {
		defer close(done)
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed && !strings.Contains(err.Error(), "use of closed") {
			log.Printf("在线音乐代理退出：%v", err)
			o.mu.Lock()
			o.running = false
			o.errMsg = "代理监听异常退出：" + err.Error()
			o.mu.Unlock()
		}
	}()

	// 3) 上游健康检查：透传一个轻量请求验证上游可达；失败则回滚
	if err := omUpstreamHealth(cli); err != nil {
		o.stopListenerLocked()
		if movedByUs {
			_ = os.Remove(target)
			_ = os.Rename(upstream, target)
		}
		return fmt.Errorf("飞牛音乐上游健康检查失败：%v", err)
	}
	log.Printf("在线音乐：已接管飞牛音乐 socket（%s → %s）", target, upstream)
	return nil
}

// omUnixClient 构造经 unix socket 访问上游的 HTTP 客户端
func omUnixClient(sock string) *http.Client {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			d := &net.Dialer{Timeout: 5 * time.Second}
			return d.DialContext(ctx, "unix", sock)
		},
		DisableCompression: true, // 透传原始编码，避免二次解压/压缩不一致
		ForceAttemptHTTP2:  false,
		MaxIdleConns:       64,
		IdleConnTimeout:    60 * time.Second,
	}
	return &http.Client{Transport: tr}
}

// omUpstreamHealth 检查上游是否可达（请求官方健康路径，任何 HTTP 响应均视为可达）
func omUpstreamHealth(cli *http.Client) error {
	req, err := http.NewRequest("GET", "http://localhost/music/api/v1/search/track?keyword=", nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "XBox-OnlineMusic/1.0")
	resp, err := cli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

// stopListenerLocked 关闭监听与服务（调用方不能持锁，内部加锁读取）
func (o *onlineMusic) stopListenerLocked() {
	o.mu.Lock()
	ln, srv, done := o.ln, o.srv, o.srvDone
	o.ln, o.srv, o.srvDone = nil, nil, nil
	o.mu.Unlock()
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = srv.Shutdown(ctx)
		cancel()
	}
	if ln != nil {
		_ = ln.Close()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
}

// disable 停止代理并恢复官方音乐 socket（幂等）
func (o *onlineMusic) disable() error {
	o.mu.Lock()
	running := o.running
	target, upstream := o.target, o.upstream
	o.mu.Unlock()
	if running {
		o.stopListenerLocked()
	}
	o.mu.Lock()
	o.running = false
	o.mu.Unlock()
	// 恢复：移除我们的监听文件，把 upstream 改名回 target
	if omIsSocket(target) && omDialProbe(target, 500*time.Millisecond) {
		// 仍有进程在 target 上（可能是重新启动后的官方音乐），不能删除
		if omIsSocket(upstream) {
			return fmt.Errorf("%s 已被其它进程占用，未恢复上游（请重启飞牛音乐后再试）", target)
		}
		return nil
	}
	if omIsSocket(target) {
		_ = os.Remove(target)
	}
	if omIsSocket(upstream) {
		if err := os.Rename(upstream, target); err != nil {
			return fmt.Errorf("恢复飞牛音乐 socket 失败：%v", err)
		}
	}
	log.Printf("在线音乐：已停止代理并恢复飞牛音乐 socket")
	return nil
}

// watchdog 守护：配置为开启但代理未运行时自动重试接管；已运行时若官方重建了 socket
// （例如飞牛音乐重启后在原路径重新 bind 导致我们的文件被替换）也自动重新接管。
func (o *onlineMusic) watchdog() {
	t := time.NewTicker(12 * time.Second)
	defer t.Stop()
	for range t.C {
		o.watchOnce()
	}
}

func (o *onlineMusic) watchOnce() {
	o.mu.Lock()
	enabled := o.cfg.Enabled
	running := o.running
	target := o.target
	o.mu.Unlock()
	if !enabled {
		return
	}
	if !running {
		_ = o.enable()
		return
	}
	// 已运行：用健康标记确认 target 上仍是我们自己的代理。
	// 覆盖两种异常：① 我们的监听文件被删；② 飞牛音乐重启后在原路径重新 bind 了新 socket。
	if !omIsSocket(target) || !omSelfHealth(target) {
		go o.retakeover()
	}
}

// retakeover 重新接管被外部替换/丢失的 socket：
// 关闭旧监听 → 旧的失效上游文件清理 → 把当前 target（可能是官方新 socket）改名为上游 → 重新 bind。
func (o *onlineMusic) retakeover() {
	o.stopListenerLocked()
	o.mu.Lock()
	o.running = false
	o.mu.Unlock()
	target, upstream := o.target, o.upstream
	// 旧上游若已无进程监听（原官方音乐进程已退出），移除它，为新的官方 socket 让位
	if omIsSocket(upstream) && !omDialProbe(upstream, 500*time.Millisecond) {
		_ = os.Remove(upstream)
	}
	if omIsSocket(target) && omDialProbe(target, 500*time.Millisecond) && !omIsSocket(upstream) {
		_ = os.Rename(target, upstream)
	}
	if err := o.enable(); err != nil {
		o.mu.Lock()
		o.errMsg = err.Error()
		o.mu.Unlock()
		log.Printf("在线音乐：自动重新接管失败：%v", err)
	}
}

// omSelfHealth 判断 target 上的服务是否为 X-Box 在线音乐代理
func omSelfHealth(path string) bool {
	cli := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			d := &net.Dialer{Timeout: 600 * time.Millisecond}
			return d.DialContext(ctx, "unix", path)
		},
	}, Timeout: 1200 * time.Millisecond}
	resp, err := cli.Get("http://localhost/_xbox/online/healthz")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
	return resp.StatusCode == 200 && strings.Contains(string(b), "xbox-online-music")
}

// onlineMusicShutdown 进程退出时恢复官方 socket（由退出钩子调用）
func onlineMusicShutdown() {
	defer func() { _ = recover() }()
	om.mu.Lock()
	running := om.running
	o := om
	o.mu.Unlock()
	if !running {
		return
	}
	_ = o.disable()
}

// ---------- X-Box 面板 API ----------

// omStatusView 供前端渲染的状态快照
func (o *onlineMusic) statusView() map[string]any {
	o.mu.Lock()
	defer o.mu.Unlock()
	cfg := o.cfg
	srcs := map[string]bool{}
	for k, v := range cfg.Sources {
		srcs[k] = v
	}
	targetOK := omIsSocket(o.target)
	upOK := omIsSocket(o.upstream)
	role := "未接管"
	if o.running {
		role = "已接管飞牛音乐"
	} else if targetOK && !upOK {
		role = "未接管（官方直连）"
	} else if upOK && !o.running {
		role = "需重新接管"
	}
	cacheCount, cacheBytes := omCountCacheDir(cfg.CacheDir)
	return map[string]any{
		"running":    o.running,
		"enabled":    cfg.Enabled,
		"role":       role,
		"error":      o.errMsg,
		"target":     o.target,
		"upstream":   o.upstream,
		"targetOk":   targetOK,
		"upstreamOk": upOK,
		"startedAt":  o.startAt,
		"config":     cfg,
		"sources":    srcs,
		"stats":      o.stats,
		"tracks":     len(o.tracks),
		"lyrics":     len(o.lyrics),
		"cacheCount": cacheCount,
		"cacheBytes": cacheBytes,
	}
}

// handleOnlineStatus GET /api/online/status
func (s *Server) handleOnlineStatus(w http.ResponseWriter, r *http.Request) {
	ok(w, om.statusView())
}

// handleOnlineConfig POST /api/online/config
// body: {sources:{...}, onlineLimit, showSourceTag, timeoutS}
func (s *Server) handleOnlineConfig(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		fail(w, 400, "读取请求失败")
		return
	}
	om.mu.Lock()
	prev := om.cfg
	cfg := om.cfg
	var in struct {
		Sources       map[string]bool `json:"sources"`
		OnlineLimit   *int            `json:"onlineLimit"`
		ShowSourceTag *bool           `json:"showSourceTag"`
		TimeoutS      *int            `json:"timeoutS"`
		CacheEnabled  *bool           `json:"cacheEnabled"`
		CacheDir      *string         `json:"cacheDir"`
	}
	if json.Unmarshal(body, &in) != nil {
		om.mu.Unlock()
		fail(w, 400, "参数格式错误")
		return
	}
	if in.Sources != nil {
		ns := map[string]bool{}
		for _, k := range omSourceNames() {
			ns[k] = in.Sources[k]
		}
		cfg.Sources = ns
	}
	if in.OnlineLimit != nil {
		cfg.OnlineLimit = *in.OnlineLimit
	}
	if in.ShowSourceTag != nil {
		cfg.ShowSourceTag = *in.ShowSourceTag
	}
	if in.TimeoutS != nil {
		cfg.TimeoutS = *in.TimeoutS
	}
	if in.CacheEnabled != nil {
		cfg.CacheEnabled = *in.CacheEnabled
	}
	if in.CacheDir != nil {
		cfg.CacheDir = strings.TrimSpace(*in.CacheDir)
	}
	cfg = omNormalizeConfig(cfg)
	// 音乐缓存目录校验：必须绝对路径，自动建目录；启用缓存时目录不能为空
	if cfg.CacheDir != "" {
		if !filepath.IsAbs(cfg.CacheDir) {
			om.mu.Unlock()
			fail(w, 400, "缓存目录需为绝对路径（例如 /vol1/1000/music/cache）")
			return
		}
		if err := os.MkdirAll(cfg.CacheDir, 0o755); err != nil {
			om.mu.Unlock()
			fail(w, 400, "无法创建缓存目录："+err.Error())
			return
		}
	}
	if cfg.CacheEnabled && cfg.CacheDir == "" {
		om.mu.Unlock()
		fail(w, 400, "启用播放缓存前请先选择缓存目录")
		return
	}
	cfg.Enabled = prev.Enabled // 开关只由 enable/disable 控制
	om.cfg = cfg
	om.saveConfigLocked()
	om.mu.Unlock()
	ok(w, om.statusView())
}

// handleOnlineEnable POST /api/online/enable
func (s *Server) handleOnlineEnable(w http.ResponseWriter, r *http.Request) {
	om.mu.Lock()
	om.cfg.Enabled = true
	om.saveConfigLocked()
	om.mu.Unlock()
	if err := om.enable(); err != nil {
		om.mu.Lock()
		om.errMsg = err.Error()
		om.mu.Unlock()
		fail(w, 500, err.Error())
		return
	}
	ok(w, om.statusView())
}

// handleOnlineDisable POST /api/online/disable
func (s *Server) handleOnlineDisable(w http.ResponseWriter, r *http.Request) {
	om.mu.Lock()
	om.cfg.Enabled = false
	om.saveConfigLocked()
	om.mu.Unlock()
	if err := om.disable(); err != nil {
		fail(w, 500, err.Error())
		return
	}
	ok(w, om.statusView())
}
