package main

// 在线视频板块（v1.3.146）：飞牛影视（trim.media）可逆在线扩展
//
// 思路借鉴开源项目 yujian0815/fnmedia-ext（MIT）：飞牛影视 Web/App/iOS/TV 都经
// nginx 的 unix socket /var/run/trim_media.sock 访问后端。在不改 nginx、不改官方
// 二进制、不写官方数据库的前提下，把该 socket 让位给本进程：
//
//   飞牛影视客户端 → nginx → /var/run/trim_media.sock（X-Box 代理）
//                              ├─ 未拦截接口（本地媒体库/收藏/播放记录等）→ trim_media_upstream.sock
//                              ├─ /v/api/v1/search/list    官方本地结果 + 在线影视结果（在线在前，本地媒体库往后排）
//                              ├─ /v/api/v1/item|season|episode|stream|play 在线条目 → 本地合成协议结构
//                              └─ /v/media/online/...      HLS 播放列表改写与分片/直链代理
//
// 可逆：停止板块即关闭监听并把原 socket 改名回原位，飞牛影视立刻恢复本地库原样；
// 关闭或卸载 X-Box 时退出钩子也会自动恢复。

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
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	ovDefaultTarget   = "/var/run/trim_media.sock"
	ovDefaultUpstream = "/var/run/trim_media_upstream.sock"
	ovConfigFile      = "online-video.json"
	ovTitlesFile      = "online-video-titles.json"
	ovMaxTitles       = 3000
	ovDefaultLimit    = 12
	ovDefaultTimeout  = 6
)

// ovSource 一个苹果 CMS 资源站
type ovSource struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	API      string `json:"api"`
	Enabled  bool   `json:"enabled"`
	Builtin  bool   `json:"builtin,omitempty"`
	Priority int    `json:"priority,omitempty"` // 源质量权重（越大越优先，仅供展示/排序参考）
}

// ovConfig 在线视频配置（${XBOX_DATA}/online-video.json）
type ovConfig struct {
	Enabled            bool       `json:"enabled"`            // 启动时自动接管
	OnlineFirst        bool       `json:"onlineFirst"`        // 搜索结果里在线排在本地前面（默认开）
	LibraryEnabled     bool       `json:"libraryEnabled"`     // 在飞牛影视媒体库里增加「📡在线影视」分类库（默认开）
	HugeLibraryEnabled bool       `json:"hugeLibraryEnabled"` // 额外增加海量四库：海量电影/剧集/动漫/综艺（默认开）
	LibraryFirst       bool       `json:"libraryFirst"`       // 虚拟库排最前（本地媒体库往后排，默认开）
	MaxPerKeyword      int        `json:"maxPerKeyword"`      // 每个关键词最多注入多少条在线结果
	TimeoutS           int        `json:"timeoutS"`           // 等待资源站搜索的最长秒数
	FilterJunk         bool       `json:"filterJunk"`         // 过滤预告/解说/花絮等噪音
	AdFilter           bool       `json:"adFilter"`           // 播放清单去广告（过滤 m3u8 插播广告分片，默认开）
	SourcesRev         int        `json:"sourcesRev,omitempty"`
	Sources            []ovSource `json:"sources"`
}

// ovStats 运行统计
type ovStats struct {
	Search  int64 `json:"search"`  // 合并过的搜索次数
	Merged  int64 `json:"merged"`  // 注入的在线卡片总数
	Detail  int64 `json:"detail"`  // 在线详情/季集请求数
	Stream  int64 `json:"stream"`  // 播放地址请求数
	Proxy   int64 `json:"proxy"`   // HLS/分片/直链代理请求数
	ProxyMB int64 `json:"proxyMB"` // 代理音视频字节（MB）
}

// onlineVideo 在线视频管理器
type onlineVideo struct {
	mu       sync.Mutex
	dataDir  string
	target   string
	upstream string

	cfg     ovConfig
	running bool
	ln      net.Listener
	srv     *http.Server
	srvDone chan struct{}
	errMsg  string
	startAt time.Time
	stats   ovStats

	titles     map[string]*ovTitle // key = sourceId|vodId
	titleOrder []string

	upstreamCli *http.Client
	errLog      []string // 最近播放/解析错误（最多 8 条，供面板诊断）

	// 成品清单缓存（v1.3.155）：按 mg 缓存已过滤/改写/带解密参数的 main.m3u8，
	// 配合 play/info、play/play、stream 的后台预热，缩短手机端首字节等待。
	plMu    sync.Mutex
	plCache map[string]ovPLCacheEntry
	plFly   map[string]chan struct{}

	// 测试注入点
	searchHook func(ctx context.Context, q string) []*ovTitle
	libHook    func(ctx context.Context, catKey string) ([]*ovTitle, int)
}

var ov = &onlineVideo{titles: map[string]*ovTitle{}}

// ovInit 初始化在线视频子系统（main 启动时调用）
func ovInit(dataDir string) {
	ov.mu.Lock()
	ov.dataDir = dataDir
	ov.target = strings.TrimSpace(os.Getenv("XBOX_ONLINE_VIDEO_TARGET_SOCKET"))
	if ov.target == "" {
		ov.target = ovDefaultTarget
	}
	ov.upstream = strings.TrimSpace(os.Getenv("XBOX_ONLINE_VIDEO_UPSTREAM_SOCKET"))
	if ov.upstream == "" {
		ov.upstream = ovDefaultUpstream
	}
	ov.cfg = ovDefaultConfig()
	ov.mu.Unlock()

	ov.loadConfig()
	ov.loadTitles()

	ov.mu.Lock()
	enabled := ov.cfg.Enabled
	ov.mu.Unlock()
	go func() {
		defer func() { _ = recover() }()
		if enabled {
			ov.startWithRetry(12, 10*time.Second)
		}
		ov.watchdog()
	}()
}

// ovSourcesRev 内置资源站清单版本：升级清单/接口镜像时递增。
// loadConfig 发现旧版本配置时把内置源迁移到新清单（修复失效域名、补充可用源），
// 用户自行添加的自定义源原样保留。
const ovSourcesRev = 2

// ovDefaultSources 内置资源站（2027-01 实测可用的苹果 CMS 公共接口；可停用/删除/自定义）。
// 参考 fnmedia-ext-turbo 的实测清单：旧域名(bfzyapi/cj.lziapi/cj.ffzyapi…)已被墙/失效，
// 改用同源镜像 lzizy2 / api.ffzyapi / bfzy5 / dyttzy / hongniuzy3，并补充 bdzy / 1080 / uku。
// 顺序即搜索/合并的优先级（越靠前越优先）。
func ovDefaultSources() []ovSource {
	return []ovSource{
		{ID: "liangzi", Name: "量子资源", API: "https://lzizy2.com/api.php/provide/vod/", Enabled: true, Builtin: true, Priority: 95},
		{ID: "360zy", Name: "360资源", API: "https://360zy.com/api.php/provide/vod/at/json", Enabled: true, Builtin: true, Priority: 90},
		{ID: "feifan", Name: "非凡资源", API: "https://api.ffzyapi.com/api.php/provide/vod/", Enabled: true, Builtin: true, Priority: 85},
		{ID: "hongniu", Name: "红牛资源", API: "https://hongniuzy3.com/api.php/provide/vod/", Enabled: true, Builtin: true, Priority: 80},
		{ID: "dytt", Name: "电影天堂", API: "https://dyttzy.tv/api.php/provide/vod/", Enabled: true, Builtin: true, Priority: 75},
		{ID: "jisu", Name: "极速资源", API: "https://jszyapi.com/api.php/provide/vod/", Enabled: true, Builtin: true, Priority: 70},
		{ID: "bdzy", Name: "百度资源", API: "https://api.apibdzy.com/api.php/provide/vod/", Enabled: true, Builtin: true, Priority: 65},
		{ID: "1080", Name: "1080资源", API: "https://api.1080zyku.com/inc/apijson.php", Enabled: true, Builtin: true, Priority: 60},
		{ID: "uku", Name: "优酷资源", API: "https://api.ukuapi.com/api.php/provide/vod/", Enabled: true, Builtin: true, Priority: 55},
		// 以下镜像在部分宽带下偶发超时，默认不启用（可在面板启用后测试）
		{ID: "modu", Name: "魔都资源", API: "https://mdzyapi.com/api.php/provide/vod/", Enabled: false, Builtin: true, Priority: 50},
		{ID: "baofeng", Name: "暴风资源", API: "https://bfzy5.tv/api.php/provide/vod/", Enabled: false, Builtin: true, Priority: 45},
	}
}

// ovOldBuiltinAPIs 旧版内置源地址（迁移时用于识别“用户没改过的旧内置源”）
var ovOldBuiltinAPIs = map[string]string{
	"baofeng": "https://bfzyapi.com/api.php/provide/vod/",
	"360zy":   "https://360zy.com/api.php/provide/vod/at/json",
	"hongniu": "https://www.hongniuzy2.com/api.php/provide/vod/at/json",
	"jisu":    "https://jszyapi.com/api.php/provide/vod/",
	"liangzi": "https://cj.lziapi.com/api.php/provide/vod/",
	"feifan":  "https://cj.ffzyapi.com/api.php/provide/vod/",
}

// ovMigrateSources 把旧版内置源迁移到新内置清单：
//   - 旧内置源（内置标记或地址等于旧默认地址）→ 换成新定义（新镜像/新优先级）；
//   - 已下线且新清单里没有的旧内置源 → 丢弃；
//   - 用户自定义源（builtin=false 且地址不是旧内置默认）→ 原样保留；
//   - 新清单里缺失的内置源 → 追加。
func ovMigrateSources(old []ovSource) []ovSource {
	defs := ovDefaultSources()
	defByID := map[string]ovSource{}
	for _, d := range defs {
		defByID[d.ID] = d
	}
	used := map[string]bool{}
	out := make([]ovSource, 0, len(defs)+len(old))
	for _, s := range old {
		s.ID = strings.TrimSpace(s.ID)
		s.API = strings.TrimSpace(s.API)
		if d, ok := defByID[s.ID]; ok {
			oldAPI, wasBuiltin := ovOldBuiltinAPIs[s.ID]
			if s.Builtin || (wasBuiltin && s.API == oldAPI) || s.API == d.API {
				if used[s.ID] {
					continue
				}
				nd := d
				// 用户曾手动停用的旧内置源保持停用；新补充的源按默认开启
				if wasBuiltin && !s.Enabled {
					nd.Enabled = false
				}
				out = append(out, nd)
				used[s.ID] = true
				continue
			}
			// 同 ID 但用户改成了自己的地址：保留自定义定义，避免覆盖用户配置
			if !used[s.ID] {
				out = append(out, s)
				used[s.ID] = true
			}
			continue
		}
		if s.Builtin {
			continue // 已下线的旧内置源
		}
		if s.ID == "" || s.API == "" {
			continue
		}
		out = append(out, s)
	}
	for _, d := range defs {
		if !used[d.ID] {
			out = append(out, d)
		}
	}
	return out
}

// ovDefaultConfig 默认配置
func ovDefaultConfig() ovConfig {
	return ovConfig{
		Enabled:            false,
		OnlineFirst:        true,
		LibraryEnabled:     true,
		HugeLibraryEnabled: true,
		LibraryFirst:       true,
		MaxPerKeyword:      ovDefaultLimit,
		TimeoutS:           ovDefaultTimeout,
		FilterJunk:         true,
		AdFilter:           true,
		SourcesRev:         ovSourcesRev,
		Sources:            ovDefaultSources(),
	}
}

// ovNormalizeConfig 归一化配置（补齐字段/范围裁剪/源校验）
func ovNormalizeConfig(c ovConfig) ovConfig {
	if c.MaxPerKeyword <= 0 || c.MaxPerKeyword > 50 {
		c.MaxPerKeyword = ovDefaultLimit
	}
	if c.TimeoutS <= 0 || c.TimeoutS > 20 {
		c.TimeoutS = ovDefaultTimeout
	}
	seen := map[string]bool{}
	var srcs []ovSource
	for i, s := range c.Sources {
		s.ID = strings.TrimSpace(s.ID)
		s.Name = strings.TrimSpace(s.Name)
		s.API = strings.TrimSpace(s.API)
		if s.API == "" {
			continue
		}
		if !strings.HasPrefix(s.API, "http://") && !strings.HasPrefix(s.API, "https://") {
			s.API = "https://" + s.API
		}
		if s.ID == "" {
			s.ID = fmt.Sprintf("custom%d", i+1)
		}
		if seen[s.ID] {
			continue
		}
		seen[s.ID] = true
		if s.Name == "" {
			s.Name = s.ID
		}
		srcs = append(srcs, s)
	}
	if len(srcs) == 0 {
		srcs = ovDefaultSources()
	}
	c.Sources = srcs
	return c
}

func (o *onlineVideo) configPath() string { return filepath.Join(o.dataDir, ovConfigFile) }
func (o *onlineVideo) titlesPath() string { return filepath.Join(o.dataDir, ovTitlesFile) }

// loadConfig 读取配置（旧版配置缺少的开关字段按默认值补齐：库扩展默认开启）
func (o *onlineVideo) loadConfig() {
	b, err := os.ReadFile(o.configPath())
	if err != nil {
		return
	}
	var raw map[string]json.RawMessage
	_ = json.Unmarshal(b, &raw)
	var c ovConfig
	if json.Unmarshal(b, &c) == nil {
		if _, ok := raw["libraryEnabled"]; !ok {
			c.LibraryEnabled = true
		}
		if _, ok := raw["hugeLibraryEnabled"]; !ok {
			c.HugeLibraryEnabled = true
		}
		if _, ok := raw["libraryFirst"]; !ok {
			c.LibraryFirst = true
		}
		if _, ok := raw["filterJunk"]; !ok {
			c.FilterJunk = true
		}
		if _, ok := raw["adFilter"]; !ok {
			c.AdFilter = true
		}
		if _, ok := raw["onlineFirst"]; !ok {
			c.OnlineFirst = true
		}
		migrated := false
		if c.SourcesRev < ovSourcesRev {
			c.Sources = ovMigrateSources(c.Sources)
			c.SourcesRev = ovSourcesRev
			migrated = true
		}
		nc := ovNormalizeConfig(c)
		o.mu.Lock()
		o.cfg = nc
		if migrated {
			o.saveConfigLocked()
		}
		o.mu.Unlock()
	}
}

// saveConfigLocked 保存配置（调用方持锁）
func (o *onlineVideo) saveConfigLocked() {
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

// loadTitles 读取缓存影片
func (o *onlineVideo) loadTitles() {
	b, err := os.ReadFile(o.titlesPath())
	if err != nil {
		return
	}
	var doc struct {
		Titles []*ovTitle `json:"titles"`
	}
	if json.Unmarshal(b, &doc) != nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, t := range doc.Titles {
		if t == nil || t.SourceID == "" || t.VodID == "" {
			continue
		}
		k := t.SourceID + "|" + t.VodID
		if _, ok := o.titles[k]; !ok {
			o.titleOrder = append(o.titleOrder, k)
		}
		o.titles[k] = t
	}
	o.trimTitlesLocked()
}

// saveTitles 保存缓存（原子替换）
func (o *onlineVideo) saveTitles() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.saveTitlesLocked()
}

func (o *onlineVideo) saveTitlesLocked() {
	if o.dataDir == "" {
		return
	}
	titles := make([]*ovTitle, 0, len(o.titleOrder))
	for _, k := range o.titleOrder {
		if t := o.titles[k]; t != nil {
			titles = append(titles, t)
		}
	}
	b, err := json.Marshal(map[string]any{"titles": titles})
	if err != nil {
		return
	}
	tmp := o.titlesPath() + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		_ = os.Rename(tmp, o.titlesPath())
	}
}

func (o *onlineVideo) trimTitlesLocked() {
	for len(o.titleOrder) > ovMaxTitles {
		k := o.titleOrder[0]
		o.titleOrder = o.titleOrder[1:]
		delete(o.titles, k)
	}
}

// putTitle 登记影片缓存
func (o *onlineVideo) putTitle(t *ovTitle) {
	if t == nil || t.SourceID == "" || t.VodID == "" {
		return
	}
	k := t.SourceID + "|" + t.VodID
	o.mu.Lock()
	if _, ok := o.titles[k]; !ok {
		o.titleOrder = append(o.titleOrder, k)
	}
	if t.At.IsZero() {
		t.At = time.Now()
	}
	o.titles[k] = t
	o.trimTitlesLocked()
	o.mu.Unlock()
}

// snapshotConfig 当前配置副本
func (o *onlineVideo) snapshotConfig() ovConfig {
	o.mu.Lock()
	defer o.mu.Unlock()
	c := o.cfg
	c.Sources = append([]ovSource(nil), o.cfg.Sources...)
	return c
}

// findSource 按 id 查资源站配置
func (o *onlineVideo) findSource(id string) (ovSource, bool) {
	c := o.snapshotConfig()
	for _, s := range c.Sources {
		if s.ID == id {
			return s, true
		}
	}
	return ovSource{}, false
}

// ensureTitle 取影片信息：缓存优先，缺失时按 vod_id 拉资源站详情补齐
func (o *onlineVideo) ensureTitle(ctx context.Context, sourceID, vodID string) *ovTitle {
	key := sourceID + "|" + vodID
	o.mu.Lock()
	if t := o.titles[key]; t != nil && len(t.Lines) > 0 {
		cp := *t
		o.mu.Unlock()
		return &cp
	}
	o.mu.Unlock()
	src, ok := o.findSource(sourceID)
	if !ok {
		return nil
	}
	t, err := ovFetchDetail(ctx, src, vodID)
	if err != nil {
		// 取不到详情时退回已有缓存（可能是搜索时保存的简要信息）
		o.mu.Lock()
		if cached := o.titles[key]; cached != nil {
			cp := *cached
			o.mu.Unlock()
			return &cp
		}
		o.mu.Unlock()
		return nil
	}
	o.putTitle(t)
	o.saveTitles()
	cp := *t
	return &cp
}

// ---------- 在线搜索聚合 ----------

// ovTokenize 关键词切分（空格分隔，小写）
func ovTokenize(q string) []string {
	fields := strings.Fields(strings.ToLower(strings.TrimSpace(q)))
	if len(fields) == 0 {
		return nil
	}
	return fields
}

// ovRelevance 相关性：命中的关键词 token 数
func ovRelevance(t *ovTitle, tokens []string) int {
	if len(tokens) == 0 {
		return 0
	}
	hay := strings.ToLower(t.Name + " " + t.TypeName + " " + t.Actor)
	n := 0
	for _, tk := range tokens {
		if strings.Contains(hay, tk) {
			n++
		}
	}
	return n
}

// ovIsJunk 是否噪音条目（预告/解说/花絮等）
func ovIsJunk(t *ovTitle) bool {
	hay := t.Name + " " + t.Remarks
	for _, k := range ovJunkKeywords {
		if strings.Contains(hay, k) {
			return true
		}
	}
	return false
}

// ovRelevanceRank 搜索相关度分级（对齐 fnmedia-ext-turbo 的相关度排序）：
// 原样同名 5 ＞ 规范化同名 4 ＞ 前缀 3 ＞ 包含 2 ＞ 多词全含 1 ＞ 无关 0
func ovRelevanceRank(name, q string) int {
	nq := ovNormName(q)
	nn := ovNormName(name)
	if nq == "" || nn == "" {
		return 0
	}
	if strings.TrimSpace(name) == strings.TrimSpace(q) {
		return 5
	}
	if nn == nq {
		return 4
	}
	if strings.HasPrefix(nn, nq) {
		return 3
	}
	if strings.Contains(nn, nq) {
		return 2
	}
	tokens := ovTokenize(q)
	if len(tokens) > 1 {
		all := true
		low := strings.ToLower(name)
		for _, tk := range tokens {
			ntk := ovNormName(tk)
			if ntk == "" {
				continue
			}
			if !strings.Contains(nn, ntk) && !strings.Contains(low, tk) {
				all = false
				break
			}
		}
		if all {
			return 1
		}
	}
	return 0
}

// searchOnline 并发搜索所有启用的资源站（最多等待 TimeoutS 秒；够即返回，不等慢/死源）。
// 结果按「相关度降序 → 命中关键词数 → 资源站顺序」排序，按影片名去重，并写入缓存。
// 无相关结果时保留源站原始排序；有相关结果时丢弃完全无关的条目（防止源站模糊匹配挤占结果）。
func (o *onlineVideo) searchOnline(ctx context.Context, q string) []*ovTitle {
	q = strings.TrimSpace(q)
	if q == "" {
		return nil
	}
	cfg := o.snapshotConfig()
	if cfg.TimeoutS <= 0 {
		cfg.TimeoutS = ovDefaultTimeout
	}
	var enabled []ovSource
	for _, s := range cfg.Sources {
		if s.Enabled && strings.TrimSpace(s.API) != "" {
			enabled = append(enabled, s)
		}
	}
	if len(enabled) == 0 {
		return nil
	}
	type srcRes struct {
		idx   int
		items []*ovTitle
	}
	budget := time.Duration(cfg.TimeoutS) * time.Second
	ch := make(chan srcRes, len(enabled))
	for i, src := range enabled {
		go func(i int, src ovSource) {
			var items []*ovTitle
			// 每个源只上报一次（panic 也上报，避免收集端等到预算耗尽）
			defer func() {
				_ = recover()
				ch <- srcRes{idx: i, items: items}
			}()
			sctx, cancel := context.WithTimeout(ctx, budget+2*time.Second)
			defer cancel()
			items, _ = ovSearchSource(sctx, src, q)
		}(i, src)
	}
	results := make([][]*ovTitle, len(enabled))
	got, withItems := 0, 0
	lastAt := time.Now()
	quorum := 3
	if len(enabled) < quorum {
		quorum = len(enabled)
	}
	deadline := time.NewTimer(budget)
	defer deadline.Stop()
	tick := time.NewTicker(120 * time.Millisecond)
	defer tick.Stop()
collect:
	for got < len(enabled) {
		select {
		case r := <-ch:
			got++
			results[r.idx] = r.items
			if len(r.items) > 0 {
				withItems++
				lastAt = time.Now()
			}
			if got >= len(enabled) {
				break collect
			}
			// 软提前返回：已有足够多源给出结果，且 900ms 内没有新结果 → 不再等慢/死源
			if withItems >= quorum && time.Since(lastAt) > 900*time.Millisecond {
				break collect
			}
		case <-tick.C:
			if withItems >= quorum && time.Since(lastAt) > 900*time.Millisecond {
				break collect
			}
			// 所有快源都回空：给 1.5s 缓冲后返回，避免死等满整个预算
			if got >= quorum && withItems == 0 && time.Since(lastAt) > 1500*time.Millisecond {
				break collect
			}
		case <-deadline.C:
			break collect
		case <-ctx.Done():
			break collect
		}
	}
	tokens := ovTokenize(q)
	type cand struct {
		t     *ovTitle
		rank  int
		rel   int
		order int
	}
	var all []cand
	for i := 0; i < len(enabled); i++ {
		for _, t := range results[i] {
			if t == nil || strings.TrimSpace(t.Name) == "" {
				continue
			}
			if cfg.FilterJunk && ovIsJunk(t) {
				continue
			}
			all = append(all, cand{t: t, rank: ovRelevanceRank(t.Name, q), rel: ovRelevance(t, tokens), order: i})
		}
	}
	if len(all) == 0 {
		return nil
	}
	hasRel := false
	for _, c := range all {
		if c.rank > 0 {
			hasRel = true
			break
		}
	}
	if hasRel {
		kept := make([]cand, 0, len(all))
		for _, c := range all {
			if c.rank > 0 {
				kept = append(kept, c)
			}
		}
		all = kept
	}
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].rank != all[j].rank {
			return all[i].rank > all[j].rank
		}
		if all[i].rel != all[j].rel {
			return all[i].rel > all[j].rel
		}
		return all[i].order < all[j].order
	})
	seen := map[string]bool{}
	var out []*ovTitle
	for _, c := range all {
		key := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(c.t.Name), " ", ""))
		if seen[key] {
			continue // 同名影片保留先出现的来源（资源站优先级顺序）
		}
		seen[key] = true
		o.putTitle(c.t)
		out = append(out, c.t)
		if len(out) >= cfg.MaxPerKeyword {
			break
		}
	}
	if len(out) > 0 {
		o.saveTitles()
	}
	return out
}

// ---------- socket 接管 / 恢复（与在线音乐同构） ----------

func (o *onlineVideo) startWithRetry(tries int, gap time.Duration) {
	for i := 0; i < tries; i++ {
		if err := o.enable(); err == nil {
			return
		} else {
			o.mu.Lock()
			o.errMsg = err.Error()
			o.mu.Unlock()
			log.Printf("在线视频：接管飞牛影视失败（第 %d 次）：%v", i+1, err)
		}
		o.mu.Lock()
		still := o.cfg.Enabled
		o.mu.Unlock()
		if !still {
			return
		}
		time.Sleep(gap)
	}
}

// enable 接管飞牛影视 socket（幂等）：原 socket 让位到 upstream，本进程在原路径监听
func (o *onlineVideo) enable() error {
	o.mu.Lock()
	if o.running {
		o.mu.Unlock()
		return nil
	}
	target, upstream := o.target, o.upstream
	o.mu.Unlock()

	targetExists := omIsSocket(target)
	upExists := omIsSocket(upstream)
	movedByUs := false
	if !targetExists && !upExists {
		return fmt.Errorf("未检测到飞牛影视运行套接字（%s），请先安装并启动「飞牛影视」", target)
	}
	if targetExists {
		if omDialProbe(target, 800*time.Millisecond) {
			if !upExists {
				if err := os.Rename(target, upstream); err != nil {
					return fmt.Errorf("让位飞牛影视 socket 失败：%v", err)
				}
				movedByUs = true
			} else {
				return fmt.Errorf("检测到 %s 已被其它代理占用，请先停止它（或重启飞牛影视）后再试", target)
			}
		} else {
			if upExists {
				_ = os.Remove(target)
			} else {
				if err := os.Rename(target, upstream); err != nil {
					return fmt.Errorf("让位飞牛影视 socket 失败：%v", err)
				}
				movedByUs = true
			}
		}
	} else if !omDialProbe(upstream, 800*time.Millisecond) {
		return fmt.Errorf("上游 socket %s 不可用，无法接管", upstream)
	}

	cli := omUnixClient(upstream)
	ln, err := net.Listen("unix", target)
	if err != nil {
		if movedByUs {
			_ = os.Remove(target)
			_ = os.Rename(upstream, target)
		}
		return fmt.Errorf("监听 %s 失败：%v", target, err)
	}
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
			log.Printf("在线视频代理退出：%v", err)
			o.mu.Lock()
			o.running = false
			o.errMsg = "代理监听异常退出：" + err.Error()
			o.mu.Unlock()
		}
	}()

	if err := ovUpstreamHealth(cli); err != nil {
		o.stopListener()
		if movedByUs {
			_ = os.Remove(target)
			_ = os.Rename(upstream, target)
		}
		return fmt.Errorf("飞牛影视上游健康检查失败：%v", err)
	}
	log.Printf("在线视频：已接管飞牛影视 socket（%s → %s）", target, upstream)
	return nil
}

// ovUpstreamHealth 上游可达性检查（任意 HTTP 响应即视为可达）
func ovUpstreamHealth(cli *http.Client) error {
	req, err := http.NewRequest("GET", "http://localhost/v/api/v1/search/list?q=", nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "XBox-OnlineVideo/1.0")
	resp, err := cli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

// stopListener 关闭监听/服务（不持锁调用）
func (o *onlineVideo) stopListener() {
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

// disable 停止代理并恢复官方飞牛影视 socket（幂等）
func (o *onlineVideo) disable() error {
	o.mu.Lock()
	running := o.running
	target, upstream := o.target, o.upstream
	o.mu.Unlock()
	if running {
		o.stopListener()
	}
	o.mu.Lock()
	o.running = false
	o.mu.Unlock()
	if omIsSocket(target) && omDialProbe(target, 500*time.Millisecond) {
		if omIsSocket(upstream) {
			return fmt.Errorf("%s 已被其它进程占用，未恢复上游（请重启飞牛影视后再试）", target)
		}
		return nil
	}
	if omIsSocket(target) {
		_ = os.Remove(target)
	}
	if omIsSocket(upstream) {
		if err := os.Rename(upstream, target); err != nil {
			return fmt.Errorf("恢复飞牛影视 socket 失败：%v", err)
		}
	}
	log.Printf("在线视频：已停止代理并恢复飞牛影视 socket")
	return nil
}

// watchdog 守护：开启但未运行则重试接管；已运行则确认 target 仍是本代理
func (o *onlineVideo) watchdog() {
	t := time.NewTicker(12 * time.Second)
	defer t.Stop()
	for range t.C {
		o.watchOnce()
	}
}

func (o *onlineVideo) watchOnce() {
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
	if !omIsSocket(target) || !ovSelfHealth(target) {
		go o.retakeover()
	}
}

// retakeover 官方影视重启后在原路径重建 socket 时自动重新接管
func (o *onlineVideo) retakeover() {
	o.stopListener()
	o.mu.Lock()
	o.running = false
	o.mu.Unlock()
	target, upstream := o.target, o.upstream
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
		log.Printf("在线视频：自动重新接管失败：%v", err)
	}
}

// ovSelfHealth target 是否为本代理
func ovSelfHealth(path string) bool {
	cli := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			d := &net.Dialer{Timeout: 600 * time.Millisecond}
			return d.DialContext(ctx, "unix", path)
		},
	}, Timeout: 1200 * time.Millisecond}
	resp, err := cli.Get("http://localhost/_xbox/online-video/healthz")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
	return resp.StatusCode == 200 && strings.Contains(string(b), "xbox-online-video")
}

// onlineVideoShutdown 进程退出时恢复官方 socket
func onlineVideoShutdown() {
	defer func() { _ = recover() }()
	ov.mu.Lock()
	running := ov.running
	o := ov
	ov.mu.Unlock()
	if !running {
		return
	}
	_ = o.disable()
}

// ---------- X-Box 面板 API ----------

// noteErr 记录一条播放/解析错误（面板「最近错误」展示，最多保留 8 条）
func (o *onlineVideo) noteErr(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if len(msg) > 220 {
		msg = msg[:220]
	}
	line := time.Now().Format("15:04:05") + " " + msg
	o.mu.Lock()
	o.errLog = append(o.errLog, line)
	if len(o.errLog) > 8 {
		o.errLog = o.errLog[len(o.errLog)-8:]
	}
	o.mu.Unlock()
}

// ovStatusView 状态快照
func (o *onlineVideo) statusView() map[string]any {
	o.mu.Lock()
	defer o.mu.Unlock()
	cfg := o.cfg
	cfg.Sources = append([]ovSource(nil), o.cfg.Sources...)
	targetOK := omIsSocket(o.target)
	upOK := omIsSocket(o.upstream)
	role := "未接管"
	if o.running {
		role = "已接管飞牛影视"
	} else if targetOK && !upOK {
		role = "未接管（官方直连）"
	} else if upOK && !o.running {
		role = "需重新接管"
	}
	return map[string]any{
		"running":      o.running,
		"enabled":      cfg.Enabled,
		"role":         role,
		"error":        o.errMsg,
		"target":       o.target,
		"upstream":     o.upstream,
		"targetOk":     targetOK,
		"upstreamOk":   upOK,
		"startedAt":    o.startAt,
		"config":       cfg,
		"stats":        o.stats,
		"titles":       len(o.titles),
		"recentErrors": append([]string(nil), o.errLog...),
	}
}

// handleOnlineVideoStatus GET /api/online-video/status
func (s *Server) handleOnlineVideoStatus(w http.ResponseWriter, r *http.Request) {
	ok(w, ov.statusView())
}

// handleOnlineVideoConfig POST /api/online-video/config
func (s *Server) handleOnlineVideoConfig(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		fail(w, 400, "读取请求失败")
		return
	}
	var in struct {
		OnlineFirst        *bool      `json:"onlineFirst"`
		LibraryEnabled     *bool      `json:"libraryEnabled"`
		HugeLibraryEnabled *bool      `json:"hugeLibraryEnabled"`
		LibraryFirst       *bool      `json:"libraryFirst"`
		MaxPerKeyword      *int       `json:"maxPerKeyword"`
		TimeoutS           *int       `json:"timeoutS"`
		FilterJunk         *bool      `json:"filterJunk"`
		AdFilter           *bool      `json:"adFilter"`
		Sources            []ovSource `json:"sources"`
	}
	if json.Unmarshal(body, &in) != nil {
		fail(w, 400, "参数格式错误")
		return
	}
	ov.mu.Lock()
	prev := ov.cfg
	cfg := ov.cfg
	if in.OnlineFirst != nil {
		cfg.OnlineFirst = *in.OnlineFirst
	}
	if in.LibraryEnabled != nil {
		cfg.LibraryEnabled = *in.LibraryEnabled
	}
	if in.HugeLibraryEnabled != nil {
		cfg.HugeLibraryEnabled = *in.HugeLibraryEnabled
	}
	if in.LibraryFirst != nil {
		cfg.LibraryFirst = *in.LibraryFirst
	}
	if in.MaxPerKeyword != nil {
		cfg.MaxPerKeyword = *in.MaxPerKeyword
	}
	if in.TimeoutS != nil {
		cfg.TimeoutS = *in.TimeoutS
	}
	if in.FilterJunk != nil {
		cfg.FilterJunk = *in.FilterJunk
	}
	if in.AdFilter != nil {
		cfg.AdFilter = *in.AdFilter
	}
	if in.Sources != nil {
		cfg.Sources = in.Sources
	}
	cfg = ovNormalizeConfig(cfg)
	cfg.Enabled = prev.Enabled
	ov.cfg = cfg
	ov.saveConfigLocked()
	ov.mu.Unlock()
	// 资源站/过滤配置变化后清空分类索引、分类表与翻页窗口（下次访问按新配置重建）
	ovClearLibCaches()
	ok(w, ov.statusView())
}

// handleOnlineVideoEnable POST /api/online-video/enable
func (s *Server) handleOnlineVideoEnable(w http.ResponseWriter, r *http.Request) {
	ov.mu.Lock()
	ov.cfg.Enabled = true
	ov.saveConfigLocked()
	ov.mu.Unlock()
	if err := ov.enable(); err != nil {
		ov.mu.Lock()
		ov.errMsg = err.Error()
		ov.mu.Unlock()
		fail(w, 500, err.Error())
		return
	}
	ok(w, ov.statusView())
}

// handleOnlineVideoDisable POST /api/online-video/disable
func (s *Server) handleOnlineVideoDisable(w http.ResponseWriter, r *http.Request) {
	ov.mu.Lock()
	ov.cfg.Enabled = false
	ov.saveConfigLocked()
	ov.mu.Unlock()
	if err := ov.disable(); err != nil {
		fail(w, 500, err.Error())
		return
	}
	ok(w, ov.statusView())
}

// handleOnlineVideoSearch GET /api/online-video/search?q=xxx（面板搜索测试）
func (s *Server) handleOnlineVideoSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		fail(w, 400, "请输入搜索关键词")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	titles := ov.searchOnline(ctx, q)
	items := make([]map[string]any, 0, len(titles))
	for _, t := range titles {
		items = append(items, map[string]any{
			"guid": ovTitleGUID(t.SourceID, t.VodID), "title": t.Name, "source": t.SourceID,
			"sourceName": t.SourceName, "type": t.Type, "year": t.Year, "area": t.Area,
			"remarks": t.Remarks, "episodes": ovMaxEpisodes(t), "lines": len(t.Lines),
		})
	}
	ok(w, map[string]any{"items": items, "count": len(items), "q": q})
}

// ovResetForTest 重置全局管理器（测试用）
func ovResetForTest() {
	ov.mu.Lock()
	defer ov.mu.Unlock()
	ov.cfg = ovDefaultConfig()
	ov.running = false
	ov.errMsg = ""
	ov.stats = ovStats{}
	ov.titles = map[string]*ovTitle{}
	ov.titleOrder = nil
	ov.dataDir = ""
	ov.upstreamCli = nil
	ov.ln, ov.srv, ov.srvDone = nil, nil, nil
	ov.searchHook = nil
	ov.libHook = nil
	ov.errLog = nil
	ovClearLibCaches()
}
