package main

// 在线视频：飞牛影视「虚拟媒体库」扩展（v1.3.147，v1.3.150 重构为海量库引擎）
//
// 在飞牛影视「媒体库」页面注入虚拟媒体库：
//   1) GET/POST /v/api/v1/mediadb/list  官方媒体库列表里注入「📡 在线影视」与
//      「🎞 海量电影 / 📺 海量剧集 / 🌸 海量动漫 / 🎤 海量综艺」四个海量库
//      （libraryFirst=true 时排在所有本地媒体库前面 → 本地媒体库往后排）；
//   2) GET /v/api/v1/mdb/{guid}         App/Web 打开库前校验库存在；
//   3) GET /v/api/v1/item/{guid}        库根/分类/细分类节点详情；
//   4) POST /v/api/v1/item/list         库根 → 分类目录 / 细分类目录；分类 → 片单（分页深翻）；
//
// 原有 6 个分类目录（最新更新 / 电影 / 电视剧 / 综艺 / 动漫 / 纪录片）改用翻页窗口引擎：
// 单源失败不影响整页，预算到点用已到达的结果，空结果只短缓存，避免「有时能加载有时不能」。
//
// 关闭扩展或停止接管后，mediadb/list 完全恢复官方原样。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	ovLibGUID   = "ovlib_online"
	ovLibTitle  = "📡 在线影视"
	ovCatPrefix = "ovcat_"

	ovTypeCacheTTL = 30 * time.Minute
)

// ovLibCategory 虚拟库内的分类目录
type ovLibCategory struct {
	Key   string
	Title string
	GUID  string
}

// ovLibCategories 原有虚拟库的 6 个分类（顺序即媒体库内展示顺序）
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

// ---------- 分类表缓存 ----------

type ovTypeCacheEntry struct {
	classes []ovCmsClass
	at      time.Time
}

var (
	ovLibMu        sync.Mutex
	ovTypeCacheMap = map[string]ovTypeCacheEntry{}
)

// ovClearLibCaches 清空分类表缓存、海量库索引与翻页窗口（测试与配置变更时）
func ovClearLibCaches() {
	ovLibMu.Lock()
	ovTypeCacheMap = map[string]ovTypeCacheEntry{}
	ovLibMu.Unlock()
	ovClearHugeCaches()
}

// ovSourceClasses 取某资源站的分类列表（ac=list 的 class 数组，缓存 30 分钟）。
// 失败不缓存空结果；有缓存时优先返回未过期的旧值。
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
	if p := ovWinFirstPoster("cat|" + catKey); p != "" {
		return ovPosterPath(p)
	}
	if p := ovWinFirstPoster(""); p != "" {
		return ovPosterPath(p)
	}
	return ""
}

// ---------- 卡片 / 详情构造 ----------

// ovBuildLibCard mediadb/list 中的「📡 在线影视」虚拟媒体库卡片
func ovBuildLibCard() map[string]any {
	poster := ovPeekCatPoster("latest")
	return map[string]any{
		"guid":             ovLibGUID,
		"title":            ovLibTitle,
		"poster":           poster,
		"posters":          ovPosterArr(poster),
		"category":         "Mix",
		"view_type":        0,
		"poster_type":      0,
		"refresh_disabled": true,
		"access_error":     false,
		"sort_num":         10000000,
	}
}

// ovPosterArr 媒体库卡片/库详情的 posters 为数组（官方形态）；空海报给空数组
func ovPosterArr(poster string) []any {
	if strings.TrimSpace(poster) == "" {
		return []any{}
	}
	return []any{poster}
}

// ovBuildHugeLibCard mediadb/list 中的海量库卡片（🎞 海量电影 / 📺 海量剧集 / 🌸 海量动漫 / 🎤 海量综艺）
// category 统一 Mix：手机端对 Movie/TV 类虚拟库不请求 item/list，Mix 可兼容全部端。
func ovBuildHugeLibCard(lib ovHugeLib) map[string]any {
	poster := ovPeekCatPoster("fine|" + lib.Key + "|")
	if poster == "" {
		poster = ovPeekCatPoster("cat|" + lib.Key)
	}
	return map[string]any{
		"guid":             lib.GUID,
		"title":            lib.Title,
		"poster":           poster,
		"posters":          ovPosterArr(poster),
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
	poster := ovPeekCatPoster("latest")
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
		"poster":              poster,
		"poster_type":         0,
		"posters":             ovPosterArr(poster),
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
	poster := ovPeekCatPoster("latest")
	d["poster"] = poster
	d["posters"] = poster
	d["backdrops"] = poster
	d["logic_type"] = 0
	d["play_item_guid"] = ""
	d["play_error"] = ""
	return d
}

// ovBuildHugeRootItem 海量库根详情（type=MediaDB）
func ovBuildHugeRootItem(lib ovHugeLib) map[string]any {
	n := 0
	if idx := ovFineIndexPeek(); idx != nil {
		n = len(ovFineInfosForLib(idx, lib.Key))
	}
	d := ovBaseItem()
	d["guid"] = lib.GUID
	d["type"] = "MediaDB"
	d["title"] = lib.Title
	d["can_play"] = 1
	d["number_of_episodes"] = n
	d["local_number_of_episodes"] = n
	d["ancestor_guid"] = ""
	d["ancestor_name"] = ""
	d["ancestor_category"] = ""
	poster := ovPeekCatPoster("fine|" + lib.Key + "|")
	d["poster"] = poster
	d["posters"] = poster
	d["backdrops"] = poster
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
	poster := ovPeekCatPoster(cat.Key)
	d["poster"] = poster
	d["posters"] = poster
	d["backdrops"] = poster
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
	poster := ovPeekCatPoster(cat.Key)
	d["poster"] = poster
	d["posters"] = poster
	d["backdrops"] = poster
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

// ovBuildFineCatCard 海量库内的细分类目录卡
func ovBuildFineCatCard(lib ovHugeLib, f ovFineInfo) map[string]any {
	d := ovBaseItem()
	d["guid"] = f.GUID
	d["type"] = "Directory"
	d["title"] = f.Title
	d["can_play"] = 0
	d["play_error"] = ""
	poster := ovPeekCatPoster("fine|" + f.Cat + "|" + f.Name + "|")
	d["poster"] = poster
	d["posters"] = poster
	d["backdrops"] = poster
	d["ancestor_guid"] = lib.GUID
	d["ancestor_name"] = lib.Title
	d["ancestor_category"] = "Mix"
	d["play_item_guid"] = ""
	d["status"] = "在线"
	d["runtime"] = 0
	d["video_guid"] = ovVideoGUID("t", "lib"+lib.Key, f.Name, 0, 0)
	d["parent_guid"] = ""
	d["parent_title"] = lib.Title
	d["tv_title"] = lib.Title
	d["path"] = ""
	return d
}

// ovBuildFineCatDetailItem 海量库细分类节点的目录详情
func ovBuildFineCatDetailItem(lib ovHugeLib, guid, name string) map[string]any {
	d := ovBaseItem()
	d["guid"] = guid
	d["type"] = "Directory"
	d["title"] = name
	d["can_play"] = 0
	d["play_error"] = ""
	poster := ovPeekCatPoster("fine|" + lib.Key + "|" + name + "|")
	d["poster"] = poster
	d["posters"] = poster
	d["backdrops"] = poster
	d["ancestor_guid"] = lib.GUID
	d["ancestor_name"] = lib.Title
	d["ancestor_category"] = "Mix"
	d["parent_guid"] = lib.GUID
	d["parent_title"] = lib.Title
	d["tv_title"] = lib.Title
	d["number_of_episodes"] = 0
	d["local_number_of_episodes"] = 0
	d["logic_type"] = 0
	d["play_item_guid"] = ""
	return d
}

// ovBuildLibTitleCardFor 片单里的在线影片卡（可点进详情/播放）
func ovBuildLibTitleCardFor(t *ovTitle, ancestorGUID, ancestorName string) map[string]any {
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
	c["ancestor_guid"] = ancestorGUID
	c["ancestor_name"] = ancestorName
	if t.Type == "TV" || t.Type == "Movie" {
		c["ancestor_category"] = t.Type
	} else {
		c["ancestor_category"] = "Mix"
	}
	return c
}

// ovBuildLibTitleCard 原有分类片单里的在线影片卡
func ovBuildLibTitleCard(t *ovTitle, cat ovLibCategory) map[string]any {
	return ovBuildLibTitleCardFor(t, cat.GUID, cat.Title)
}

// ---------- 协议处理 ----------

// ovHandleMediaDBList GET/POST /v/api/v1/mediadb/list：注入虚拟媒体库卡片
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
	// 需要注入的虚拟库卡片：在线影视 + 海量四库
	var inject []any
	inject = append(inject, ovBuildLibCard())
	if cfg.HugeLibraryEnabled {
		for _, lib := range ovHugeLibs {
			inject = append(inject, ovBuildHugeLibCard(lib))
		}
	}
	if doc == nil {
		// 上游失败/非 JSON：用虚拟库兜底，客户端媒体库页面仍可正常打开
		ovWriteJSON(w, map[string]any{"code": json.Number("0"), "msg": "", "data": inject})
		return
	}
	dbs, _ := doc["data"].([]any)
	filtered := make([]any, 0, len(dbs)+len(inject))
	seen := map[string]bool{}
	for _, c := range inject {
		if m, ok := c.(map[string]any); ok {
			seen[omStr(m["guid"])] = true
		}
	}
	for _, d := range dbs {
		if m, ok := d.(map[string]any); ok && seen[omStr(m["guid"])] {
			continue // 去掉旧响应里残留的同名虚拟库
		}
		filtered = append(filtered, d)
	}
	if cfg.LibraryFirst {
		// 虚拟库排最前 → 飞牛本地媒体库全部往后排
		filtered = append(inject, filtered...)
	} else {
		filtered = append(filtered, inject...)
	}
	if fmt.Sprint(doc["code"]) != "0" {
		doc["code"] = json.Number("0")
		doc["msg"] = ""
	}
	delete(doc, "message")
	doc["data"] = filtered
	ovWriteJSON(w, doc)
}

// ovHandleMediaDBSum GET/POST /v/api/v1/mediadb/sum：媒体库计数（{guid:数量} 映射）。
// 手机端打开媒体库首页会按该计数决定是否显示虚拟库卡片/统计，缺了会被当成空库。
// 官方 upstream 失败时用空计数兜底（code=0），仍返回虚拟库计数，不影响本地库使用。
func (o *onlineVideo) ovHandleMediaDBSum(w http.ResponseWriter, r *http.Request) {
	cfg := o.snapshotConfig()
	if !cfg.LibraryEnabled {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		o.forward(w, r, body)
		return
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if len(body) == 0 && r.Method == "POST" {
		body = []byte("{}")
	}
	cli := o.upstreamClient()
	up := o.ovFetchUpstreamBody(cli, r, body)

	doc := map[string]any{}
	data := map[string]any{}
	if up != nil && up.err == nil && up.status == 200 && len(up.body) > 0 {
		dec := json.NewDecoder(bytes.NewReader(up.body))
		dec.UseNumber()
		var d map[string]any
		if dec.Decode(&d) == nil {
			if m, ok := d["data"].(map[string]any); ok {
				data = m
			}
			doc = d
		}
	}
	if len(doc) == 0 || fmt.Sprint(doc["code"]) != "0" {
		doc = map[string]any{"code": json.Number("0"), "msg": ""}
	}
	// 注入虚拟库计数（媒体库列表与计数保持同一套可见性语义）
	data[ovLibGUID] = len(ovLibCategories())
	if cfg.HugeLibraryEnabled {
		for _, lib := range ovHugeLibs {
			n := 1 // 索引尚未建立时给最小非零值，避免手机端把海量库当成空库隐藏
			if idx := ovFineIndexPeek(); idx != nil {
				if k := len(ovFineInfosForLib(idx, lib.Key)); k > 0 {
					n = k
				}
			}
			data[lib.GUID] = n
		}
	}
	doc["data"] = data
	if v, ok := doc["message"]; ok && v != nil {
		delete(doc, "message")
	}
	ovWriteJSON(w, doc)
}

// ovHandleMdbDetail GET /v/api/v1/mdb/{guid}（虚拟库/分类/海量库/细分类）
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
	if lib, ok := ovHugeLibByGUID(guid); ok {
		if !o.snapshotConfig().HugeLibraryEnabled {
			overJSONError(w, "此媒体库不存在")
			return
		}
		ovWriteJSON(w, map[string]any{"code": 0, "msg": "", "data": ovBuildLibMdbDetail(lib.GUID, lib.Title)})
		return
	}
	if _, name, ok := ovParseFineGUID(guid); ok {
		if !o.snapshotConfig().HugeLibraryEnabled {
			overJSONError(w, "此媒体库不存在")
			return
		}
		ovWriteJSON(w, map[string]any{"code": 0, "msg": "", "data": ovBuildLibMdbDetail(guid, name)})
		return
	}
	overJSONError(w, "此媒体库不存在")
}

// ovHandleLibItem GET /v/api/v1/item/{libGuid|catGuid|hugeGuid|fineGuid}
func (o *onlineVideo) ovHandleLibItem(w http.ResponseWriter, r *http.Request, guid string) {
	if guid == ovLibGUID {
		ovWriteJSON(w, map[string]any{"code": 0, "msg": "", "data": ovBuildLibRootItem()})
		return
	}
	if cat, ok := ovLibCatByGUID(guid); ok {
		ovWriteJSON(w, map[string]any{"code": 0, "msg": "", "data": ovBuildCatDetailItem(cat)})
		return
	}
	if lib, ok := ovHugeLibByGUID(guid); ok {
		if !o.snapshotConfig().HugeLibraryEnabled {
			overJSONError(w, "在线媒体库节点不存在")
			return
		}
		ovWriteJSON(w, map[string]any{"code": 0, "msg": "", "data": ovBuildHugeRootItem(lib)})
		return
	}
	if catKey, name, ok := ovParseFineGUID(guid); ok {
		lib, has := ovHugeLibByKey(catKey)
		if !has || !o.snapshotConfig().HugeLibraryEnabled {
			overJSONError(w, "在线媒体库节点不存在")
			return
		}
		ovWriteJSON(w, map[string]any{"code": 0, "msg": "", "data": ovBuildFineCatDetailItem(lib, guid, name)})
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
	return ovIsLibGUIDValue(v) || ovIsOnlineGUID(v)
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
		if ovIsLibGUIDValue(v) {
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
	if rows == nil {
		rows = []any{}
	}
	ovWriteJSON(w, map[string]any{"code": 0, "msg": "", "data": map[string]any{
		"mdb_name": mdbName, "mdb_category": "Mix", "top_dir": "", "dir": "",
		"total": total, "list": rows, "jump_list": []any{},
	}})
}

// ---------- 手机端片单批量（App 对片单节点不滚动翻页） ----------
//
// 手机原生 App（Android/iOS）打开「片单」类目录节点（6 个分类 / 海量细分类）时，
// 只发一次 page=1 的 item/list，之后滑动到底也不会发 page=2（实测与 fnmedia-ext
// 的 #127 一致）——只按一页 22~30 条返回时海报墙就只显示 30 个左右。
// 处理：手机端首屏一次给一大批（ovMobileBatchSize），给不够也先返回已有的；
// 同一设备对同一节点再次 page=1（下拉刷新）视为换批，游标推进返回下一批，
// 滑完/到底后自动回到第一批。Web/TV 仍按原有分页逻辑，不受影响。

const (
	ovMobileBatchSize  = 300             // 手机端单次返回上限
	ovMobileBatchTTL   = 5 * time.Minute // 批次游标有效期（超时视为重新进入）
	ovMobileFillBudget = 3 * time.Second // 手机端首屏同步填充预算（App 对等待敏感，先给已到达的一大页）
	ovMobileQuickMin   = 80              // 窗口已有这么多条时直接秒回，不再抓取
	ovMobCursorCap     = 200             // 游标表上限
)

type ovMobCursor struct {
	next int
	at   time.Time
}

var (
	ovMobMu      sync.Mutex
	ovMobCursors = map[string]*ovMobCursor{}
)

// ovIsMobileClient 是否手机原生端（Android/iOS/鸿蒙等 Flutter 客户端）。
// 手机浏览器（Mozilla + WebKit/Chrome/Safari）属 Web 端，返回 false；
// TV/盒子（com.trim.tv / tvos 等）走原来的分页逻辑，也返回 false。
func ovIsMobileClient(r *http.Request) bool {
	if r == nil {
		return false
	}
	ua := strings.ToLower(strings.TrimSpace(r.Header.Get("User-Agent")))
	if ua == "" {
		return false
	}
	if strings.Contains(ua, "com.trim.tv") || strings.Contains(ua, "com.fn.tv") ||
		strings.Contains(ua, "tvos") || strings.HasPrefix(ua, "fntv/") {
		return false
	}
	if strings.Contains(ua, "mozilla") && (strings.Contains(ua, "applewebkit") ||
		strings.Contains(ua, "chrome") || strings.Contains(ua, "safari") || strings.Contains(ua, "firefox")) {
		return false
	}
	for _, k := range []string{
		"com.trim.media.ios", "com.trim.app.ios", "iphone", "ipad",
		"dalvik", "okhttp", "android", "dart/", "flutter/",
		"com.trim.media.ohar", "openharmony", "harmonyos",
	} {
		if strings.Contains(ua, k) {
			return true
		}
	}
	return false
}

// ovMobBatchKey 批次游标键：设备 IP + UA 前缀 + 节点 guid（不同设备互不影响）
func ovMobBatchKey(r *http.Request, target string) string {
	ip := ""
	if r != nil {
		if xf := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xf != "" {
			ip = strings.TrimSpace(strings.Split(xf, ",")[0])
		}
		if ip == "" {
			ip = strings.TrimSpace(r.Header.Get("X-Real-IP"))
		}
		if ip == "" {
			ip = r.RemoteAddr
		}
		if h, _, err := net.SplitHostPort(ip); err == nil {
			ip = h
		}
		ua := r.Header.Get("User-Agent")
		if len(ua) > 48 {
			ua = ua[:48]
		}
		return ip + "|" + ua + "|" + target
	}
	return target
}

// ovMobBatchNext 当前节点已给到的偏移（同一设备 5 分钟内有效）
func ovMobBatchNext(r *http.Request, target string) int {
	key := ovMobBatchKey(r, target)
	ovMobMu.Lock()
	defer ovMobMu.Unlock()
	if c := ovMobCursors[key]; c != nil && time.Since(c.at) < ovMobileBatchTTL {
		return c.next
	}
	return 0
}

// ovMobBatchCommit 记录下一批起始偏移
func ovMobBatchCommit(r *http.Request, target string, next int) {
	key := ovMobBatchKey(r, target)
	ovMobMu.Lock()
	defer ovMobMu.Unlock()
	if len(ovMobCursors) >= ovMobCursorCap {
		now := time.Now()
		for k, c := range ovMobCursors {
			if now.Sub(c.at) > ovMobileBatchTTL {
				delete(ovMobCursors, k)
			}
		}
		if len(ovMobCursors) >= ovMobCursorCap {
			ovMobCursors = map[string]*ovMobCursor{}
		}
	}
	ovMobCursors[key] = &ovMobCursor{next: next, at: time.Now()}
}

// ovResetMobBatch 清空批次游标（测试用）
func ovResetMobBatch() {
	ovMobMu.Lock()
	ovMobCursors = map[string]*ovMobCursor{}
	ovMobMu.Unlock()
}

// ovHandleFineListMob 手机端海量细分类片单：一次给一大批，重复请求换下一批
func (o *onlineVideo) ovHandleFineListMob(w http.ResponseWriter, r *http.Request, catKey, name string) {
	if _, ok := ovHugeLibByKey(catKey); !ok || !o.snapshotConfig().HugeLibraryEnabled {
		ovWriteItemList(w, name, 0, []any{})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	idx := o.ovFineIndexCached(ctx)
	fk := catKey + "|" + name
	routes := o.ovRoutesFine(idx, fk)
	if len(routes) == 0 {
		ovWriteItemList(w, name, 0, []any{})
		return
	}
	guid := ovFineGUID(catKey, name)
	start := ovMobBatchNext(r, guid)
	size := ovMobileBatchSize
	wkey := "fine|" + fk
	rowsT, total, okPeek := ovWinPeekRange(wkey, start, size)
	if !okPeek || len(rowsT) < ovMobileQuickMin {
		rowsT, total = o.ovWinGetBudget(ctx, wkey, routes, nil, start, size, ovMobileFillBudget)
	}
	if len(rowsT) == 0 && start > 0 {
		start = 0
		rowsT, total = o.ovWinGetBudget(ctx, wkey, routes, nil, 0, size, ovMobileFillBudget)
	}
	ovMobBatchCommit(r, guid, start+len(rowsT))
	rows := make([]any, 0, len(rowsT))
	for _, t := range rowsT {
		rows = append(rows, ovBuildLibTitleCardFor(t, guid, name))
	}
	ovWriteItemList(w, name, total, rows)
}

// ovHandleCatListMob 手机端 6 个分类片单：一次给一大批，重复请求换下一批
func (o *onlineVideo) ovHandleCatListMob(w http.ResponseWriter, r *http.Request, cat ovLibCategory) {
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	start := ovMobBatchNext(r, cat.GUID)
	size := ovMobileBatchSize
	var titles []*ovTitle
	var total int
	if o.libHook != nil {
		// 测试注入：按批次切片返回
		all, tot := o.libHook(ctx, cat.Key)
		total = len(all)
		if tot > total {
			total = tot
		}
		lo := start
		if lo > len(all) {
			lo = len(all)
		}
		hi := lo + size
		if hi > len(all) {
			hi = len(all)
		}
		titles = all[lo:hi]
		if len(titles) == 0 && start > 0 {
			start = 0
			hi = size
			if hi > len(all) {
				hi = len(all)
			}
			titles = all[:hi]
		}
	} else {
		// 窗口已有足够多的条目时直接秒回（避免每次打开板块都等一轮抓取）
		if pv, pt, ok := ovWinPeekRange("cat|"+cat.Key, start, size); ok && len(pv) >= ovMobileQuickMin {
			titles, total = pv, pt
		} else {
			titles, total = o.ovCatPageBudget(ctx, cat.Key, start, size, ovMobileFillBudget)
		}
		if len(titles) == 0 && start > 0 {
			start = 0
			titles, total = o.ovCatPageBudget(ctx, cat.Key, 0, size, ovMobileFillBudget)
		}
	}
	ovMobBatchCommit(r, cat.GUID, start+len(titles))
	rows := make([]any, 0, len(titles))
	for _, t := range titles {
		rows = append(rows, ovBuildLibTitleCard(t, cat))
	}
	ovWriteItemList(w, cat.Title, total, rows)
}

// ovCatPage 原有 6 分类目录的翻页（翻页窗口引擎；分类路由缺失时退回最新流并按分类过滤）
func (o *onlineVideo) ovCatPage(ctx context.Context, catKey string, offset, size int) ([]*ovTitle, int) {
	return o.ovCatPageBudget(ctx, catKey, offset, size, ovHugeBudget)
}

func (o *onlineVideo) ovCatPageBudget(ctx context.Context, catKey string, offset, size int, budget time.Duration) ([]*ovTitle, int) {
	idx := o.ovFineIndexCached(ctx)
	routes := o.ovRoutesCoarse(idx, catKey)
	if len(routes) == 0 {
		if catKey == "latest" {
			return nil, 0
		}
		fallback := o.ovRoutesCoarse(idx, "latest")
		if len(fallback) == 0 {
			return nil, 0
		}
		filter := func(t *ovTitle) bool { return ovCoarseKey(t.TypeName) == catKey }
		return o.ovWinGetBudget(ctx, "cat|"+catKey+"|fb", fallback, filter, offset, size, budget)
	}
	return o.ovWinGetBudget(ctx, "cat|"+catKey, routes, nil, offset, size, budget)
}

// ovHandleHugeRootList 海量库根：细分类目录卡（分页）
func (o *onlineVideo) ovHandleHugeRootList(w http.ResponseWriter, r *http.Request, lib ovHugeLib, offset, pageSize int) {
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	idx := o.ovFineIndexCached(ctx)
	fines := ovFineInfosForLib(idx, lib.Key)
	total := len(fines)
	if offset > total {
		offset = total
	}
	end := offset + pageSize
	if end > total {
		end = total
	}
	rows := make([]any, 0, end-offset)
	for _, f := range fines[offset:end] {
		rows = append(rows, ovBuildFineCatCard(lib, f))
	}
	ovWriteItemList(w, lib.Title, total, rows)
}

// ovHandleFineList 海量库细分类片单（分页深翻）
func (o *onlineVideo) ovHandleFineList(w http.ResponseWriter, r *http.Request, catKey, name string, offset, pageSize int) {
	if _, ok := ovHugeLibByKey(catKey); !ok || !o.snapshotConfig().HugeLibraryEnabled {
		ovWriteItemList(w, name, 0, []any{})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	idx := o.ovFineIndexCached(ctx)
	fk := catKey + "|" + name
	routes := o.ovRoutesFine(idx, fk)
	if len(routes) == 0 {
		ovWriteItemList(w, name, 0, []any{})
		return
	}
	rowsT, total := o.ovWinGet(ctx, "fine|"+fk, routes, nil, offset, pageSize)
	rows := make([]any, 0, len(rowsT))
	for _, t := range rowsT {
		rows = append(rows, ovBuildLibTitleCardFor(t, ovFineGUID(catKey, name), name))
	}
	ovWriteItemList(w, name, total, rows)
}

// ovHandleItemList POST /v/api/v1/item/list：虚拟库根 → 分类目录；分类/细分类 → 在线片单
func (o *onlineVideo) ovHandleItemList(w http.ResponseWriter, r *http.Request, body []byte, target string) {
	offset, pageSize := ovItemListPage(body)
	if pageSize <= 0 {
		pageSize = 22
	}
	if target == ovLibGUID {
		cats := ovLibCategories()
		rows := make([]any, 0, len(cats))
		for _, c := range cats {
			rows = append(rows, ovBuildCatCard(c))
		}
		ovWriteItemList(w, ovLibTitle, len(rows), rows)
		return
	}
	if lib, ok := ovHugeLibByGUID(target); ok {
		if !o.snapshotConfig().HugeLibraryEnabled {
			ovWriteItemList(w, lib.Title, 0, []any{})
			return
		}
		o.ovHandleHugeRootList(w, r, lib, offset, pageSize)
		return
	}
	if catKey, name, ok := ovParseFineGUID(target); ok {
		if ovIsMobileClient(r) && offset == 0 {
			// 手机端 App 不会翻页：一次给一大批（重复请求换下一批）
			o.ovHandleFineListMob(w, r, catKey, name)
		} else {
			o.ovHandleFineList(w, r, catKey, name, offset, pageSize)
		}
		return
	}
	cat, ok := ovLibCatByGUID(target)
	if !ok {
		o.forward(w, r, body)
		return
	}
	// 手机端片单节点：App 只发一次 page=1，一次给一大批（重复请求换下一批）
	if ovIsMobileClient(r) && offset == 0 {
		o.ovHandleCatListMob(w, r, cat)
		return
	}
	// 测试注入：直接返回给定片单
	if o.libHook != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 16*time.Second)
		defer cancel()
		titles, total := o.libHook(ctx, cat.Key)
		if offset < 0 {
			offset = 0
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
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	titles, total := o.ovCatPage(ctx, cat.Key, offset, pageSize)
	rows := make([]any, 0, len(titles))
	for _, t := range titles {
		rows = append(rows, ovBuildLibTitleCard(t, cat))
	}
	ovWriteItemList(w, cat.Title, total, rows)
}
