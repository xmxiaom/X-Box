package main

// 在线视频：飞牛影视「虚拟媒体库」扩展（v1.3.147）
//
// 借鉴 fnmedia-ext 的虚拟库机制，在飞牛影视「媒体库」页面新增一个在线影视库：
//   1) GET/POST /v/api/v1/mediadb/list  官方媒体库列表里注入「📡 在线影视」卡片
//      （libraryFirst=true 时排在所有本地媒体库前面 → 本地媒体库往后排）；
//   2) GET /v/api/v1/mdb/{guid}         App/Web 打开库前校验库存在；
//   3) GET /v/api/v1/item/{libGuid}     库根详情（type=MediaDB）；
//   4) POST /v/api/v1/item/list         库根 → 分类目录卡（最新/电影/电视剧/综艺/动漫/纪录片）；
//                                       分类目录 → 在线影片卡（点击走已有的详情/播放链路）。
//
// 关闭扩展（libraryEnabled=false）或停止接管后，mediadb/list 完全恢复官方原样。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	ovLibGUID   = "ovlib_online"
	ovLibTitle  = "📡 在线影视"
	ovCatPrefix = "ovcat_"

	ovTypeCacheTTL = 30 * time.Minute
	ovCatCacheTTL  = 5 * time.Minute
	ovLibMaxTitles = 120
)

// ovLibCategory 虚拟库内的分类目录
type ovLibCategory struct {
	Key   string
	Title string
	GUID  string
}

// ovLibCategories 虚拟库分类（顺序即媒体库内展示顺序）
func ovLibCategories() []ovLibCategory {
	return []ovLibCategory{
		{Key: "latest", Title: "🔥 最新更新", GUID: ovCatPrefix + "latest"},
		{Key: "movie", Title: "🎬 电影", GUID: ovCatPrefix + "movie"},
		{Key: "tv", Title: "📺 电视剧", GUID: ovCatPrefix + "tv"},
		{Key: "variety", Title: "🎤 综艺", GUID: ovCatPrefix + "variety"},
		{Key: "anime", Title: "🧸 动漫", GUID: ovCatPrefix + "anime"},
		{Key: "doc", Title: "🎥 纪录片", GUID: ovCatPrefix + "doc"},
	}
}

// ovLibCatByGUID 按分类 guid 取分类
func ovLibCatByGUID(guid string) (ovLibCategory, bool) {
	for _, c := range ovLibCategories() {
		if c.GUID == guid {
			return c, true
		}
	}
	return ovLibCategory{}, false
}

// ovLibCatByKey 按分类 key 取分类
func ovLibCatByKey(key string) (ovLibCategory, bool) {
	for _, c := range ovLibCategories() {
		if c.Key == key {
			return c, true
		}
	}
	return ovLibCategory{}, false
}

// ---------- 分类 / 片单缓存 ----------

type ovTypeCacheEntry struct {
	classes []ovCmsClass
	at      time.Time
}

type ovCatCacheEntry struct {
	titles []*ovTitle
	total  int
	at     time.Time
}

var (
	ovLibMu        sync.Mutex
	ovTypeCacheMap = map[string]ovTypeCacheEntry{}
	ovCatCacheMap  = map[string]ovCatCacheEntry{}
)

// ovClearLibCaches 清空分类/片单缓存（测试与配置变更时）
func ovClearLibCaches() {
	ovLibMu.Lock()
	ovTypeCacheMap = map[string]ovTypeCacheEntry{}
	ovCatCacheMap = map[string]ovCatCacheEntry{}
	ovLibMu.Unlock()
}

// ovClassCategory 资源站分类名 → 虚拟库分类 key
func ovClassCategory(name string) string {
	n := strings.TrimSpace(name)
	if n == "" {
		return ""
	}
	switch {
	case strings.Contains(n, "纪录"):
		return "doc"
	case strings.Contains(n, "短剧"):
		return "tv"
	case strings.Contains(n, "动漫") || strings.Contains(n, "动画"):
		return "anime"
	case strings.Contains(n, "综艺"):
		return "variety"
	case strings.Contains(n, "剧"):
		return "tv"
	case strings.Contains(n, "电影") || strings.HasSuffix(n, "片"):
		return "movie"
	}
	return ""
}

// ovSourceClasses 取某资源站的分类列表（ac=list 的 class 数组，缓存 30 分钟）
func ovSourceClasses(ctx context.Context, src ovSource) []ovCmsClass {
	key := src.ID + "|" + src.API
	ovLibMu.Lock()
	if e, ok := ovTypeCacheMap[key]; ok && time.Since(e.at) < ovTypeCacheTTL && len(e.classes) > 0 {
		out := append([]ovCmsClass(nil), e.classes...)
		ovLibMu.Unlock()
		return out
	}
	ovLibMu.Unlock()

	params := url.Values{}
	params.Set("ac", "list")
	params.Set("pg", "1")
	doc, err := ovCMSGet(ctx, src.API, ovSiteRoot(src.API), params)
	if err != nil || doc == nil || len(doc.Class) == 0 {
		return nil
	}
	ovLibMu.Lock()
	ovTypeCacheMap[key] = ovTypeCacheEntry{classes: doc.Class, at: time.Now()}
	ovLibMu.Unlock()
	return doc.Class
}

// ovSourceCatTypeIDs 某资源站属于某分类的叶子类型 id（父类型查询不可靠，取叶子）
func ovSourceCatTypeIDs(classes []ovCmsClass, catKey string) []int {
	parentSet := map[int]bool{}
	for _, c := range classes {
		if c.TypePID != 0 {
			parentSet[c.TypePID] = true
		}
	}
	var leaves, all []int
	for _, c := range classes {
		if ovClassCategory(c.TypeName) != catKey {
			continue
		}
		all = append(all, c.TypeID)
		if !parentSet[c.TypeID] {
			leaves = append(leaves, c.TypeID)
		}
	}
	ids := leaves
	if len(ids) == 0 {
		ids = all
	}
	sort.Ints(ids)
	return ids
}

// ovFetchUpstreamBody 带上请求体请求上游（用于 POST 的 mediadb/list / item/list 等）
func (o *onlineVideo) ovFetchUpstreamBody(cli *http.Client, r *http.Request, body []byte) *omUpstreamResp {
	if cli == nil {
		return &omUpstreamResp{err: fmt.Errorf("上游不可用")}
	}
	u := *r.URL
	u.Scheme = "http"
	u.Host = "localhost"
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, u.String(), rd)
	if err != nil {
		return &omUpstreamResp{err: err}
	}
	req.Header = http.Header{}
	omCopyHeaders(req.Header, r.Header, "Accept-Encoding", "Content-Length")
	if body != nil {
		req.ContentLength = int64(len(body))
		req.Header.Set("Content-Length", fmt.Sprint(len(body)))
	}
	req.Host = r.Host
	resp, err := cli.Do(req)
	if err != nil {
		return &omUpstreamResp{err: err}
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return &omUpstreamResp{err: err}
	}
	return &omUpstreamResp{status: resp.StatusCode, hdr: resp.Header.Clone(), body: b}
}

// ovLibCategoryTitles 取某分类的片单（缓存 5 分钟）。
// 并发向启用资源站取「最新」或按分类叶子类型查询，合并去重排序后返回。
func (o *onlineVideo) ovLibCategoryTitles(ctx context.Context, catKey string) ([]*ovTitle, int) {
	if o.libHook != nil {
		return o.libHook(ctx, catKey)
	}
	cacheKey := catKey + "|" + o.libSourceFingerprint()
	ovLibMu.Lock()
	if e, ok := ovCatCacheMap[cacheKey]; ok && time.Since(e.at) < ovCatCacheTTL {
		titles, total := e.titles, e.total
		ovLibMu.Unlock()
		return titles, total
	}
	ovLibMu.Unlock()

	cfg := o.snapshotConfig()
	var srcs []ovSource
	for _, s := range cfg.Sources {
		if s.Enabled && strings.TrimSpace(s.API) != "" {
			srcs = append(srcs, s)
		}
	}
	if len(srcs) == 0 {
		return nil, 0
	}
	// 第一阶段：取分类表（缓存命中则零网络）
	classesAll := make([][]ovCmsClass, len(srcs))
	if catKey != "latest" {
		var wg sync.WaitGroup
		for i, src := range srcs {
			wg.Add(1)
			go func(i int, src ovSource) {
				defer func() { _ = recover(); wg.Done() }()
				sctx, cancel := context.WithTimeout(ctx, 8*time.Second)
				defer cancel()
				classesAll[i] = ovSourceClasses(sctx, src)
			}(i, src)
		}
		wg.Wait()
	}
	type job struct {
		idx    int
		src    ovSource
		tid    int // 0 = 最新（不带 t）
		latest bool
	}
	var jobs []job
	for i, src := range srcs {
		if catKey == "latest" {
			jobs = append(jobs, job{idx: i, src: src, latest: true})
			continue
		}
		ids := ovSourceCatTypeIDs(classesAll[i], catKey)
		if len(ids) > 4 {
			ids = ids[:4] // 限制每站请求数，控制首屏耗时
		}
		for _, tid := range ids {
			jobs = append(jobs, job{idx: i, src: src, tid: tid})
		}
	}
	if len(jobs) == 0 {
		// 分类表获取失败时兜底：用各站最新列表按分类名过滤
		for i, src := range srcs {
			jobs = append(jobs, job{idx: i, src: src, latest: true})
		}
	}
	results := make([][]*ovTitle, len(jobs))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for ji := range jobs {
		wg.Add(1)
		go func(ji int) {
			defer func() { _ = recover(); wg.Done() }()
			sem <- struct{}{}
			defer func() { <-sem }()
			j := jobs[ji]
			sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			params := url.Values{}
			params.Set("ac", "videolist")
			params.Set("pg", "1")
			if !j.latest {
				params.Set("t", fmt.Sprint(j.tid))
			}
			doc, err := ovCMSGet(sctx, j.src.API, ovSiteRoot(j.src.API), params)
			if err != nil || doc == nil {
				return
			}
			var list []*ovTitle
			for _, v := range doc.List {
				if t := ovParseCMSVod(j.src, v); t != nil {
					list = append(list, t)
				}
			}
			results[ji] = list
		}(ji)
	}
	wg.Wait()

	// 合并：按资源站顺序 → 去重（同名保留先出现）→ 过滤噪音与分类兜底
	seen := map[string]bool{}
	var out []*ovTitle
	for ji, bucket := range results {
		j := jobs[ji]
		for _, t := range bucket {
			if t == nil || strings.TrimSpace(t.Name) == "" {
				continue
			}
			if cfg.FilterJunk && ovIsJunk(t) {
				continue
			}
			if j.latest && catKey != "latest" && ovClassCategory(t.TypeName) != catKey {
				continue
			}
			key := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(t.Name), " ", ""))
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, t)
			if len(out) >= ovLibMaxTitles {
				break
			}
		}
		if len(out) >= ovLibMaxTitles {
			break
		}
	}
	total := len(out)
	// 登记到影片缓存（详情/播放时可直接命中，不必再拉详情）
	for _, t := range out {
		o.putTitle(t)
	}
	if len(out) > 0 {
		o.saveTitles()
	}
	ovLibMu.Lock()
	ovCatCacheMap[cacheKey] = ovCatCacheEntry{titles: out, total: total, at: time.Now()}
	ovLibMu.Unlock()
	return out, total
}

// libSourceFingerprint 资源站配置指纹（配置变化后缓存自动失效）
func (o *onlineVideo) libSourceFingerprint() string {
	cfg := o.snapshotConfig()
	var b strings.Builder
	for _, s := range cfg.Sources {
		if s.Enabled {
			b.WriteString(s.ID)
			b.WriteByte(':')
			b.WriteString(s.API)
			b.WriteByte(';')
		}
	}
	b.WriteString(fmt.Sprintf("|junk=%v", cfg.FilterJunk))
	return b.String()
}

// ovPeekCatPoster 取某分类已缓存片单的首张海报（不触发联网）
func ovPeekCatPoster(catKey string) string {
	ovLibMu.Lock()
	defer ovLibMu.Unlock()
	for k, e := range ovCatCacheMap {
		if !strings.HasPrefix(k, catKey+"|") || len(e.titles) == 0 {
			continue
		}
		for _, t := range e.titles {
			if p := ovPosterPath(t.Poster); p != "" {
				return p
			}
		}
	}
	return ""
}

// ---------- 卡片 / 详情构造 ----------

// ovBuildLibCard mediadb/list 中的虚拟媒体库卡片（App/Web 媒体库页面用）
func ovBuildLibCard() map[string]any {
	return map[string]any{
		"guid":             ovLibGUID,
		"title":            ovLibTitle,
		"poster":           ovPeekCatPoster("latest"),
		"posters":          []any{},
		"category":         "Mix",
		"view_type":        0,
		"poster_type":      0,
		"refresh_disabled": true,
		"access_error":     false,
		"sort_num":         10000000,
	}
}

// ovBuildLibMdbDetail GET /v/api/v1/mdb/{guid} 的库详情
func ovBuildLibMdbDetail(guid, name string) map[string]any {
	return map[string]any{
		"guid":                guid,
		"name":                name,
		"category":            "Mix",
		"access_error":        false,
		"path_status":         []any{},
		"dir_list":            []any{},
		"lan":                 "zh-CN",
		"auto_scrap_subtitle": 0,
		"include_adult":       false,
		"subtitle_lan":        "zh-CN",
		"poster":              ovPeekCatPoster("latest"),
		"poster_type":         0,
		"posters":             []any{},
		"view_type":           0,
		"last_update_time":    0,
		"sort_num":            0,
		"auto_progress_thumb": 0,
		"skip_filesize":       0,
		"prefer_local_nfo":    0,
		"refresh_disabled":    true,
	}
}

// ovBuildLibRootItem GET /v/api/v1/item/ovlib_online 的库根详情
func ovBuildLibRootItem() map[string]any {
	cats := ovLibCategories()
	d := ovBaseItem()
	d["guid"] = ovLibGUID
	d["type"] = "MediaDB"
	d["title"] = ovLibTitle
	d["can_play"] = 1
	d["number_of_episodes"] = len(cats)
	d["local_number_of_episodes"] = len(cats)
	d["ancestor_guid"] = ""
	d["ancestor_name"] = ""
	d["ancestor_category"] = ""
	d["poster"] = ovPeekCatPoster("latest")
	d["logic_type"] = 0
	d["play_item_guid"] = ""
	d["play_error"] = ""
	return d
}

// ovBuildCatCard 库内分类目录卡（type=Directory，点击进入分类片单）
func ovBuildCatCard(cat ovLibCategory) map[string]any {
	d := ovBaseItem()
	d["guid"] = cat.GUID
	d["type"] = "Directory"
	d["title"] = cat.Title
	d["can_play"] = 0
	d["play_error"] = ""
	d["poster"] = ovPeekCatPoster(cat.Key)
	d["ancestor_guid"] = ovLibGUID
	d["ancestor_name"] = ovLibTitle
	d["ancestor_category"] = "Mix"
	d["play_item_guid"] = ""
	d["status"] = "在线"
	d["runtime"] = 0
	d["video_guid"] = ovVideoGUID("t", "lib", cat.Key, 0, 0)
	d["parent_guid"] = ""
	d["parent_title"] = ovLibTitle
	d["tv_title"] = ovLibTitle
	d["path"] = ""
	return d
}

// ovBuildCatDetailItem GET /v/api/v1/item/ovcat_xxx 的目录详情
func ovBuildCatDetailItem(cat ovLibCategory) map[string]any {
	d := ovBaseItem()
	d["guid"] = cat.GUID
	d["type"] = "Directory"
	d["title"] = cat.Title
	d["can_play"] = 0
	d["play_error"] = ""
	d["poster"] = ovPeekCatPoster(cat.Key)
	d["ancestor_guid"] = ovLibGUID
	d["ancestor_name"] = ovLibTitle
	d["ancestor_category"] = "Mix"
	d["parent_guid"] = ovLibGUID
	d["parent_title"] = ovLibTitle
	d["tv_title"] = ovLibTitle
	d["number_of_episodes"] = 0
	d["local_number_of_episodes"] = 0
	d["logic_type"] = 0
	d["play_item_guid"] = ""
	return d
}

// ovBuildLibTitleCard 分类片单里的在线影片卡（可直接点进详情/播放）
func ovBuildLibTitleCard(t *ovTitle, cat ovLibCategory) map[string]any {
	c := ovBuildSearchCard(t)
	guid := omStr(c["guid"])
	title := t.Name
	if t.Remarks != "" {
		title += " ·" + t.Remarks
	}
	c["title"] = title
	c["name"] = title
	c["can_play"] = 1
	c["play_item_guid"] = guid
	c["play_error"] = ""
	c["ancestor_guid"] = cat.GUID
	c["ancestor_name"] = cat.Title
	if t.Type == "TV" || t.Type == "Movie" {
		c["ancestor_category"] = t.Type
	} else {
		c["ancestor_category"] = "Mix"
	}
	return c
}

// ---------- 协议处理 ----------

// ovHandleMediaDBList GET/POST /v/api/v1/mediadb/list：注入「📡 在线影视」媒体库卡片
func (o *onlineVideo) ovHandleMediaDBList(w http.ResponseWriter, r *http.Request) {
	cfg := o.snapshotConfig()
	if !cfg.LibraryEnabled {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		o.forward(w, r, body)
		return
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if len(body) == 0 {
		if r.Method == "POST" {
			body = []byte("{}")
		}
	}
	cli := o.upstreamClient()
	up := o.ovFetchUpstreamBody(cli, r, body)

	var doc map[string]any
	if up.err == nil && up.status == 200 && len(up.body) > 0 {
		dec := json.NewDecoder(bytes.NewReader(up.body))
		dec.UseNumber()
		var d map[string]any
		if dec.Decode(&d) == nil {
			doc = d
		}
	}
	card := ovBuildLibCard()
	if doc == nil {
		// 上游失败/非 JSON：用虚拟库兜底，客户端媒体库页面仍可正常打开
		ovWriteJSON(w, map[string]any{"code": json.Number("0"), "msg": "", "data": []any{card}})
		return
	}
	dbs, _ := doc["data"].([]any)
	filtered := make([]any, 0, len(dbs)+1)
	for _, d := range dbs {
		if m, ok := d.(map[string]any); ok && omStr(m["guid"]) == ovLibGUID {
			continue // 去掉旧响应里残留的同名虚拟库
		}
		filtered = append(filtered, d)
	}
	if cfg.LibraryFirst {
		// 在线影视库排最前 → 飞牛本地媒体库全部往后排
		filtered = append([]any{card}, filtered...)
	} else {
		filtered = append(filtered, card)
	}
	if fmt.Sprint(doc["code"]) != "0" {
		doc["code"] = json.Number("0")
		doc["msg"] = ""
	}
	delete(doc, "message")
	doc["data"] = filtered
	ovWriteJSON(w, doc)
}

// ovHandleMdbDetail GET /v/api/v1/mdb/{guid}（虚拟库/分类）
func (o *onlineVideo) ovHandleMdbDetail(w http.ResponseWriter, r *http.Request, guid string) {
	if guid == ovLibGUID {
		if !o.snapshotConfig().LibraryEnabled {
			overJSONError(w, "此媒体库不存在")
			return
		}
		ovWriteJSON(w, map[string]any{"code": 0, "msg": "", "data": ovBuildLibMdbDetail(ovLibGUID, ovLibTitle)})
		return
	}
	if cat, ok := ovLibCatByGUID(guid); ok {
		ovWriteJSON(w, map[string]any{"code": 0, "msg": "", "data": ovBuildLibMdbDetail(cat.GUID, cat.Title)})
		return
	}
	overJSONError(w, "此媒体库不存在")
}

// ovHandleLibItem GET /v/api/v1/item/{libGuid|catGuid}
func (o *onlineVideo) ovHandleLibItem(w http.ResponseWriter, r *http.Request, guid string) {
	if guid == ovLibGUID {
		ovWriteJSON(w, map[string]any{"code": 0, "msg": "", "data": ovBuildLibRootItem()})
		return
	}
	if cat, ok := ovLibCatByGUID(guid); ok {
		ovWriteJSON(w, map[string]any{"code": 0, "msg": "", "data": ovBuildCatDetailItem(cat)})
		return
	}
	overJSONError(w, "在线媒体库节点不存在")
}

// ovIsVirtualGUIDValue guid 是否属于本扩展的虚拟库/虚拟影片节点
func ovIsVirtualGUIDValue(v string) bool {
	v = strings.TrimSpace(v)
	if v == "" {
		return false
	}
	return v == ovLibGUID || strings.HasPrefix(v, ovCatPrefix) || ovIsOnlineGUID(v)
}

// ovRequestHasVirtualGUID 请求 query 或 JSON 体里是否指向虚拟库/虚拟影片
func ovRequestHasVirtualGUID(r *http.Request, body []byte) bool {
	keys := []string{"ancestor_guid", "parent_guid", "lib_guid", "library_guid", "guid"}
	for _, k := range keys {
		if ovIsVirtualGUIDValue(r.URL.Query().Get(k)) {
			return true
		}
	}
	if len(body) > 0 {
		var m map[string]any
		if json.Unmarshal(body, &m) == nil {
			for _, k := range keys {
				if s, ok := m[k].(string); ok && ovIsVirtualGUIDValue(s) {
					return true
				}
			}
		}
	}
	return false
}

// ovItemListTarget 从 item/list 请求体解析虚拟库相关 guid（parent 优先）
func ovItemListTarget(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	var m map[string]any
	if json.Unmarshal(body, &m) != nil {
		return ""
	}
	for _, k := range []string{"parent_guid", "ancestor_guid", "lib_guid", "library_guid", "guid"} {
		v, ok := m[k].(string)
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if v == ovLibGUID || strings.HasPrefix(v, ovCatPrefix) {
			return v
		}
	}
	return ""
}

// ovItemListPage 解析分页参数（offset 优先，其次 page/page_size）
func ovItemListPage(body []byte) (offset, pageSize int) {
	page, size := 1, 22
	if len(body) > 0 {
		var m map[string]any
		if json.Unmarshal(body, &m) == nil {
			num := func(keys ...string) (int, bool) {
				for _, k := range keys {
					if v, ok := m[k]; ok {
						switch x := v.(type) {
						case float64:
							return int(x), true
						case json.Number:
							if n, err := x.Int64(); err == nil {
								return int(n), true
							}
						case string:
							var n int
							if _, err := fmt.Sscanf(strings.TrimSpace(x), "%d", &n); err == nil {
								return n, true
							}
						}
					}
				}
				return 0, false
			}
			if p, ok := num("page", "p", "page_index", "pn"); ok && p > 0 {
				page = p
			}
			if s, ok := num("page_size", "size"); ok && s > 0 {
				size = s
			}
			if size > 100 {
				size = 100
			}
			if off, ok := num("offset"); ok {
				if off < 0 {
					off = 0
				}
				return off, size
			}
		}
	}
	if page < 1 {
		page = 1
	}
	return (page - 1) * size, size
}

// ovWriteItemList 写 item/list 响应信封
func ovWriteItemList(w http.ResponseWriter, mdbName string, total int, rows []any) {
	ovWriteJSON(w, map[string]any{"code": 0, "msg": "", "data": map[string]any{
		"mdb_name": mdbName, "mdb_category": "Mix", "top_dir": "", "dir": "",
		"total": total, "list": rows, "jump_list": []any{},
	}})
}

// ovHandleItemList POST /v/api/v1/item/list：虚拟库根 → 分类目录；分类 → 在线片单
func (o *onlineVideo) ovHandleItemList(w http.ResponseWriter, r *http.Request, body []byte, target string) {
	if target == ovLibGUID {
		cats := ovLibCategories()
		rows := make([]any, 0, len(cats))
		for _, c := range cats {
			rows = append(rows, ovBuildCatCard(c))
		}
		ovWriteItemList(w, ovLibTitle, len(rows), rows)
		return
	}
	cat, ok := ovLibCatByGUID(target)
	if !ok {
		o.forward(w, r, body)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 16*time.Second)
	defer cancel()
	titles, total := o.ovLibCategoryTitles(ctx, cat.Key)
	offset, pageSize := ovItemListPage(body)
	if offset < 0 {
		offset = 0
	}
	if pageSize <= 0 {
		pageSize = 22
	}
	if offset > len(titles) {
		offset = len(titles)
	}
	end := offset + pageSize
	if end > len(titles) {
		end = len(titles)
	}
	if total < len(titles) {
		total = len(titles)
	}
	rows := make([]any, 0, end-offset)
	for _, t := range titles[offset:end] {
		rows = append(rows, ovBuildLibTitleCard(t, cat))
	}
	ovWriteItemList(w, cat.Title, total, rows)
}
