package main

// 在线视频：飞牛影视协议代理（v1.3.146）
//
// 接管 /var/run/trim_media.sock 后只拦截扩展所需接口，其余原样透传官方后端：
//   GET  /v/api/v1/search/list          官方本地结果 + 在线卡片（onlineFirst 时在线在前，本地媒体库往后排）
//   GET  /v/api/v1/item/{guid}          在线影片详情
//   GET  /v/api/v1/season/list/{guid}   在线剧集的季
//   GET  /v/api/v1/episode/list/{guid}  在线剧集的集
//   GET/POST /v/api/v1/stream/list      在线流清单
//   POST /v/api/v1/play/info            在线播放信息（media_guid/video_guid）
//   POST /v/api/v1/play/play            在线起播（返回 play_link 与 wrapper）
//   POST /v/api/v1/stream               在线播放流（返回 file_stream/video_stream/play_link）
//   GET  /v/api/v1/media/range/{mg}     原生端取流（Range 代理）
//   GET  /v/media/online/{mg}/main.m3u8 HLS 播放列表（分片/密钥地址改写为本代理）
//   GET  /v/media/online/{mg}/direct    直链（MP4）流代理，支持 Range
//   GET  /v/media/online/{mg}/proxy?u=  HLS 分片 / 子清单 / 密钥通用代理（u = base64url 绝对地址）
//   GET  /v/api/v1/sys/img/online/{tok} 在线海报代理（tok = base64url 图片地址）
//
// 所有在线 guid 以 ovt_/ovs_/ove_/ovm_/ovv_ 开头，与官方 guid 不冲突；无法识别为
// 在线 guid 的请求一律透传。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ovSSE 是否流式（大文件/分片）
const ovOnlinePrefix = "/v/media/online"

// ServeHTTP 飞牛影视代理总入口
func (o *onlineVideo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if rec := recover(); rec != nil {
			http.Error(w, "代理内部错误", 500)
		}
	}()
	p := r.URL.Path
	isGet := r.Method == "GET" || r.Method == "HEAD"

	switch {
	case p == "/_xbox/online-video/healthz":
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true,"service":"xbox-online-video"}`)

	case p == "/v/api/v1/search/list" && r.Method == "GET":
		o.handleSearch(w, r)

	case strings.HasSuffix(p, "/tag/list"):
		// 虚拟库/虚拟影片的筛选条：官方后端不认识虚拟 guid 会回错误信封，客户端整页
		// 「加载失败/网络异常」且不再请求 item/list；本地回空筛选条（v1.3.149）
		body, _ := io.ReadAll(io.LimitReader(r.Body, 16<<10))
		if ovRequestHasVirtualGUID(r, body) {
			ovWriteJSON(w, map[string]any{"code": 0, "msg": "", "data": map[string]any{"genres": []any{}, "locate": []any{}}})
		} else {
			o.forward(w, r, body)
		}

	case p == "/v/api/v1/mediadb/list":
		// 媒体库列表：注入「📡 在线影视」虚拟库（本地媒体库往后排）
		o.ovHandleMediaDBList(w, r)

	case p == "/v/api/v1/mediadb/sum":
		// 媒体库计数：补上虚拟库计数，否则手机端按计数找卡片会落空
		o.ovHandleMediaDBSum(w, r)

	case p == "/v/api/v1/media/p" && r.Method == "POST":
		// 手机原生播放器的媒体控制（media.quit / media.resetQuality 等）：
		// 在线 playLink 由本代理自己处理，直接回成功，避免透传官方报不存在
		body, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		var in struct {
			PlayLink string `json:"playLink"`
			Req      string `json:"req"`
			Reqid    any    `json:"reqid"`
		}
		if json.Unmarshal(body, &in) == nil && ovIsOnlinePlayLink(in.PlayLink, in.Req) {
			ovWriteJSON(w, map[string]any{"code": 0, "msg": "", "data": map[string]any{
				"reqid": in.Reqid, "result": "succ",
			}})
			return
		}
		o.forward(w, r, body)

	case strings.HasPrefix(p, "/v/api/v1/mdb/"):
		// App/Web 打开媒体库前的库存在校验
		guid := strings.TrimSpace(strings.TrimPrefix(p, "/v/api/v1/mdb/"))
		if ovIsLibGUIDValue(guid) {
			o.ovHandleMdbDetail(w, r, guid)
		} else {
			o.forward(w, r, nil)
		}

	case p == "/v/api/v1/item/list" || strings.HasPrefix(p, "/v/api/v1/item/list/"):
		// 库目录浏览：虚拟库根 → 分类目录；分类 → 在线片单；其它原样透传。
		// 兼容三种客户端传参：JSON 体（App/Web POST）、query 参数、路径后缀 /item/list/{guid}
		body, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		tgt := ovItemListTarget(body)
		if tgt == "" {
			q := r.URL.Query()
			for _, k := range []string{"parent_guid", "ancestor_guid", "guid", "lib_guid", "library_guid"} {
				if ovIsVirtualGUIDValue(q.Get(k)) {
					tgt = strings.TrimSpace(q.Get(k))
					break
				}
			}
			if tgt == "" && strings.HasPrefix(p, "/v/api/v1/item/list/") {
				sub := strings.TrimPrefix(p, "/v/api/v1/item/list/")
				if ovIsVirtualGUIDValue(sub) {
					tgt = sub
				}
			}
			if tgt != "" && len(body) == 0 {
				m := map[string]any{"parent_guid": tgt}
				for _, k := range []string{"page", "page_size", "offset"} {
					if v := q.Get(k); v != "" {
						m[k] = v
					}
				}
				if b, err := json.Marshal(m); err == nil {
					body = b
				}
			}
		}
		if tgt != "" {
			o.ovHandleItemList(w, r, body, tgt)
		} else {
			o.forward(w, r, body)
		}

	case strings.HasPrefix(p, "/v/api/v1/item/") && isGet:
		guid := strings.TrimPrefix(p, "/v/api/v1/item/")
		if ovIsOnlineGUID(guid) {
			o.handleItem(w, r, guid)
		} else if ovIsLibGUIDValue(guid) {
			o.ovHandleLibItem(w, r, guid)
		} else {
			o.forward(w, r, nil)
		}

	case strings.HasPrefix(p, "/v/api/v1/season/list/") && isGet:
		guid := strings.TrimPrefix(p, "/v/api/v1/season/list/")
		if ovIsOnlineGUID(guid) {
			o.handleSeasonList(w, r, guid)
		} else {
			o.forward(w, r, nil)
		}

	case strings.HasPrefix(p, "/v/api/v1/episode/list/") && isGet:
		guid := strings.TrimPrefix(p, "/v/api/v1/episode/list/")
		if ovIsOnlineGUID(guid) {
			o.handleEpisodeList(w, r, guid)
		} else {
			o.forward(w, r, nil)
		}

	case (p == "/v/api/v1/stream/list" || strings.HasPrefix(p, "/v/api/v1/stream/list/")):
		guid := strings.TrimPrefix(p, "/v/api/v1/stream/list/")
		body, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		if guid == "" {
			guid = ovGUIDFromBody(body, "media_guid", "item_guid", "video_guid", "guid")
		}
		if ovIsOnlineGUID(guid) {
			o.handleStreamList(w, r, guid)
		} else {
			o.forward(w, r, body)
		}

	case p == "/v/api/v1/play/info" && r.Method == "POST":
		body, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		guid := ovGUIDFromRequest(r, body, "item_guid", "media_guid", "guid")
		if ovIsOnlineGUID(guid) {
			o.handlePlayInfo(w, r, guid)
		} else {
			o.forward(w, r, body)
		}

	case p == "/v/api/v1/play/play" && r.Method == "POST":
		body, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		mg := ovGUIDFromRequest(r, body, "media_guid", "guid", "video_guid")
		if ovIsOnlineGUID(mg) {
			o.handlePlayPlay(w, r, body, mg)
		} else {
			o.forward(w, r, body)
		}

	case p == "/v/api/v1/stream" && r.Method == "POST":
		body, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		mg := ovGUIDFromRequest(r, body, "media_guid", "guid", "video_guid")
		if ovIsOnlineGUID(mg) {
			o.handleStreamPost(w, r, body, mg)
		} else {
			o.forward(w, r, body)
		}

	case strings.HasPrefix(p, "/v/api/v1/media/range/") && isGet:
		mg := strings.TrimPrefix(p, "/v/api/v1/media/range/")
		if ovIsOnlineGUID(mg) {
			o.ovServeDirect(w, r, mg)
		} else {
			o.forward(w, r, nil)
		}

	case strings.HasPrefix(p, "/v/media/online/"):
		o.handleMediaOnline(w, r)

	case strings.HasPrefix(p, "/v/api/v1/sys/img/") && strings.Contains(p, "/online/"):
		// 在线海报：手机原生客户端（Android/iOS）会把相对海报路径再套一层
		// /v/api/v1/sys/img/ 前缀（双拼路径），这里统一从最后一个 /online/ 解析令牌
		o.serveOnlineImage(w, r)

	default:
		o.forward(w, r, nil)
	}
}

// ---------- 透传上游 ----------

// upstreamClient 当前上游客户端（未接管时 nil）
func (o *onlineVideo) upstreamClient() *http.Client {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.upstreamCli
}

// forward 原样转发到官方飞牛影视后端（body 非 nil 时替换请求体）
func (o *onlineVideo) forward(w http.ResponseWriter, r *http.Request, body []byte) {
	cli := o.upstreamClient()
	if cli == nil {
		http.Error(w, "飞牛影视上游不可用", 502)
		return
	}
	u := *r.URL
	u.Scheme = "http"
	u.Host = "localhost"
	var rd io.Reader = r.Body
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, u.String(), rd)
	if err != nil {
		http.Error(w, "构造上游请求失败", 500)
		return
	}
	req.Header = http.Header{}
	omCopyHeaders(req.Header, r.Header)
	if body != nil {
		req.ContentLength = int64(len(body))
		req.Header.Set("Content-Length", strconv.Itoa(len(body)))
	}
	req.Host = r.Host
	if body == nil {
		req.ContentLength = r.ContentLength
	}
	resp, err := cli.Do(req)
	if err != nil {
		http.Error(w, "飞牛影视上游请求失败："+err.Error(), 502)
		return
	}
	defer resp.Body.Close()
	omCopyHeaders(w.Header(), resp.Header, "Content-Length")
	if r.Method == "HEAD" {
		if v := resp.Header.Get("Content-Length"); v != "" {
			w.Header().Set("Content-Length", v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	if r.Method != "HEAD" {
		_, _ = io.Copy(w, resp.Body)
	}
}

// fetchUpstream 读取上游完整响应（用于改写响应体）
func (o *onlineVideo) fetchUpstream(cli *http.Client, r *http.Request) *omUpstreamResp {
	if cli == nil {
		return &omUpstreamResp{err: fmt.Errorf("上游不可用")}
	}
	u := *r.URL
	u.Scheme = "http"
	u.Host = "localhost"
	req, err := http.NewRequestWithContext(r.Context(), r.Method, u.String(), nil)
	if err != nil {
		return &omUpstreamResp{err: err}
	}
	req.Header = http.Header{}
	omCopyHeaders(req.Header, r.Header, "Accept-Encoding", "Content-Length")
	req.Host = r.Host
	resp, err := cli.Do(req)
	if err != nil {
		return &omUpstreamResp{err: err}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return &omUpstreamResp{err: err}
	}
	return &omUpstreamResp{status: resp.StatusCode, hdr: resp.Header.Clone(), body: body}
}

// ovGUIDFromBody 从请求 JSON 体取 guid 字段（按优先级）
func ovGUIDFromBody(body []byte, keys ...string) string {
	if len(body) == 0 {
		return ""
	}
	var m map[string]any
	if json.Unmarshal(body, &m) != nil {
		return ""
	}
	for _, k := range keys {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// ovGUIDFromRequest 从 JSON 体取 guid；体里没有时从 URL query 兜底（新版 App 有走 query 的）
func ovGUIDFromRequest(r *http.Request, body []byte, keys ...string) string {
	if g := ovGUIDFromBody(body, keys...); g != "" {
		return g
	}
	if r == nil {
		return ""
	}
	q := r.URL.Query()
	for _, k := range keys {
		if v := strings.TrimSpace(q.Get(k)); v != "" {
			return v
		}
	}
	return ""
}

// ovIsOnlinePlayLink 是否为在线视频的播放链接/媒体控制请求
func ovIsOnlinePlayLink(playLink, req string) bool {
	pl := strings.TrimSpace(playLink)
	if strings.HasPrefix(pl, ovOnlinePrefix+"/") || strings.Contains(pl, ovOnlinePrefix+"/") {
		return true
	}
	return strings.HasPrefix(strings.TrimSpace(req), "media.")
}

// ovWriteJSON 写 JSON 响应
func ovWriteJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

// ---------- 搜索注入 ----------

// handleSearch GET /v/api/v1/search/list?q=xxx：官方本地结果 + 在线卡片
func (o *onlineVideo) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	cli := o.upstreamClient()
	upCh := make(chan *omUpstreamResp, 1)
	go func() { upCh <- o.fetchUpstream(cli, r) }()
	var online []*ovTitle
	if q != "" {
		if o.searchHook != nil {
			online = o.searchHook(r.Context(), q)
		} else {
			online = o.searchOnline(r.Context(), q)
		}
	}
	up := <-upCh

	var doc map[string]any
	if up.err == nil && up.status == 200 && len(up.body) > 0 {
		dec := json.NewDecoder(bytes.NewReader(up.body))
		dec.UseNumber()
		var d map[string]any
		if dec.Decode(&d) == nil {
			doc = d
		}
	}
	if doc == nil {
		if len(online) == 0 {
			// 无在线结果：原样返回上游（含错误）
			if up.err != nil {
				http.Error(w, "飞牛影视上游请求失败："+up.err.Error(), 502)
			} else {
				omCopyHeaders(w.Header(), up.hdr)
				w.WriteHeader(up.status)
				_, _ = w.Write(up.body)
			}
			return
		}
		doc = map[string]any{"code": json.Number("0"), "msg": ""}
	}
	if len(online) == 0 {
		// 无在线结果：原样透传上游响应（本地媒体库/错误信息保持官方原样）
		if up.err != nil {
			http.Error(w, "飞牛影视上游请求失败："+up.err.Error(), 502)
			return
		}
		omCopyHeaders(w.Header(), up.hdr)
		w.WriteHeader(up.status)
		_, _ = w.Write(up.body)
		return
	}
	local, _ := doc["data"].([]any)
	cfg := o.snapshotConfig()
	var cards []any
	for _, t := range online {
		cards = append(cards, ovBuildSearchCard(t))
	}
	merged := make([]any, 0, len(local)+len(cards))
	if cfg.OnlineFirst {
		// 在线资源前排，官方本地媒体库往后排
		merged = append(merged, cards...)
		merged = append(merged, local...)
	} else {
		merged = append(merged, local...)
		merged = append(merged, cards...)
	}
	// 上游返回非 0 但已有在线结果时归一化为成功，避免客户端丢弃整个列表
	if fmt.Sprint(doc["code"]) != "0" && len(cards) > 0 {
		doc["code"] = json.Number("0")
		doc["msg"] = ""
	}
	doc["data"] = merged
	if up.err == nil && up.hdr != nil {
		omCopyHeaders(w.Header(), up.hdr, "Content-Length", "Content-Encoding")
	}
	if len(cards) > 0 {
		o.mu.Lock()
		o.stats.Search++
		o.stats.Merged += int64(len(cards))
		o.mu.Unlock()
	}
	ovWriteJSON(w, doc)
}

// ovPosterPath 把外链海报包装为代理路径（无海报返回空串）
func ovPosterPath(poster string) string {
	poster = strings.TrimSpace(poster)
	if poster == "" {
		return ""
	}
	if !strings.HasPrefix(poster, "http://") && !strings.HasPrefix(poster, "https://") {
		if strings.HasPrefix(poster, "//") {
			poster = "https:" + poster
		} else {
			poster = "https://" + strings.TrimPrefix(poster, "/")
		}
	}
	return "/v/api/v1/sys/img/online/" + base64.RawURLEncoding.EncodeToString([]byte(poster))
}

// ovVoteStr 评分按官方契约输出字符串（严格客户端 Flutter 模型只认字符串；
// Web 端官方 schema 同样是字符串，默认 "0"）。
func ovVoteStr(score float64) string {
	if score <= 0 {
		return "0"
	}
	return strconv.FormatFloat(score, 'f', -1, 64)
}

// ovDateStr 年份/日期规范化为 yyyy-MM-dd（TV 严格模型解析 DateTime 要求完整日期；
// 无法识别一律空串，避免 "0"/纯年份原样下发导致整页解析失败）。
func ovDateStr(v string) string {
	s := strings.TrimSpace(v)
	if s == "" || s == "0" || strings.EqualFold(s, "null") || s == "-" {
		return ""
	}
	if len(s) >= 10 && s[4] == '-' && s[7] == '-' {
		return s[:10]
	}
	if len(s) == 7 && s[4] == '-' {
		return s + "-01"
	}
	if len(s) == 4 {
		digits := true
		for _, r := range s {
			if r < '0' || r > '9' {
				digits = false
				break
			}
		}
		if digits {
			return s + "-01-01"
		}
	}
	return ""
}

// ovBuildSearchCard 构造飞牛影视搜索结果卡片（字段与官方 VO 对齐）
func ovBuildSearchCard(t *ovTitle) map[string]any {
	guid := ovTitleGUID(t.SourceID, t.VodID)
	title := "【在线】" + t.Name
	if t.Remarks != "" {
		title += " ·" + t.Remarks
	}
	typ := t.Type
	if typ == "" {
		typ = "Movie"
	}
	nep := ovMaxEpisodes(t)
	if typ == "TV" {
		if nep <= 0 {
			nep = 1
		}
	} else {
		nep = 1
	}
	seasons := 0
	if typ == "TV" {
		seasons = 1
	}
	seasonNo := 0
	if typ == "TV" {
		seasonNo = 1
	}
	poster := ovPosterPath(t.Poster)
	return map[string]any{
		"guid":                     guid,
		"video_guid":               ovVideoGUID("t", t.SourceID, t.VodID, 0, 0),
		"path":                     "",
		"runtime":                  0,
		"lan":                      "zh-CN",
		"imdb_id":                  "",
		"trim_id":                  "",
		"tv_title":                 "",
		"parent_guid":              "",
		"parent_title":             "",
		"title":                    title,
		"type":                     typ,
		"genres":                   []any{},
		"poster":                   poster,
		"posters":                  poster,
		"backdrops":                poster,
		"poster_width":             0,
		"poster_height":            0,
		"is_favorite":              0,
		"watched":                  0,
		"watched_ts":               0,
		"vote_average":             ovVoteStr(t.Score),
		"media_stream":             map[string]any{"resolutions": nil, "audio_type": nil, "color_range_type": nil},
		"release_date":             ovDateStr(t.Year),
		"season_number":            seasonNo,
		"episode_number":           0,
		"air_date":                 ovDateStr(t.Year),
		"number_of_seasons":        seasons,
		"number_of_episodes":       nep,
		"local_number_of_seasons":  0,
		"local_number_of_episodes": 0,
		"status":                   "在线",
		"overview":                 ovTruncateRunes(t.Overview, 500),
		"ancestor_guid":            "",
		"ancestor_name":            "🌐在线影视",
		"ancestor_category":        typ,
		"ts":                       0,
		"duration":                 0,
		"single_child_guid":        "",
		"file_name":                "",
	}
}

// ovTruncateRunes 按字符截断
func ovTruncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// ---------- 详情 / 季 / 集 ----------

// ovResolveTitleCtx 从任意在线 guid 解析出影片标题与可选集（line/ep）
func (o *onlineVideo) ovResolveTitleCtx(ctx context.Context, guid string) (t *ovTitle, kind string, line, ep int) {
	switch {
	case strings.HasPrefix(guid, "ovt_"):
		if src, vod, ok := ovParseTitleGUID(guid); ok {
			return o.ensureTitle(ctx, src, vod), "title", 0, 0
		}
	case strings.HasPrefix(guid, "ovs_"):
		if src, vod, _, ok := ovParseSeasonGUID(guid); ok {
			return o.ensureTitle(ctx, src, vod), "season", 0, 0
		}
	case strings.HasPrefix(guid, "ove_"):
		if src, vod, l, e, ok := ovParseEpisodeGUID(guid); ok {
			return o.ensureTitle(ctx, src, vod), "episode", l, e
		}
	case strings.HasPrefix(guid, "ovm_"), strings.HasPrefix(guid, "ovv_"):
		if k, src, vod, l, e, ok := ovParseMediaGUID(guid); ok {
			if k == "e" {
				return o.ensureTitle(ctx, src, vod), "episode", l, e
			}
			return o.ensureTitle(ctx, src, vod), "title", 0, 0
		}
	}
	return nil, "", 0, 0
}

// ovBaseItem 官方条目公共字段（与 fnmedia-ext _base_item 对齐）
func ovBaseItem() map[string]any {
	return map[string]any{
		"guid": "", "lan": "zh-CN", "imdb_id": "", "trim_id": "", "tv_title": "",
		"parent_guid": "", "parent_title": "", "title": "", "type": "Episode",
		"poster": "", "posters": "", "backdrops": "", "poster_width": 0, "poster_height": 0, "is_favorite": 0,
		"watched": 0, "is_watched": 0, "watched_ts": 0, "vote_average": "0",
		"media_stream": map[string]any{"resolutions": nil, "audio_type": nil, "color_range_type": nil},
		"release_date": "", "season_number": 1, "episode_number": 0, "air_date": "",
		"number_of_seasons": 0, "number_of_episodes": 0,
		"local_number_of_seasons": 0, "local_number_of_episodes": 0,
		"status": "1", "ancestor_guid": "", "ancestor_name": "🌐在线影视",
		"ancestor_category": "TV", "ts": 0, "duration": 0,
		"single_child_guid": "", "file_name": "", "overview": "", "genres": []any{},
	}
}

// ovSeriesMeta 季/集的系列元数据
func ovSeriesMeta(t *ovTitle) map[string]any {
	poster := ovPosterPath(t.Poster)
	return map[string]any{
		"posters": poster, "backdrops": poster, "overview": ovTruncateRunes(t.Overview, 500),
		"vote_average": ovVoteStr(t.Score), "release_date": ovDateStr(t.Year), "air_date": ovDateStr(t.Year),
		"production_countries": ovAreaList(t.Area), "genres": []any{}, "number_of_seasons": 1,
		"poster": poster,
	}
}

func ovAreaList(area string) []any {
	if strings.TrimSpace(area) == "" {
		return []any{}
	}
	return []any{strings.TrimSpace(area)}
}

// ovDetailItem 在线影片详情（item/{guid}）
func ovDetailItem(t *ovTitle) map[string]any {
	guid := ovTitleGUID(t.SourceID, t.VodID)
	poster := ovPosterPath(t.Poster)
	typ := t.Type
	if typ == "" {
		typ = "Movie"
	}
	nep := ovMaxEpisodes(t)
	if typ == "TV" {
		if nep <= 0 {
			nep = 1
		}
	} else {
		nep = 1
	}
	seasonNo, seasons := 0, 0
	if typ == "TV" {
		seasonNo, seasons = 1, 1
	}
	overview := t.Overview
	if t.Actor != "" {
		overview += "\n\n主演：" + t.Actor
	}
	if t.Director != "" {
		overview += "\n\n导演：" + t.Director
	}
	return map[string]any{
		"guid": guid, "imdb_id": "", "trim_id": "", "tv_title": "", "parent_title": "",
		"title": t.Name, "logos": "", "original_title": "",
		"backdrops": poster, "posters": poster, "poster_width": 0, "poster_height": 0,
		"vote_average": ovVoteStr(t.Score), "genres": []any{}, "content_ratings": "",
		"release_date": ovDateStr(t.Year), "runtime": 0, "production_countries": ovAreaList(t.Area),
		"overview": overview, "is_favorite": 0, "is_watched": 0, "watched_ts": 0,
		"air_date": ovDateStr(t.Year), "season_number": seasonNo, "number_of_seasons": seasons,
		"number_of_episodes": nep, "local_number_of_episodes": 0, "local_number_of_seasons": 0,
		"can_play": 1, "type": typ, "play_error": "", "parent_guid": "",
		"ancestor_guid": "", "ancestor_name": "🌐在线影视", "ancestor_category": typ,
		"play_item_guid": guid, "duration": 0, "logic_type": 0, "status": "在线",
		"media_stream": map[string]any{"resolutions": nil, "audio_type": nil, "color_range_type": nil},
	}
}

// ovSeasonItem 合成季卡（扁平 CMS 剧集：1 季）
func ovSeasonItem(t *ovTitle) map[string]any {
	title := t.Name
	guid := ovSeasonGUID(t.SourceID, t.VodID, 1)
	d := ovBaseItem()
	d["guid"] = guid
	d["type"] = "Season"
	d["title"] = "第 1 季"
	d["parent_guid"] = ovTitleGUID(t.SourceID, t.VodID)
	d["parent_title"] = title
	d["tv_title"] = title
	d["season_number"] = 1
	d["episode_number"] = 0
	d["number_of_episodes"] = 0
	d["can_play"] = nil
	d["ancestor_name"] = "🌐在线影视"
	d["ancestor_category"] = "TV"
	for k, v := range ovSeriesMeta(t) {
		d[k] = v
	}
	return d
}

// ovEpisodeItem 单集卡
func ovEpisodeItem(t *ovTitle, lineIdx, epIdx int) map[string]any {
	line := ovClampLine(t, lineIdx)
	if line == nil || epIdx < 0 || epIdx >= len(line.Episodes) {
		return nil
	}
	ep := line.Episodes[epIdx]
	epGuid := ovEpisodeGUID(t.SourceID, t.VodID, lineIdx, epIdx)
	seasonGuid := ovSeasonGUID(t.SourceID, t.VodID, 1)
	d := ovBaseItem()
	d["guid"] = epGuid
	d["type"] = "Episode"
	d["title"] = ep.Title
	d["parent_guid"] = seasonGuid
	d["parent_title"] = "第 1 季"
	d["tv_title"] = t.Name
	d["season_number"] = 1
	d["episode_number"] = epIdx + 1
	d["number_of_seasons"] = 1
	d["number_of_episodes"] = ovMaxEpisodes(t)
	d["can_play"] = 1
	d["play_item_guid"] = epGuid
	d["play_error"] = ""
	d["poster"] = ovPosterPath(t.Poster)
	d["media_guid"] = ovMediaGUID("e", t.SourceID, t.VodID, lineIdx, epIdx)
	d["video_guid"] = ovVideoGUID("e", t.SourceID, t.VodID, lineIdx, epIdx)
	d["audio_guid"] = ""
	d["subtitle_guid"] = ""
	d["ancestor_name"] = "🌐在线影视"
	d["ancestor_category"] = "TV"
	return d
}

// ovClampLine 取有效线路下标（越界回退默认线路）
func ovClampLine(t *ovTitle, idx int) *ovLine {
	if t == nil || len(t.Lines) == 0 {
		return nil
	}
	if idx < 0 || idx >= len(t.Lines) {
		idx = ovDefaultLine(t)
	}
	return &t.Lines[idx]
}

// handleItem GET /v/api/v1/item/{guid}
func (o *onlineVideo) handleItem(w http.ResponseWriter, r *http.Request, guid string) {
	t, kind, line, ep := o.ovResolveTitleCtx(r.Context(), guid)
	if t == nil {
		overJSONError(w, "在线影片不存在或已过期")
		return
	}
	o.mu.Lock()
	o.stats.Detail++
	o.mu.Unlock()
	var item map[string]any
	switch kind {
	case "episode":
		item = ovEpisodeItem(t, line, ep)
		o.ovPrewarmPlaylist(ovMediaGUID("e", t.SourceID, t.VodID, line, ep))
	case "season":
		item = ovSeasonItem(t)
		o.ovPrewarmFirstEpisode(t)
	default:
		item = ovDetailItem(t)
		// 打开详情页即预热播放清单（早于点击播放，手机端 main.m3u8 直接命中缓存）
		if t.Type == "TV" {
			o.ovPrewarmFirstEpisode(t)
		} else {
			o.ovPrewarmPlaylist(ovMediaGUID("t", t.SourceID, t.VodID, 0, 0))
		}
	}
	if item == nil {
		overJSONError(w, "在线剧集不存在")
		return
	}
	ovWriteJSON(w, map[string]any{"code": 0, "msg": "", "data": item})
}

// overJSONError 在线条目缺失时返回错误信封（不让客户端回退到官方 invalid sign）
func overJSONError(w http.ResponseWriter, msg string) {
	ovWriteJSON(w, map[string]any{"code": -6, "msg": msg, "data": nil})
}

// handleSeasonList GET /v/api/v1/season/list/{guid}
func (o *onlineVideo) handleSeasonList(w http.ResponseWriter, r *http.Request, guid string) {
	t, kind, _, _ := o.ovResolveTitleCtx(r.Context(), guid)
	if t == nil {
		overJSONError(w, "在线影片不存在或已过期")
		return
	}
	o.mu.Lock()
	o.stats.Detail++
	o.mu.Unlock()
	if kind == "title" && t.Type != "TV" {
		// 电影没有季列表（官方也不会请求；请求时返回空数组）
		ovWriteJSON(w, map[string]any{"code": 0, "msg": "", "data": []any{}})
		return
	}
	ovWriteJSON(w, map[string]any{"code": 0, "msg": "", "data": []any{ovSeasonItem(t)}})
	o.ovPrewarmFirstEpisode(t)
}

// handleEpisodeList GET /v/api/v1/episode/list/{guid}
func (o *onlineVideo) handleEpisodeList(w http.ResponseWriter, r *http.Request, guid string) {
	// 允许传入季 guid / 影片 guid / 集 guid
	t, kind, _, _ := o.ovResolveTitleCtx(r.Context(), guid)
	if t == nil {
		overJSONError(w, "在线影片不存在或已过期")
		return
	}
	o.mu.Lock()
	o.stats.Detail++
	o.mu.Unlock()
	lineIdx := ovDefaultLine(t)
	if kind == "episode" {
		_, _, l, _, _ := ovParseEpisodeGUID(guid)
		if l >= 0 && l < len(t.Lines) {
			lineIdx = l
		}
	}
	line := ovClampLine(t, lineIdx)
	if line == nil {
		ovWriteJSON(w, map[string]any{"code": 0, "msg": "", "data": []any{}})
		return
	}
	rows := make([]any, 0, len(line.Episodes))
	for i := range line.Episodes {
		if it := ovEpisodeItem(t, lineIdx, i); it != nil {
			rows = append(rows, it)
		}
	}
	ovWriteJSON(w, map[string]any{"code": 0, "msg": "", "data": rows})
}

// ---------- 播放协议 ----------

// ovMediaRef 媒体 guid 解析出的目标
type ovMediaRef struct {
	title *ovTitle
	line  int
	ep    int
	kind  string // "episode" / "title"
}

// ovResolveMedia 解析 ovm_/ovv_ guid
func (o *onlineVideo) ovResolveMedia(ctx context.Context, mg string) *ovMediaRef {
	k, src, vod, l, e, ok := ovParseMediaGUID(mg)
	if !ok {
		return nil
	}
	t := o.ensureTitle(ctx, src, vod)
	if t == nil {
		return nil
	}
	if k == "e" {
		return &ovMediaRef{title: t, line: l, ep: e, kind: "episode"}
	}
	return &ovMediaRef{title: t, line: ovDefaultLine(t), ep: 0, kind: "title"}
}

// ovStreamListData 构造 stream/list 响应 data
func ovStreamListData(t *ovTitle, epTitle, mg, vg string, wrapper string, dur int) map[string]any {
	ext := "m3u8"
	if wrapper == "MP4" {
		ext = "mp4"
	}
	return map[string]any{
		"files": []any{
			map[string]any{
				"guid": mg, "path": "在线/" + epTitle + "." + ext, "file_name": epTitle + "." + ext,
				"size": 0, "timestamp": 0, "type": 1, "sort_num": 0, "can_play": 1,
				"play_error": "", "create_time": 0, "update_time": 0,
				"parent_fv_guid": "", "file_birth_time": 0, "progress_thumb_hash_dir": "",
			},
		},
		"video_streams": []any{
			map[string]any{
				"media_guid": mg, "title": "", "guid": vg, "resolution_type": "1080p",
				"color_range_type": "SDR", "codec_name": "h264", "codec_type": "video",
				"color_range": "tv", "profile": "High", "index": 0, "width": 1920, "height": 1080,
				"coded_width": 0, "coded_height": 0, "display_aspect_ratio": "16:9",
				"pix_fmt": "yuv420p", "level": "40", "color_space": "", "color_transfer": "",
				"color_primaries": "", "duration": dur, "dv_profile": 0, "refs": 1,
				"r_frame_rate": "25 fps", "avg_frame_rate": "25 fps", "bits_per_raw_sample": "8",
				"bps": 0, "progressive": 1, "bit_depth": 8, "wrapper": wrapper,
				"create_time": 0, "update_time": 0, "rotation": 0, "ext1": 0, "is_bluray": false,
			},
		},
		"audio_streams":    []any{},
		"subtitle_streams": []any{},
	}
}

// ovRefInfo 针对 media ref 取 mg/vg/title/wrapper
func (o *onlineVideo) ovRefInfo(ctx context.Context, mg string, ref *ovMediaRef) (epTitle, mediaGUID, videoGUID, wrapper string, streamURL string, ok bool) {
	if ref == nil || ref.title == nil {
		return "", "", "", "", "", false
	}
	t := ref.title
	lineIdx := ovClampLineIdx(t, ref.line)
	line := ovClampLine(t, lineIdx)
	if line == nil || len(line.Episodes) == 0 {
		return "", "", "", "", "", false
	}
	ep := ref.ep
	if ep < 0 || ep >= len(line.Episodes) {
		ep = 0
	}
	epTitle = line.Episodes[ep].Title
	if epTitle == "" {
		epTitle = t.Name
	}
	if ref.kind == "episode" {
		mediaGUID = ovMediaGUID("e", t.SourceID, t.VodID, lineIdx, ep)
		videoGUID = ovVideoGUID("e", t.SourceID, t.VodID, lineIdx, ep)
	} else {
		mediaGUID = ovMediaGUID("t", t.SourceID, t.VodID, 0, 0)
		videoGUID = ovVideoGUID("t", t.SourceID, t.VodID, 0, 0)
	}
	// 使用实际请求到的 mg 回传，保证与 play/info 一致
	_ = mg
	mediaGUID = mg
	raw := line.Episodes[ep].URL
	resolved, err := ovResolveMediaURLShared(ctx, raw, t.SiteRoot)
	if err == nil && resolved != "" {
		streamURL = resolved
	} else {
		streamURL = raw
		if err != nil {
			o.noteErr("分享页解析失败（%s）：%v", t.SourceName, err)
		}
	}
	// 默认 HLS：分享页/跳转页解析出的多为 m3u8；只有明确 .mp4 直链才用 MP4 包装
	lu := strings.ToLower(streamURL)
	if strings.Contains(lu, ".mp4") && !strings.Contains(lu, ".m3u8") {
		wrapper = "MP4"
	} else {
		wrapper = "HLS"
	}
	return epTitle, mediaGUID, videoGUID, wrapper, streamURL, true
}

// ovClampLineIdx 有效线路下标
func ovClampLineIdx(t *ovTitle, idx int) int {
	if t == nil || len(t.Lines) == 0 {
		return 0
	}
	if idx < 0 || idx >= len(t.Lines) {
		return ovDefaultLine(t)
	}
	return idx
}

// ovLooksHLS 判断是否 HLS（m3u8）
func ovLooksHLS(u string) bool {
	lu := strings.ToLower(u)
	if strings.Contains(lu, ".m3u8") {
		return true
	}
	return false
}

// handleStreamList 在线 stream/list
func (o *onlineVideo) handleStreamList(w http.ResponseWriter, r *http.Request, guid string) {
	ctx := r.Context()
	var t *ovTitle
	mg, vg := "", ""
	if ovIsOnlineGUID(guid) && (strings.HasPrefix(guid, "ovm_") || strings.HasPrefix(guid, "ovv_")) {
		ref := o.ovResolveMedia(ctx, guid)
		if ref != nil {
			t = ref.title
			epTitle, mg0, vg0, wrapper, _, ok := o.ovRefInfo(ctx, guid, ref)
			if ok {
				mg, vg = mg0, vg0
				o.ovPrewarmPlaylist(mg)
				ovWriteJSON(w, map[string]any{"code": 0, "msg": "", "data": ovStreamListData(t, epTitle, mg, vg, wrapper, 0)})
				return
			}
		}
		overJSONError(w, "在线播放信息不存在")
		return
	}
	// 影片 / 季 / 集 guid
	tt, kind, line, ep := o.ovResolveTitleCtx(ctx, guid)
	if tt == nil {
		overJSONError(w, "在线影片不存在或已过期")
		return
	}
	t = tt
	lineIdx := ovClampLineIdx(t, line)
	if kind == "episode" {
		mg = ovMediaGUID("e", t.SourceID, t.VodID, lineIdx, ep)
		vg = ovVideoGUID("e", t.SourceID, t.VodID, lineIdx, ep)
		epTitle := t.Name
		if ln := ovClampLine(t, lineIdx); ln != nil && ep >= 0 && ep < len(ln.Episodes) {
			epTitle = ln.Episodes[ep].Title
		}
		ovWriteJSON(w, map[string]any{"code": 0, "msg": "", "data": ovStreamListData(t, epTitle, mg, vg, "HLS", 0)})
		o.ovPrewarmPlaylist(mg)
		return
	}
	mg = ovMediaGUID("t", t.SourceID, t.VodID, 0, 0)
	vg = ovVideoGUID("t", t.SourceID, t.VodID, 0, 0)
	ovWriteJSON(w, map[string]any{"code": 0, "msg": "", "data": ovStreamListData(t, t.Name, mg, vg, "HLS", 0)})
	if t.Type == "TV" {
		o.ovPrewarmFirstEpisode(t)
	} else {
		o.ovPrewarmPlaylist(mg)
	}
}

// ovPlayConfig 飞牛原生 play_config（禁用时全 0，不触发自动跳过）
func ovPlayConfig(guid string) map[string]any {
	return map[string]any{"guid": guid, "skip_opening": 0, "skip_ending": 0}
}

// handlePlayInfo POST /v/api/v1/play/info
func (o *onlineVideo) handlePlayInfo(w http.ResponseWriter, r *http.Request, guid string) {
	ctx := r.Context()
	if strings.HasPrefix(guid, "ove_") {
		t, _, line, ep := o.ovResolveTitleCtx(ctx, guid)
		if t == nil {
			overJSONError(w, "在线剧集不存在")
			return
		}
		item := ovEpisodeItem(t, line, ep)
		if item == nil {
			overJSONError(w, "在线剧集不存在")
			return
		}
		eg := guid
		info := map[string]any{
			"grand_guid": "", "guid": eg, "parent_guid": ovSeasonGUID(t.SourceID, t.VodID, 1),
			"play_config": ovPlayConfig(eg), "ts": 0, "type": "Episode",
			"video_guid": ovVideoGUID("e", t.SourceID, t.VodID, line, ep), "audio_guid": "",
			"subtitle_guid": "", "media_guid": ovMediaGUID("e", t.SourceID, t.VodID, line, ep),
			"item": item, "direct_link_audio_index": -1,
		}
		ovWriteJSON(w, map[string]any{"code": 0, "msg": "", "data": info})
		return
	}
	t, kind, line, ep := o.ovResolveTitleCtx(ctx, guid)
	if t == nil {
		overJSONError(w, "在线影片不存在或已过期")
		return
	}
	if kind == "season" || (kind == "title" && t.Type == "TV") {
		// 剧集：播放器以影片/季级 guid 请求时，落到第一集（或指定集）
		lineIdx := ovClampLineIdx(t, line)
		ln := ovClampLine(t, lineIdx)
		if ln == nil || len(ln.Episodes) == 0 {
			overJSONError(w, "该在线影片暂无可用剧集")
			return
		}
		epIdx := ep
		if epIdx < 0 || epIdx >= len(ln.Episodes) {
			epIdx = 0
		}
		eg := ovEpisodeGUID(t.SourceID, t.VodID, lineIdx, epIdx)
		item := ovEpisodeItem(t, lineIdx, epIdx)
		info := map[string]any{
			"grand_guid": "", "guid": eg, "parent_guid": ovSeasonGUID(t.SourceID, t.VodID, 1),
			"play_config": ovPlayConfig(eg), "ts": 0, "type": "Episode",
			"video_guid": ovVideoGUID("e", t.SourceID, t.VodID, lineIdx, epIdx), "audio_guid": "",
			"subtitle_guid": "", "media_guid": ovMediaGUID("e", t.SourceID, t.VodID, lineIdx, epIdx),
			"item": item, "direct_link_audio_index": -1,
		}
		o.ovPrewarmPlaylist(ovMediaGUID("e", t.SourceID, t.VodID, lineIdx, epIdx))
		ovWriteJSON(w, map[string]any{"code": 0, "msg": "", "data": info})
		return
	}
	// 电影：影片级 play info
	tGuid := ovTitleGUID(t.SourceID, t.VodID)
	info := map[string]any{
		"grand_guid": "", "guid": tGuid, "parent_guid": "", "play_config": ovPlayConfig(tGuid), "ts": 0,
		"type": t.Type, "video_guid": ovVideoGUID("t", t.SourceID, t.VodID, 0, 0),
		"audio_guid": "", "subtitle_guid": "",
		"media_guid": ovMediaGUID("t", t.SourceID, t.VodID, 0, 0),
		"item":       ovDetailItem(t), "direct_link_audio_index": -1,
	}
	o.ovPrewarmPlaylist(ovMediaGUID("t", t.SourceID, t.VodID, 0, 0))
	ovWriteJSON(w, map[string]any{"code": 0, "msg": "", "data": info})
}

// ovPlayLink 根据 wrapper 构造 play_link。
// 使用「根相对路径」（/v/media/online/...）：飞牛影视 Web/App/TV 会按当前站点
// 同源地址解析，避免 HTTPS 页面混入 http:// 被浏览器拦截，也避免 nginx 转发时
// Host 为内网名/localhost 导致播放器取流失败。
func (o *onlineVideo) ovPlayLink(r *http.Request, mg, wrapper string) string {
	ep := "main.m3u8"
	if wrapper == "MP4" {
		ep = "direct"
	}
	path := ovOnlinePrefix + "/" + url.PathEscape(mg) + "/" + ep
	// 鸿蒙端原生播放器不会把相对 play_link 补全成完整地址（参考实现同款修复），
	// 对鸿蒙返回按当前请求 Host 构造的绝对地址；其余端保持根相对路径。
	ua := strings.ToLower(r.Header.Get("User-Agent"))
	if strings.Contains(ua, "com.trim.media.ohar") || strings.Contains(ua, "openharmony") ||
		strings.Contains(ua, "harmonyos") || strings.Contains(ua, " ohar") || strings.HasSuffix(ua, "ohar") {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		if proto := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); proto != "" {
			scheme = proto
		}
		if host := strings.TrimSpace(r.Host); host != "" {
			return scheme + "://" + host + path
		}
	}
	return path
}

// handlePlayPlay POST /v/api/v1/play/play
func (o *onlineVideo) handlePlayPlay(w http.ResponseWriter, r *http.Request, body []byte, mg string) {
	ctx := r.Context()
	ref := o.ovResolveMedia(ctx, mg)
	if ref == nil {
		overJSONError(w, "在线播放信息不存在")
		return
	}
	_, mg0, vg, wrapper, _, ok := o.ovRefInfo(ctx, mg, ref)
	if !ok {
		ovWriteJSON(w, map[string]any{"code": -1, "msg": "线路已失效或缺少该分集", "reason": "line_not_ready", "data": nil})
		return
	}
	link := o.ovPlayLink(r, mg0, wrapper)
	o.ovPrewarmPlaylist(mg0)
	o.mu.Lock()
	o.stats.Stream++
	o.mu.Unlock()
	data := map[string]any{
		"audio_guid": "", "audio_index": -1, "hls_time": 6,
		"is_subtitle_external": 0, "media_guid": mg0, "play_link": link,
		"subtitle_guid": "", "subtitle_index": -1, "subtitle_link": "",
		"video_guid": vg, "video_index": 0, "wrapper": wrapper,
		"non_fatal_errno": nil, "video_encoder": "",
		"not_supported_resolution": "", "supported_highest_resolution": "",
	}
	ovWriteJSON(w, map[string]any{"code": 0, "msg": "", "data": data})
}

// handleStreamPost POST /v/api/v1/stream
func (o *onlineVideo) handleStreamPost(w http.ResponseWriter, r *http.Request, body []byte, mg string) {
	ctx := r.Context()
	ref := o.ovResolveMedia(ctx, mg)
	if ref == nil {
		overJSONError(w, "在线播放信息不存在")
		return
	}
	epTitle, mg0, vg, wrapper, streamURL, ok := o.ovRefInfo(ctx, mg, ref)
	if !ok {
		ovWriteJSON(w, map[string]any{"code": -1, "msg": "线路已失效或缺少该分集", "reason": "line_not_ready", "data": nil})
		return
	}
	_ = streamURL
	t := ref.title
	dur := 0
	sl := ovStreamListData(t, epTitle, mg0, vg, wrapper, dur)
	f := sl["files"].([]any)[0].(map[string]any)
	v := sl["video_streams"].([]any)[0].(map[string]any)
	link := o.ovPlayLink(r, mg0, wrapper)
	o.ovPrewarmPlaylist(mg0)
	o.mu.Lock()
	o.stats.Stream++
	o.mu.Unlock()
	data := map[string]any{
		"file_stream": f, "video_stream": v,
		"audio_streams": []any{}, "subtitle_streams": []any{},
		// 单线路不返回清晰度菜单项（官方式样空数组；is_m3u8=true 会被客户端置灰）
		"qualities":          []any{},
		"cloud_storage_info": nil, "play_link": link,
	}
	ovWriteJSON(w, map[string]any{"code": 0, "msg": "", "data": data})
}

// ---------- 媒体流代理（HLS / 直链 / 分片 / 海报） ----------

// handleMediaOnline /v/media/online/{mg}/<action>
func (o *onlineVideo) handleMediaOnline(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/v/media/online/")
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) < 2 {
		http.NotFound(w, r)
		return
	}
	mg, action := parts[0], parts[1]
	switch action {
	case "main.m3u8", "preset.m3u8":
		o.ovServePlaylist(w, r, mg)
	case "direct":
		o.ovServeDirect(w, r, mg)
	case "proxy":
		o.ovServeProxy(w, r, mg)
	default:
		http.NotFound(w, r)
	}
}

// ovResolveMediaURL 把播放地址解析成真实媒体地址：直链直接用，分享页尝试嗅探 m3u8/mp4
func (o *onlineVideo) ovResolveMediaURL(ctx context.Context, epURL, siteRoot string) (string, error) {
	return ovResolveMediaURLShared(ctx, epURL, siteRoot)
}

// ovCacheResolved 写入分享页 → 媒体地址解析缓存
func ovCacheResolved(raw, resolved string) {
	if raw == "" || resolved == "" {
		return
	}
	ovResolveMu.Lock()
	if len(ovResolveCache) > 800 {
		ovResolveCache = map[string]ovResolved{}
	}
	ovResolveCache[raw] = ovResolved{url: resolved, at: time.Now()}
	ovResolveMu.Unlock()
}

// ovResolveMediaURLShared 带缓存的分享页解析（播放页 /share/<id> 等）
func ovResolveMediaURLShared(ctx context.Context, epURL, siteRoot string) (string, error) {
	epURL = strings.TrimSpace(epURL)
	if epURL == "" {
		return "", fmt.Errorf("空播放地址")
	}
	if ovLooksHLS(epURL) || strings.Contains(strings.ToLower(epURL), ".mp4") {
		return epURL, nil
	}
	ovResolveMu.Lock()
	if v, ok := ovResolveCache[epURL]; ok && time.Since(v.at) < 30*time.Minute {
		ovResolveMu.Unlock()
		return v.url, nil
	}
	ovResolveMu.Unlock()

	req, err := http.NewRequestWithContext(ctx, "GET", epURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", ovUA)
	if siteRoot != "" {
		req.Header.Set("Referer", siteRoot+"/")
	}
	resp, err := ovHTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("播放页 HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	html := string(b)
	found := ovSniffMediaURL(html, resp.Request.URL.String())
	if found == "" {
		return "", fmt.Errorf("播放页未解析出媒体地址")
	}
	ovResolveMu.Lock()
	if len(ovResolveCache) > 800 {
		ovResolveCache = map[string]ovResolved{}
	}
	ovResolveCache[epURL] = ovResolved{url: found, at: time.Now()}
	ovResolveMu.Unlock()
	return found, nil
}

type ovResolved struct {
	url string
	at  time.Time
}

var (
	ovResolveMu    sync.Mutex
	ovResolveCache = map[string]ovResolved{}
	ovM3U8Re       = regexp.MustCompile(`https?:\\?/\\?/[^\s"']+?\.m3u8[^\s"']*`)
	ovMP4Re        = regexp.MustCompile(`https?:\\?/\\?/[^\s"']+?\.mp4[^\s"']*`)
	ovPlayerURLRe  = regexp.MustCompile(`"url"\s*:\s*"([^"]+)"`)
)

// ovLooksAdMediaURL 媒体地址是否带明显广告特征（路径关键字或广告子域）
func ovLooksAdMediaURL(u string) bool {
	lu := strings.ToLower(strings.TrimSpace(u))
	if lu == "" {
		return false
	}
	if ovAdURLWordsRe.MatchString(lu) {
		return true
	}
	if pu, err := url.Parse(lu); err == nil && pu.Host != "" {
		for _, seg := range strings.Split(pu.Host, ".") {
			if seg == "ad" || seg == "ads" || seg == "advert" || seg == "gg" {
				return true
			}
		}
	}
	return false
}

// ovSniffMediaURL 从播放页 HTML 中提取媒体地址（嗅探 player_aaaa JSON / 转义 URL）。
// 分享页里常混有广告/弹窗 m3u8，收集全部候选后优先取非广告特征的候选，避免解析到广告。
func ovSniffMediaURL(html, pageURL string) string {
	base, _ := url.Parse(pageURL)
	abs := func(cand string) string {
		cand = strings.TrimSpace(cand)
		if cand == "" {
			return ""
		}
		if base != nil {
			if ref, err := url.Parse(cand); err == nil {
				return base.ResolveReference(ref).String()
			}
		}
		return cand
	}
	var cands []string
	seen := map[string]bool{}
	add := func(c string) {
		c = strings.TrimSpace(c)
		if c == "" || seen[c] {
			return
		}
		seen[c] = true
		cands = append(cands, c)
	}
	// 1) player_aaaa 之类的 JSON 配置里的 url 字段（最可信）
	for _, m := range ovPlayerURLRe.FindAllStringSubmatch(html, -1) {
		if len(m) > 1 {
			c := ovUnescapeMedia(m[1])
			lc := strings.ToLower(c)
			if ovLooksHLS(c) || strings.Contains(lc, ".mp4") {
				add(c)
			}
		}
	}
	// 2) 页面内联的 m3u8 / mp4（可能有多个，含广告）
	for _, rx := range []*regexp.Regexp{ovM3U8Re, ovMP4Re} {
		for _, m := range rx.FindAllString(html, -1) {
			add(ovUnescapeMedia(m))
		}
	}
	if len(cands) == 0 {
		return ""
	}
	for _, c := range cands {
		if !ovLooksAdMediaURL(c) {
			return abs(c)
		}
	}
	return abs(cands[0])
}

// ovUnescapeMedia 还原 JSON/JS 转义的 URL（\/ → /，unicode 转义 & 等）
func ovUnescapeMedia(s string) string {
	s = strings.ReplaceAll(s, `\/`, "/")
	s = strings.ReplaceAll(s, `\u0026`, "&")
	s = strings.ReplaceAll(s, `&amp;`, "&")
	return strings.TrimSpace(s)
}

// ovPLResult 播放列表构建结果（HLS 文本 / 302 地址 / 错误码与说明）
type ovPLResult struct {
	body     string
	redirect string
	status   int
	msg      string
}

// ovWritePlaylistBody 回写已生成的 HLS 清单
func (o *onlineVideo) ovWritePlaylistBody(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	_, _ = io.WriteString(w, body)
	o.mu.Lock()
	o.stats.Proxy++
	o.mu.Unlock()
}

// ovPLRespond 把清单构建结果写回 HTTP：成功入缓存并回清单；302 重定向；否则错误码。
func (o *onlineVideo) ovPLRespond(w http.ResponseWriter, r *http.Request, mg string, res ovPLResult) {
	if res.body != "" {
		o.ovPLPut(mg, res.body)
		o.ovWritePlaylistBody(w, res.body)
		return
	}
	if res.redirect != "" {
		http.Redirect(w, r, res.redirect, http.StatusFound)
		return
	}
	status := res.status
	if status == 0 {
		status = 502
	}
	msg := res.msg
	if msg == "" {
		msg = "播放列表获取失败：所有线路均不可用"
	}
	http.Error(w, msg, status)
}

// ovServePlaylist /v/media/online/{mg}/main.m3u8：取源播放列表并改写分片地址为本代理。
// 成品清单缓存命中直接返回；有在途构建（后台预热/并发请求）时等待其完成，不重复回源；
// 在途构建失败或等待超时才自行构建（首个地址失败自动尝试同片其它线路与其它资源站同名影片）。
func (o *onlineVideo) ovServePlaylist(w http.ResponseWriter, r *http.Request, mg string) {
	ctx := r.Context()
	if body, ok := o.ovPLGet(mg); ok {
		o.ovWritePlaylistBody(w, body)
		return
	}
	deadline := time.Now().Add(ovPLWaitMax)
	for {
		if body, ok := o.ovPLGet(mg); ok {
			o.ovWritePlaylistBody(w, body)
			return
		}
		ch, owner := o.ovPLBegin(mg)
		if owner {
			defer o.ovPLEnd(mg)
			o.ovPLRespond(w, r, mg, o.ovBuildPlaylist(ctx, mg))
			return
		}
		remain := time.Until(deadline)
		if remain <= 0 {
			break
		}
		tm := time.NewTimer(remain)
		select {
		case <-ch:
			// 在途构建已结束：回到循环（已写缓存则命中；失败则下一轮自己建）
			tm.Stop()
		case <-ctx.Done():
			tm.Stop()
			return
		case <-tm.C:
			// 等太久：自行构建（跳出后兜底）
			tm.Stop()
		}
		if time.Now().After(deadline) {
			break
		}
	}
	// 兜底：在途构建迟迟未完成/持续失败，自行构建（尽量登记单飞，登记不到也照常构建）
	if body, ok := o.ovPLGet(mg); ok {
		o.ovWritePlaylistBody(w, body)
		return
	}
	if _, owner := o.ovPLBegin(mg); owner {
		defer o.ovPLEnd(mg)
	}
	o.ovPLRespond(w, r, mg, o.ovBuildPlaylist(ctx, mg))
}

// ovBuildPlaylist 生成/缓存前构建主播放清单（HLS 文本或 302 地址）。
// 步骤：解析播放地址 → 取清单（主清单拍平为第一个子清单）→ 规划 AES 解密参数 →
// 去广告过滤 → 改写分片地址。
func (o *onlineVideo) ovBuildPlaylist(ctx context.Context, mg string) ovPLResult {
	ref := o.ovResolveMedia(ctx, mg)
	if ref == nil {
		return ovPLResult{status: 404, msg: "在线播放信息不存在"}
	}
	_, _, _, wrapper, streamURL, ok := o.ovRefInfo(ctx, mg, ref)
	if !ok || streamURL == "" {
		o.noteErr("播放地址解析失败：缺少有效播放链接(%s)", mg)
		return ovPLResult{status: 410, msg: "线路已失效或缺少该分集"}
	}
	if wrapper == "MP4" {
		// 实际是直链（MP4）：重定向到直链代理
		return ovPLResult{redirect: ovOnlinePrefix + "/" + url.PathEscape(mg) + "/direct"}
	}
	epIdx := 0
	if ref.kind == "episode" {
		epIdx = ref.ep
	}
	candidates := []string{streamURL}
	altLoaded := false
	for i := 0; ; i++ {
		if i >= len(candidates) || i >= 6 {
			return ovPLResult{status: 502, msg: "播放列表获取失败：所有线路均不可用"}
		}
		text, base, kind, err := o.ovPlaylistTry(ctx, mg, candidates[i], 0)
		if err == nil && kind == "hls" {
			adLoopVariant := false
			// 主清单拍平：部分手机端（iOS 1.13 等）不跟随 master 变体，直接取
			// 第一个子清单的媒体清单返回；Web/TV 的 hls.js 播媒体清单同样正常。
			if strings.Contains(text, "#EXT-X-STREAM-INF") {
				if v := ovFirstVariantURL(text, base); v != "" {
					vt, vb, vk, verr := o.ovPlaylistTry(ctx, mg, v, 1)
					switch {
					case verr == nil && vk == "hls" && !strings.Contains(vt, "#EXT-X-STREAM-INF"):
						text, base = vt, vb
					case verr != nil && strings.Contains(verr.Error(), "循环广告"):
						// 主清单唯一变体是循环广告占位清单：整条线路判坏，换下一候选
						// （原生播放器不会自己换线；此处不再单独预检，省一次回源往返）
						err, adLoopVariant = verr, true
					}
				}
			}
			if !adLoopVariant {
				// 解密参数按原始播放列表（去广告前）的序号计算，避免删段导致 IV 位移
				plan := ovPlanHLSDecrypt(text, base)
				if o.snapshotConfig().AdFilter {
					if out, changed := ovFilterHLSAds(text); changed {
						text = out
					}
				}
				return ovPLResult{body: ovRewriteM3U8(text, base, mg, plan)}
			}
		}
		if err == nil && kind == "mp4" {
			// 实际是直链媒体：重定向到直链代理（指定备选地址时用 ?u= 透传）
			if i == 0 {
				return ovPLResult{redirect: ovOnlinePrefix + "/" + url.PathEscape(mg) + "/direct"}
			}
			return ovPLResult{redirect: ovProxyURL(mg, candidates[i])}
		}
		if err != nil {
			o.noteErr("播放列表获取失败（第 %d 个地址）：%v", i+1, err)
		}
		if !altLoaded {
			altLoaded = true
			candidates = append(candidates, o.ovAltStreamURLs(ctx, ref.title, epIdx)...)
		}
	}
}

// ovPlaylistTry 尝试拉取一个播放地址：
//   - kind="hls"：返回 m3u8 文本与基准地址；
//   - kind="mp4"：远端是直链媒体（或分享页嗅探到 mp4，已写入解析缓存），调用方转 /direct；
//   - err != nil：HTTP 非 200 / 网络失败 / 分享页解析失败。
func (o *onlineVideo) ovPlaylistTry(ctx context.Context, mg, streamURL string, depth int) (text, base, kind string, err error) {
	resp, err := ovDoRetry(ctx, ovStreamHTTP, "GET", streamURL, "")
	if err != nil {
		return "", "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", "", "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", "", "", err
	}
	base = streamURL
	if resp.Request != nil && resp.Request.URL != nil && resp.Request.URL.String() != "" {
		base = resp.Request.URL.String()
	}
	trimmed := bytes.TrimSpace(body)
	if bytes.HasPrefix(trimmed, []byte("#EXTM3U")) {
		text := string(trimmed)
		// 广告循环占位清单：视为该线路失败，让上层继续换线
		if o.snapshotConfig().AdFilter && ovLooksAdLoopHLS(text) {
			return "", "", "", fmt.Errorf("线路返回的是循环广告占位清单")
		}
		return text, base, "hls", nil
	}
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if (strings.Contains(ct, "html") || bytes.HasPrefix(trimmed, []byte("<"))) && depth < 2 {
		// 分享页 HTML：嗅探真实媒体地址
		if found := ovSniffMediaURL(string(body), base); found != "" && found != streamURL {
			ovCacheResolved(streamURL, found)
			if ovLooksHLS(found) {
				return o.ovPlaylistTry(ctx, mg, found, depth+1)
			}
			return "", "", "mp4", nil // 已缓存解析结果，/direct 会取到 mp4
		}
		return "", "", "", fmt.Errorf("分享页未解析出媒体地址")
	}
	// 直链媒体（video/mp4 等）
	return "", "", "mp4", nil
}

// ovFirstVariantURL 取 master 清单里第一个变体（#EXT-X-STREAM-INF 后的 URI）的绝对地址
func ovFirstVariantURL(master, baseURL string) string {
	lines := strings.Split(strings.ReplaceAll(master, "\r\n", "\n"), "\n")
	base, _ := url.Parse(baseURL)
	want := false
	for _, raw := range lines {
		t := strings.TrimSpace(raw)
		if t == "" {
			continue
		}
		if strings.HasPrefix(t, "#EXT-X-STREAM-INF") {
			want = true
			continue
		}
		if strings.HasPrefix(t, "#") {
			continue
		}
		if !want {
			continue
		}
		if base != nil {
			if ref, err := url.Parse(t); err == nil {
				return base.ResolveReference(ref).String()
			}
		}
		return t
	}
	return ""
}

// ovNormName 片名归一化（只保留字母数字与汉字、小写）用于跨站同名匹配
func ovNormName(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || (r >= 0x4e00 && r <= 0x9fff) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// ovAltStreamURLs 播放失败时的备选地址：同片其它线路 + 其它资源站的同名影片。
// 只在首个地址失败时调用（有界并发搜索，最多等 5 秒）。
func (o *onlineVideo) ovAltStreamURLs(ctx context.Context, t *ovTitle, epIdx int) []string {
	if t == nil {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	add := func(u string) {
		u = strings.TrimSpace(u)
		if u == "" || seen[u] || len(out) >= 5 {
			return
		}
		seen[u] = true
		out = append(out, u)
	}
	def := ovDefaultLine(t)
	for i, l := range t.Lines {
		if i == def || len(l.Episodes) == 0 {
			continue
		}
		idx := epIdx
		if idx < 0 || idx >= len(l.Episodes) {
			idx = 0
		}
		add(l.Episodes[idx].URL)
	}
	cfg := o.snapshotConfig()
	var srcs []ovSource
	for _, s := range cfg.Sources {
		if s.Enabled && s.API != "" && s.ID != t.SourceID {
			srcs = append(srcs, s)
		}
	}
	if len(srcs) == 0 {
		return out
	}
	key := ovNormName(t.Name)
	type res struct{ list []*ovTitle }
	ch := make(chan res, len(srcs))
	for _, src := range srcs {
		go func(src ovSource) {
			defer func() { _ = recover(); ch <- res{} }()
			sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			items, err := ovSearchSource(sctx, src, t.Name)
			if err != nil {
				ch <- res{}
				return
			}
			ch <- res{list: items}
		}(src)
	}
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	got := 0
	for got < len(srcs) && len(out) < 5 {
		select {
		case r := <-ch:
			got++
			for _, c := range r.list {
				if c == nil || ovNormName(c.Name) != key {
					continue
				}
				l := ovClampLine(c, ovDefaultLine(c))
				if l == nil || len(l.Episodes) == 0 {
					continue
				}
				idx := epIdx
				if c.Type == "Movie" || len(l.Episodes) == 1 {
					idx = 0
				} else if idx >= len(l.Episodes) {
					idx = len(l.Episodes) - 1
				}
				add(l.Episodes[idx].URL)
			}
		case <-timer.C:
			return out
		case <-ctx.Done():
			return out
		}
	}
	return out
}

// ovSetMediaHeaders 给上游媒体请求设置 UA/Referer
func ovSetMediaHeaders(req *http.Request, remoteURL string) {
	req.Header.Set("User-Agent", ovUA)
	if u, err := url.Parse(remoteURL); err == nil && u.Scheme != "" && u.Host != "" {
		req.Header.Set("Referer", u.Scheme+"://"+u.Host+"/")
		req.Header.Set("Origin", u.Scheme+"://"+u.Host)
	}
}

// ovProxyURL 把远端资源地址包装成本代理的通用代理地址
func ovProxyURL(mg, absURL string) string {
	return ovOnlinePrefix + "/" + url.PathEscape(mg) + "/proxy?u=" + base64.RawURLEncoding.EncodeToString([]byte(absURL))
}

// ovRewriteM3U8 改写 m3u8：所有分片/子清单/密钥 URI 指回本代理（/v/media/online/{mg}/proxy?u=）。
// plan 非空（AES-128 服务端解密）时：不再下发 #EXT-X-KEY，分片地址追加 k（密钥地址）/iv 参数，
// 由代理解密后回传明文 TS；明文分片保持普通代理地址。
func ovRewriteM3U8(text, baseURL, mg string, plan *ovCryptoPlan) string {
	base, _ := url.Parse(baseURL)
	resolveAbs := func(refStr string) string {
		refStr = strings.TrimSpace(refStr)
		if refStr == "" {
			return refStr
		}
		u, err := url.Parse(refStr)
		if err != nil {
			return refStr
		}
		if base != nil {
			u = base.ResolveReference(u)
		}
		return u.String()
	}
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(lines))
	uriRe := regexp.MustCompile(`URI="([^"]+)"`)
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		if t == "" {
			continue
		}
		if strings.HasPrefix(t, "#") {
			if plan != nil && strings.HasPrefix(t, "#EXT-X-KEY") {
				continue // 服务端已解密：不再向播放端下发密钥标签
			}
			// EXT-X-KEY / EXT-X-MAP / EXT-X-MEDIA / EXT-X-I-FRAME-STREAM-INF 等带 URI 的标签
			if strings.Contains(t, `URI="`) {
				t = uriRe.ReplaceAllStringFunc(t, func(m string) string {
					sub := uriRe.FindStringSubmatch(m)
					if len(sub) < 2 {
						return m
					}
					return `URI="` + ovProxyURL(mg, resolveAbs(sub[1])) + `"`
				})
			}
			out = append(out, t)
			continue
		}
		abs := resolveAbs(t)
		if plan != nil {
			if sc, ok := plan.take(abs); ok && sc.keyURI != "" {
				out = append(out, ovProxyURLDec(mg, abs, sc.keyURI, sc.iv))
				continue
			}
		}
		out = append(out, ovProxyURL(mg, abs))
	}
	return strings.Join(out, "\n") + "\n"
}

// ovServeProxy /v/media/online/{mg}/proxy?u=<b64url>：HLS 分片/子清单/密钥通用代理
// 带 k/iv 参数时表示该分片为 AES-128 密文，服务端取密钥解密后回传明文 TS。
func (o *onlineVideo) ovServeProxy(w http.ResponseWriter, r *http.Request, mg string) {
	q := r.URL.Query()
	enc := q.Get("u")
	raw, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil || len(raw) == 0 {
		http.Error(w, "缺少资源地址", 400)
		return
	}
	remote := string(raw)
	if !strings.HasPrefix(remote, "http://") && !strings.HasPrefix(remote, "https://") {
		http.Error(w, "资源地址非法", 400)
		return
	}
	if k := strings.TrimSpace(q.Get("k")); k != "" {
		if o.ovServeProxyAES(w, r, remote, k, strings.TrimSpace(q.Get("iv"))) {
			return
		}
	}
	o.ovProxyRemote(w, r, remote, mg, true)
}

// ovProxyRemote 代理远端资源：自动识别播放列表（改写）与二进制（Range 透传）
func (o *onlineVideo) ovProxyRemote(w http.ResponseWriter, r *http.Request, remote, mg string, allowPlaylist bool) {
	rng := ""
	if !allowPlaylist {
		rng = strings.TrimSpace(r.Header.Get("Range"))
	} else if !strings.HasSuffix(strings.ToLower(remote), ".m3u8") {
		rng = strings.TrimSpace(r.Header.Get("Range"))
	}
	resp, err := ovDoRetry(r.Context(), ovStreamHTTP, r.Method, remote, rng)
	if err != nil {
		http.Error(w, "资源获取失败："+err.Error(), 502)
		return
	}
	defer resp.Body.Close()
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	isPlaylist := allowPlaylist && (strings.Contains(ct, "mpegurl") || strings.HasSuffix(strings.ToLower(remote), ".m3u8"))
	if !isPlaylist && allowPlaylist {
		// 有些 CDN 不标 Content-Type：嗅探前 7 字节是否为 #EXTM3U
		br := bufio.NewReaderSize(resp.Body, 32<<10)
		if peek, _ := br.Peek(7); string(peek) == "#EXTM3U" || (len(peek) > 0 && strings.HasPrefix(string(peek), "#EXT")) {
			isPlaylist = true
		} else {
			// 非播放列表：按流式响应透传（复用下方通用头复制）
			o.ovCopyStream(w, r, resp, br, remote)
			return
		}
		// 是播放列表：用 br 读取完整内容并改写
		body, err := io.ReadAll(io.LimitReader(br, 4<<20))
		if err != nil {
			http.Error(w, "读取播放列表失败", 502)
			return
		}
		base := remote
		if resp.Request != nil && resp.Request.URL != nil && resp.Request.URL.String() != "" {
			base = resp.Request.URL.String()
		}
		o.ovWriteM3U8(w, body, base, mg)
		return
	}
	if isPlaylist {
		body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		if err != nil {
			http.Error(w, "读取播放列表失败", 502)
			return
		}
		base := remote
		if resp.Request != nil && resp.Request.URL != nil && resp.Request.URL.String() != "" {
			base = resp.Request.URL.String()
		}
		o.ovWriteM3U8(w, body, base, mg)
		return
	}
	o.ovCopyStream(w, r, resp, resp.Body, remote)
}

// ovWriteM3U8 把代理到的播放列表（主清单/子清单）过滤去广告后改写地址返回客户端。
// 若为循环广告占位清单返回 502，播放器会重试/上层换线。
func (o *onlineVideo) ovWriteM3U8(w http.ResponseWriter, body []byte, base, mg string) {
	text := string(body)
	if o.snapshotConfig().AdFilter && ovLooksAdLoopHLS(text) {
		http.Error(w, "该线路返回循环广告占位清单", http.StatusBadGateway)
		return
	}
	plan := ovPlanHLSDecrypt(text, base)
	if o.snapshotConfig().AdFilter {
		if out, changed := ovFilterHLSAds(text); changed {
			text = out
		}
	}
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	_, _ = io.WriteString(w, ovRewriteM3U8(text, base, mg, plan))
	o.mu.Lock()
	o.stats.Proxy++
	o.mu.Unlock()
}

// ovCopyStream 把远端响应流式写回客户端（保留 200/206/416、Range 与长度头）
func (o *onlineVideo) ovCopyStream(w http.ResponseWriter, r *http.Request, resp *http.Response, body io.Reader, remote string) {
	h := w.Header()
	for _, k := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "Last-Modified", "ETag"} {
		if v := resp.Header.Get(k); v != "" {
			h.Set(k, v)
		}
	}
	// 部分源站 CDN 会把分片 Content-Type 标成 text/html / application/xml / application/octet-stream
	// 之类（实际是 TS 字节），严格的原生播放器（ExoPlayer/AVPlayer）会按类型拒收 → 分片类响应统一
	// 标成 video/mp2t。密钥（.key）/播放列表（.m3u8）/直链（.mp4）/MP4 类型等不在此列。
	lr := strings.ToLower(remote)
	isKeyOrList := strings.HasSuffix(lr, ".key") || strings.HasSuffix(lr, ".m3u8") ||
		strings.Contains(lr, ".mp4") || strings.Contains(lr, "/key") || strings.Contains(lr, ".m4s")
	ct := strings.ToLower(h.Get("Content-Type"))
	badCT := ct == "" || strings.Contains(ct, "html") || strings.Contains(ct, "xml") ||
		strings.Contains(ct, "json") || strings.Contains(ct, "plain") ||
		ct == "application/octet-stream" || strings.HasPrefix(ct, "text/")
	if !isKeyOrList && !strings.Contains(ct, "mp4") && badCT {
		h.Set("Content-Type", "video/mp2t")
	}
	if h.Get("Accept-Ranges") == "" {
		h.Set("Accept-Ranges", "bytes")
	}
	h.Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(resp.StatusCode)
	var n int64
	if r.Method != "HEAD" {
		n, _ = io.Copy(w, body)
	}
	o.mu.Lock()
	o.stats.Proxy++
	o.stats.ProxyMB += n / (1 << 20)
	o.mu.Unlock()
}

// ovServeDirect /v/media/online/{mg}/direct 与 /v/api/v1/media/range/{mg}：直链流代理（带 Range）
func (o *onlineVideo) ovServeDirect(w http.ResponseWriter, r *http.Request, mg string) {
	ctx := r.Context()
	// 备选线路直链：?u=<base64url 绝对地址> 直接代理
	if enc := strings.TrimSpace(r.URL.Query().Get("u")); enc != "" {
		if raw, err := base64.RawURLEncoding.DecodeString(enc); err == nil {
			if u := string(raw); strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
				o.ovProxyRemote(w, r, u, mg, false)
				return
			}
		}
		http.Error(w, "资源地址非法", 400)
		return
	}
	ref := o.ovResolveMedia(ctx, mg)
	if ref == nil {
		http.Error(w, "在线播放信息不存在", 404)
		return
	}
	_, _, _, wrapper, streamURL, ok := o.ovRefInfo(ctx, mg, ref)
	if !ok || streamURL == "" {
		o.noteErr("直链取流失败：缺少有效播放链接(%s)", mg)
		http.Error(w, "线路已失效或缺少该分集", 410)
		return
	}
	if wrapper == "HLS" {
		// 手机原生 App（Flutter）直接 GET media/range/<mg> 时依赖 302 跳到播放清单再由
		// 播放器取流（返回 200 清单文本会被 App 当媒体文件解析 → 播放出错），不要直接回内容
		http.Redirect(w, r, ovOnlinePrefix+"/"+url.PathEscape(mg)+"/main.m3u8", http.StatusFound)
		return
	}
	o.ovProxyRemote(w, r, streamURL, mg, false)
}

// serveOnlineImage 在线海报代理（带缓存与占位图兜底）。
// 兼容多种路径形态：/v/api/v1/sys/img/online/<tok>，以及手机原生客户端二次拼接的
// /v/api/v1/sys/img/v/api/v1/sys/img/online/<tok>（可能带 .jpg 后缀）。
func (o *onlineVideo) serveOnlineImage(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	idx := strings.LastIndex(p, "/online/")
	if idx < 0 {
		o.writePlaceholderImage(w)
		return
	}
	tok := p[idx+len("/online/"):]
	if j := strings.IndexAny(tok, "/?#"); j >= 0 {
		tok = tok[:j]
	}
	tok = strings.TrimSuffix(tok, ".jpg")
	raw, err := base64.RawURLEncoding.DecodeString(tok)
	pic := ""
	if err == nil {
		pic = string(raw)
	}
	if !strings.HasPrefix(pic, "http://") && !strings.HasPrefix(pic, "https://") {
		o.writePlaceholderImage(w)
		return
	}
	ovImgMu.Lock()
	if b, ok := ovImgCache[pic]; ok {
		ovImgMu.Unlock()
		w.Header().Set("Content-Type", http.DetectContentType(b))
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_, _ = w.Write(b)
		return
	}
	ovImgMu.Unlock()
	req, err := http.NewRequestWithContext(r.Context(), "GET", pic, nil)
	if err != nil {
		o.writePlaceholderImage(w)
		return
	}
	ovSetMediaHeaders(req, pic)
	resp, err := ovHTTP.Do(req)
	if err != nil || resp.StatusCode != 200 {
		if resp != nil {
			resp.Body.Close()
		}
		o.writePlaceholderImage(w)
		return
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil || len(b) == 0 {
		o.writePlaceholderImage(w)
		return
	}
	if len(ovImgCache) > 300 {
		ovImgCache = map[string][]byte{}
	}
	ovImgMu.Lock()
	ovImgCache[pic] = b
	ovImgMu.Unlock()
	ct := resp.Header.Get("Content-Type")
	if ct == "" || !strings.HasPrefix(ct, "image/") {
		ct = http.DetectContentType(b)
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = w.Write(b)
}

func (o *onlineVideo) writePlaceholderImage(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=600")
	w.WriteHeader(200)
	_, _ = w.Write(omPlaceholderCover)
}

var (
	ovImgMu    sync.Mutex
	ovImgCache = map[string][]byte{}
)
