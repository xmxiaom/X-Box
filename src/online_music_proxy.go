package main

// 在线音乐：飞牛音乐协议代理（v1.3.144）
//
// 在 /var/run/trim_music.socket 上接管飞牛音乐后端，只拦截需要扩展的接口：
//   GET  /music/api/v1/search/track        官方结果后追加在线曲目（guid 以 online: 开头）
//   GET  /music/api/v1/track/stream        在线曲目 → 代理真实音频流（支持 Range 拖动）
//   GET  /music/api/v1/lyric/list          在线曲目歌词（多源聚合）
//   GET  /music/api/v1/track/lyrics        同上
//   GET  /music/api/v1/track/metadata      在线曲目元数据（播放器起播前读取）
//   GET  /music/api/v1/track/audio-info    同上
//   GET  /music/api/v1/static/cover        在线曲目封面兜底（占位图，保证不裂图）
// 其余请求原样透传到上游（本地曲库、歌单、收藏、播放历史等全部保持官方行为）。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// omAudioClient 在线音频流客户端：无整体超时（长音频流式代理），仅限制握手/首字节
var omAudioClient = &http.Client{Transport: &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	DialContext:           (&net.Dialer{Timeout: 8 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	TLSHandshakeTimeout:   12 * time.Second,
	ResponseHeaderTimeout: 20 * time.Second,
	MaxIdleConns:          32,
	IdleConnTimeout:       60 * time.Second,
	ForceAttemptHTTP2:     false,
}}

// omPlaceholderCover 1x1 灰色 PNG（封面兜底，保证客户端不裂图）
var omPlaceholderCover = []byte{
	0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d,
	0x49, 0x48, 0x44, 0x52, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53, 0xde, 0x00, 0x00, 0x00,
	0x0c, 0x49, 0x44, 0x41, 0x54, 0x78, 0x9c, 0x63, 0xf8, 0xcf, 0xc0, 0xf0,
	0x1f, 0x00, 0x05, 0x05, 0x02, 0x00, 0x5f, 0xc8, 0xe7, 0x41, 0x00, 0x00,
	0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae, 0x42, 0x60, 0x82,
}

// omHopHeaders 透传时需要剔除的逐跳头
var omHopHeaders = map[string]bool{
	"Connection": true, "Proxy-Connection": true, "Keep-Alive": true,
	"Proxy-Authenticate": true, "Proxy-Authorization": true, "Te": true,
	"Trailer": true, "Transfer-Encoding": true, "Upgrade": true,
}

// ServeHTTP 代理总入口：按路径分发拦截或透传
func (o *onlineMusic) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if rec := recover(); rec != nil {
			http.Error(w, "代理内部错误", 500)
		}
	}()
	p := r.URL.Path
	isGet := r.Method == "GET" || r.Method == "HEAD"

	switch {
	case p == "/_xbox/online/healthz":
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true,"service":"xbox-online-music"}`)

	case isGet && (p == "/music/api/v1/search/track" || strings.HasPrefix(p, "/music/api/v1/search/track/")):
		o.proxySearch(w, r)

	case isGet && (p == "/music/api/v1/track/stream" || strings.HasPrefix(p, "/music/api/v1/track/stream/")):
		guid := omExtractGUID(r, strings.TrimPrefix(p, "/music/api/v1/track/stream"))
		if omIsOnlineGUID(guid) {
			o.serveStream(w, r, guid)
		} else {
			o.passThrough(w, r)
		}

	case r.Method == "GET" && omIsLyricPath(p):
		guid := omExtractGUID(r, omLyricSubPath(p))
		if omIsOnlineGUID(guid) {
			o.serveLyric(w, r, p, guid)
		} else {
			o.passThrough(w, r)
		}

	case isGet && (p == "/music/api/v1/track/metadata" || strings.HasPrefix(p, "/music/api/v1/track/metadata/") || p == "/music/api/v1/track/audio-info"):
		sub := strings.TrimPrefix(p, "/music/api/v1/track/metadata")
		guid := omExtractGUID(r, sub)
		if omIsOnlineGUID(guid) {
			o.serveMetadata(w, r, guid)
		} else {
			o.passThrough(w, r)
		}

	case isGet && strings.HasPrefix(p, "/music/api/v1/static/cover"):
		sub := strings.TrimPrefix(p, "/music/api/v1/static/cover")
		guid := omExtractGUID(r, sub)
		if omIsOnlineGUID(guid) {
			o.serveCover(w, r, guid)
		} else {
			o.passThrough(w, r)
		}

	default:
		o.passThrough(w, r)
	}
}

// omIsLyricPath 是否歌词相关接口
func omIsLyricPath(p string) bool {
	return p == "/music/api/v1/lyric/list" || strings.HasPrefix(p, "/music/api/v1/lyric/list/") ||
		p == "/music/api/v1/track/lyrics" || strings.HasPrefix(p, "/music/api/v1/track/lyrics/") ||
		strings.HasPrefix(p, "/music/api/v1/detail/lyrics/")
}

// omLyricSubPath 歌词接口路径里携带 guid 的子段
func omLyricSubPath(p string) string {
	for _, pre := range []string{
		"/music/api/v1/lyric/list/",
		"/music/api/v1/track/lyrics/",
		"/music/api/v1/detail/lyrics/",
	} {
		if strings.HasPrefix(p, pre) {
			return strings.TrimPrefix(p, pre)
		}
	}
	if p == "/music/api/v1/lyric/list" || p == "/music/api/v1/track/lyrics" {
		return ""
	}
	return ""
}

// omExtractGUID 从路径子段或 query 参数中提取 guid（只认 online: 前缀）
func omExtractGUID(r *http.Request, sub string) string {
	sub = strings.TrimPrefix(strings.TrimSpace(sub), "/")
	if sub != "" {
		// 去掉可能的尾部斜杠
		sub = strings.TrimRight(sub, "/")
		if omIsOnlineGUID(sub) {
			return sub
		}
	}
	q := r.URL.Query()
	for _, k := range []string{"guid", "trackGUID", "trackGuid", "coverId", "id", "trackId"} {
		if v := strings.TrimSpace(q.Get(k)); omIsOnlineGUID(v) {
			return v
		}
	}
	return ""
}

// omKeyword 提取搜索关键词（官方前端用 q，部分客户端/验收用 keyword/query）
func omKeyword(r *http.Request) string {
	q := r.URL.Query()
	for _, k := range []string{"q", "keyword", "query"} {
		if v := strings.TrimSpace(q.Get(k)); v != "" {
			return v
		}
	}
	return ""
}

// client 当前上游客户端（未接管时为 nil）
func (o *onlineMusic) client() *http.Client {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.upstreamCli
}

// omCopyHeaders 复制请求/响应头（剔除逐跳头）
func omCopyHeaders(dst, src http.Header, extraDrop ...string) {
	drop := map[string]bool{}
	for _, k := range extraDrop {
		drop[strings.ToLower(k)] = true
	}
	for k, vs := range src {
		lk := strings.ToLower(k)
		if omHopHeaders[k] || omHopHeaders[http.CanonicalHeaderKey(lk)] || drop[lk] {
			continue
		}
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

// passThrough 原样透传到飞牛音乐上游
func (o *onlineMusic) passThrough(w http.ResponseWriter, r *http.Request) {
	cli := o.client()
	if cli == nil {
		http.Error(w, "飞牛音乐上游不可用", 502)
		return
	}
	u := *r.URL
	u.Scheme = "http"
	u.Host = "localhost"
	req, err := http.NewRequestWithContext(r.Context(), r.Method, u.String(), r.Body)
	if err != nil {
		http.Error(w, "构造上游请求失败", 500)
		return
	}
	req.Header = http.Header{}
	omCopyHeaders(req.Header, r.Header)
	req.Host = r.Host
	req.ContentLength = r.ContentLength
	resp, err := cli.Do(req)
	if err != nil {
		http.Error(w, "飞牛音乐上游请求失败："+err.Error(), 502)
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

// omUpstreamResp 上游响应快照
type omUpstreamResp struct {
	status int
	hdr    http.Header
	body   []byte
	err    error
}

// fetchUpstream 请求上游并读取完整响应（用于需要改写响应体的接口）
func (o *onlineMusic) fetchUpstream(cli *http.Client, r *http.Request) *omUpstreamResp {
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
	// 去掉 Accept-Encoding：避免上游返回 gzip 体导致 JSON 无法改写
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

// writeUpstream 把上游响应原样写给客户端
func writeUpstream(w http.ResponseWriter, up *omUpstreamResp) {
	if up.err != nil {
		http.Error(w, "上游请求失败："+up.err.Error(), 502)
		return
	}
	omCopyHeaders(w.Header(), up.hdr)
	w.WriteHeader(up.status)
	_, _ = w.Write(up.body)
}

// proxySearch 搜索接口：官方结果 + 在线曲目
func (o *onlineMusic) proxySearch(w http.ResponseWriter, r *http.Request) {
	kw := omKeyword(r)
	cli := o.client()
	// 上游请求与在线搜索并行（在线搜索自带超时，超时返回已到达的结果）
	upCh := make(chan *omUpstreamResp, 1)
	go func() { upCh <- o.fetchUpstream(cli, r) }()
	var online []*omTrack
	if kw != "" {
		if o.searchHook != nil {
			online = o.searchHook(r.Context(), kw)
		} else {
			online = o.searchOnline(r.Context(), kw)
		}
	}
	up := <-upCh
	if up.err != nil || up.status != 200 || kw == "" || len(online) == 0 {
		writeUpstream(w, up)
		return
	}
	merged, added := o.mergeSearchJSON(up.body, online)
	omCopyHeaders(w.Header(), up.hdr, "Content-Length", "Content-Encoding")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if added == 0 {
		w.WriteHeader(up.status)
		_, _ = w.Write(up.body)
		return
	}
	w.WriteHeader(up.status)
	_, _ = w.Write(merged)
	o.mu.Lock()
	o.stats.Search++
	o.stats.Merged += int64(added)
	o.mu.Unlock()
}

// mergeSearchJSON 把在线曲目追加到官方搜索结果 JSON 的 data.list 末尾，并更新 total。
// 返回 (合并后的 JSON, 实际追加条数)；无法识别的结构原样返回且追加 0 条。
func (o *onlineMusic) mergeSearchJSON(body []byte, online []*omTrack) ([]byte, int) {
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.UseNumber() // 保留大整数原样（避免 float64 科学计数法破坏客户端解析）
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return body, 0
	}
	if fmt.Sprint(doc["code"]) != "0" {
		return body, 0
	}
	data, ok := doc["data"].(map[string]any)
	if !ok {
		return body, 0
	}
	list, _ := data["list"].([]any)
	if list == nil {
		if _, exists := data["list"]; !exists {
			list = []any{}
		}
	}
	// 官方结果里已有的「歌名+歌手」不重复追加在线条目
	existing := map[string]bool{}
	for _, it := range list {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		t := omStr(m["title"])
		if t == "" {
			t = omStr(m["name"])
		}
		a := omTrackArtistFromJSON(m)
		if t != "" && a != "" {
			existing[omDedupeKey(t, a)] = true
		}
	}
	cfg := o.snapshotConfig()
	limit := cfg.OnlineLimit
	if limit <= 0 {
		limit = omDefaultLimit
	}
	added := 0
	seen := map[string]bool{}
	for _, t := range online {
		if t == nil || added >= limit {
			break
		}
		key := omDedupeKey(t.Name, t.Artist)
		if existing[key] || seen[key] {
			continue
		}
		seen[key] = true
		list = append(list, omBuildOnlineTrack(t, cfg.ShowSourceTag))
		added++
	}
	if added == 0 {
		return body, 0
	}
	data["list"] = list
	// 更新 total（官方字段为数字；缺失时不强行添加）
	if v, ok := data["total"]; ok {
		if n, err := strconv.Atoi(fmt.Sprint(v)); err == nil {
			data["total"] = n + added
		}
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return body, 0
	}
	return out, added
}

// omStr 任意 JSON 值转字符串
func omStr(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case nil:
		return ""
	default:
		return fmt.Sprint(x)
	}
}

// omTrackArtistFromJSON 取上游曲目对象的歌手名（artist 字段或 artists[]）
func omTrackArtistFromJSON(m map[string]any) string {
	if a := strings.TrimSpace(omStr(m["artist"])); a != "" {
		return a
	}
	if arr, ok := m["artists"].([]any); ok && len(arr) > 0 {
		if am, ok := arr[0].(map[string]any); ok {
			return strings.TrimSpace(omStr(am["name"]))
		}
		if s, ok := arr[0].(string); ok {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

// omBuildOnlineTrack 构造飞牛音乐客户端期望的在线曲目对象（字段与官方 VO 对齐）。
// markSource=true 时在标题前加来源标记（仅搜索结果使用，元数据/歌词等出口不加）。
func omBuildOnlineTrack(t *omTrack, markSource bool) map[string]any {
	guid := t.GUID
	title := t.Name
	if markSource {
		title = "[" + omSourceLabel(t.Source) + "] " + title
	}
	artist := t.Artist
	artists := []any{}
	if artist != "" {
		artists = append(artists, map[string]any{
			"guid": guid + ":artist:0", "name": artist, "coverId": nil,
		})
	}
	albumObj := map[string]any{
		"name": t.Album, "guid": guid + ":album", "artists": artists, "coverId": guid,
	}
	durMS := t.DurMS
	sum := sha256.Sum256([]byte(guid))
	specPath := hex.EncodeToString(sum[:]) + ".mp3"
	audioSpec := map[string]any{
		"path": specPath, "format": "mp3", "codec": "mp3", "container": "mp3",
		"duration": durMS, "size": 0,
	}
	return map[string]any{
		"guid": guid, "id": guid, "title": title, "name": title,
		"artist": artist, "artists": artists, "album": albumObj, "albumName": t.Album,
		"audioSpec": audioSpec,
		"duration":  durMS, "duration_ms": durMS, "durationMs": durMS,
		"duration_s": float64(durMS) / 1000.0,
		"codec":      "mp3", "codecName": "mp3", "format": "mp3", "ext": "mp3",
		"size": 0, "file_size": 0, "coverId": guid,
		"cover_url": "", "coverUrl": "", "coverURL": "",
		"source": t.Source, "is_online": true, "isFavorite": false, "isCue": false,
		"hasLyric": true, "genres": []any{}, "accessStatus": 0,
	}
}

// ---------- 在线音频流 ----------

// serveStream 代理在线音频流（支持 Range 拖动；直链失效自动刷新重试一次）
func (o *onlineMusic) serveStream(w http.ResponseWriter, r *http.Request, guid string) {
	t := o.omLookupTrack(guid)
	if t == nil {
		http.Error(w, "未知在线曲目", 404)
		return
	}
	var lastErr string
	for attempt := 0; attempt < 2; attempt++ {
		link, err := o.resolveTrackURL(r.Context(), t, attempt > 0)
		if err != nil {
			lastErr = err.Error()
			continue
		}
		resp, err := o.openAudio(r, link)
		if err != nil {
			lastErr = err.Error()
			continue
		}
		// 失效直链：4xx 或返回 HTML 错误页 → 刷新直链再试
		if resp.StatusCode == 403 || resp.StatusCode == 404 || resp.StatusCode == 410 ||
			strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/html") {
			resp.Body.Close()
			lastErr = fmt.Sprintf("直链返回 HTTP %d", resp.StatusCode)
			continue
		}
		if resp.StatusCode != 200 && resp.StatusCode != 206 {
			resp.Body.Close()
			lastErr = fmt.Sprintf("音频返回 HTTP %d", resp.StatusCode)
			continue
		}
		defer resp.Body.Close()
		// 播放过的在线歌曲自动缓存到配置的缓存目录（异步，不阻塞播放；同名文件不覆盖）
		o.startCacheTrack(t, link)
		h := w.Header()
		for _, k := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "Last-Modified", "ETag"} {
			if v := resp.Header.Get(k); v != "" {
				h.Set(k, v)
			}
		}
		if h.Get("Content-Type") == "" {
			h.Set("Content-Type", "audio/mpeg")
		}
		if h.Get("Accept-Ranges") == "" {
			h.Set("Accept-Ranges", "bytes")
		}
		w.WriteHeader(resp.StatusCode)
		var n int64
		if r.Method != "HEAD" {
			n, _ = io.Copy(w, resp.Body)
		}
		o.mu.Lock()
		o.stats.Stream++
		o.stats.UpBytes += n
		o.mu.Unlock()
		return
	}
	if lastErr == "" {
		lastErr = "未知原因"
	}
	http.Error(w, "在线音频获取失败："+lastErr, 502)
}

// openAudio 向上游音频地址发起请求（带 Range / UA / 站点 Referer）
func (o *onlineMusic) openAudio(r *http.Request, link string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(r.Context(), r.Method, link, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", dlDefaultUA)
	if ref := dlMusDirectReferer(link); ref != "" {
		req.Header.Set("Referer", ref)
	}
	if rng := strings.TrimSpace(r.Header.Get("Range")); rng != "" {
		req.Header.Set("Range", rng)
	}
	return omAudioClient.Do(req)
}

// ---------- 歌词 ----------

// omLyricPathKind 歌词接口类型（决定返回结构）
func omLyricPathKind(p string) string {
	switch {
	case p == "/music/api/v1/lyric/list" || strings.HasPrefix(p, "/music/api/v1/lyric/list/"):
		return "list"
	default:
		return "track"
	}
}

// serveLyric 在线曲目歌词：复用歌词整理板块的六源聚合（酷狗/网易云/酷我/咪咕/lrclib/ovh）
func (o *onlineMusic) serveLyric(w http.ResponseWriter, r *http.Request, p, guid string) {
	t := o.omLookupTrack(guid)
	text := ""
	if t != nil {
		text = o.lyricFor(r.Context(), t)
	}
	o.mu.Lock()
	o.stats.Lyric++
	o.mu.Unlock()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if omLyricPathKind(p) == "list" {
		list := []any{}
		preferred := ""
		if strings.TrimSpace(text) != "" {
			lg := guid + ":lyric"
			now := time.Now().Unix()
			list = append(list, map[string]any{
				"guid": lg, "content": text, "source": 2, "isLRC": true,
				"offset": 0, "createdAt": now, "updatedAt": now,
			})
			preferred = lg
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0, "msg": "ok",
			"data": map[string]any{"list": list, "preferred": preferred},
		})
		return
	}
	if strings.TrimSpace(text) == "" {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "ok", "data": map[string]any{}})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"code": 0, "msg": "ok",
		"data": map[string]any{"guid": guid, "lyric": text},
	})
}

// lyricFor 取在线曲目歌词（内存缓存优先；多源聚合后按「带时间轴 > 文本质量」挑最佳）
func (o *onlineMusic) lyricFor(ctx context.Context, t *omTrack) string {
	if t == nil {
		return ""
	}
	o.mu.Lock()
	if s, ok := o.lyrics[t.GUID]; ok {
		o.mu.Unlock()
		return s
	}
	o.mu.Unlock()
	res := lyricFetchAll(t.Artist, t.Name, float64(t.DurMS)/1000.0)
	best := ""
	bestScore := -1.0
	for _, r := range res {
		// 统一清洗（部分源返回带 BOM / [id:$...] / [offset:0] 标签或制作名单行）
		txt := strings.TrimPrefix(strings.TrimSpace(r.Text), "\ufeff")
		txt = lyricStripLRCTags(txt)
		txt = lyricStripMetaLines(txt)
		txt = lyricStripTrackInfoLine(txt, t.Name, t.Artist)
		txt = strings.TrimSpace(txt)
		if txt == "" {
			continue
		}
		score := lyricQuality(txt)
		if r.Synced || lyricCountTimestamps(txt) >= 3 {
			score += 1.0 // 同步歌词优先，播放器可逐行滚动
		}
		if score > bestScore {
			bestScore, best = score, txt
		}
	}
	if best != "" {
		o.mu.Lock()
		o.lyrics[t.GUID] = best
		o.trimTracksLocked()
		o.mu.Unlock()
		o.saveTracks()
	}
	return best
}

// ---------- 元数据 ----------

// serveMetadata 在线曲目元数据（track/metadata 与 track/audio-info）
func (o *onlineMusic) serveMetadata(w http.ResponseWriter, r *http.Request, guid string) {
	t := o.omLookupTrack(guid)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if t == nil {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "ok", "data": map[string]any{}})
		return
	}
	// 只读缓存歌词，不在此处触发联网取词（避免拖慢起播）
	o.mu.Lock()
	lyric := o.lyrics[guid]
	o.mu.Unlock()
	_ = json.NewEncoder(w).Encode(omBuildMetadataPayload(t, lyric))
}

// omBuildMetadataPayload 构造播放器 resolveTrackPlayback 期望的元数据载荷：
// data 里既有顶层 VO 字段，也有 data.track（含 genres/album/artists，缺任一项播放器会报错跳过）。
func omBuildMetadataPayload(t *omTrack, lyric string) map[string]any {
	vo := omBuildOnlineTrack(t, false)
	guid := t.GUID
	albumObj := vo["album"]
	artists := vo["artists"]
	track := map[string]any{
		"guid": guid, "id": guid, "title": vo["title"], "artists": artists,
		"album": albumObj, "genres": []any{}, "duration": vo["duration"],
		"coverId": guid, "coverUrl": "", "format": "mp3",
		"hasLyric": strings.TrimSpace(lyric) != "", "isFavorite": false,
		"isCue": false, "accessStatus": 0, "audioSpec": vo["audioSpec"],
	}
	data := map[string]any{}
	for k, v := range vo {
		data[k] = v
	}
	data["guid"] = guid
	data["id"] = guid
	data["album"] = albumObj
	data["audioSpec"] = vo["audioSpec"]
	data["track"] = track
	if lyric != "" {
		data["lyric"] = lyric
	}
	return map[string]any{"code": 0, "msg": "ok", "data": data}
}

// serveCover 在线曲目封面兜底（无封面源时返回占位图，保证客户端不裂图）
func (o *onlineMusic) serveCover(w http.ResponseWriter, r *http.Request, guid string) {
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Content-Length", strconv.Itoa(len(omPlaceholderCover)))
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.WriteHeader(200)
	if r.Method != "HEAD" {
		_, _ = w.Write(omPlaceholderCover)
	}
}

// ---------- X-Box 面板 API（在线音乐板块自身的搜索/试听/下载） ----------

// handleOnlineSearch GET /api/online/search?q=xxx
func (s *Server) handleOnlineSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		fail(w, 400, "请输入搜索关键词")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	tracks := om.searchOnline(ctx, q)
	items := make([]map[string]any, 0, len(tracks))
	for _, t := range tracks {
		items = append(items, map[string]any{
			"guid": t.GUID, "source": t.Source, "label": omSourceLabel(t.Source),
			"name": t.Name, "artist": t.Artist, "album": t.Album,
			"durMs": t.DurMS, "quality": t.Quality,
		})
	}
	ok(w, map[string]any{"items": items, "count": len(items), "q": q})
}

// handleOnlineStream GET /api/online/stream?guid=online:xxx（面板内试听，支持 Range）
func (s *Server) handleOnlineStream(w http.ResponseWriter, r *http.Request) {
	guid := strings.TrimSpace(r.URL.Query().Get("guid"))
	if !omIsOnlineGUID(guid) {
		http.Error(w, "缺少有效的在线曲目 guid", 400)
		return
	}
	om.serveStream(w, r, guid)
}

// handleOnlineDownload POST /api/online/download {guid}
// 把在线曲目加入音乐下载列表（复用现有直链下载/断点续传/去重）
func (s *Server) handleOnlineDownload(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 16<<10))
	if err != nil {
		fail(w, 400, "读取请求失败")
		return
	}
	var in struct {
		GUID string `json:"guid"`
	}
	if json.Unmarshal(body, &in) != nil || !omIsOnlineGUID(strings.TrimSpace(in.GUID)) {
		fail(w, 400, "缺少在线曲目信息")
		return
	}
	t := om.omLookupTrack(strings.TrimSpace(in.GUID))
	if t == nil {
		fail(w, 404, "曲目不存在")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	link, err := om.resolveTrackURL(ctx, t, false)
	if err != nil {
		fail(w, 502, "解析直链失败："+err.Error())
		return
	}
	cfg := loadDlConfig()
	st, dup, err := dlMusStartDedup(cfg, dlMusReq{
		Source: "direct", URL: link,
		Kw:   DlKwItem{Name: t.Name, Artist: t.Artist},
		Name: t.Name, Artist: t.Artist,
	})
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	dlPersistTouch()
	msg := "已加入下载列表"
	if dup {
		msg = "该歌曲已在下载列表中，无需重复添加"
	}
	ok(w, map[string]any{"task": st, "msg": msg, "dup": dup})
}
