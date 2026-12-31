package main

// 在线音乐：多源聚合搜索与曲目注册（v1.3.144）
//
// 复用音乐下载板块已有的可用源（都已实测能拿到真实音频字节）：
//   mitu    —— 聚合酷我曲库 320k，中文覆盖好，搜索即带直链
//   kuwo    —— 酷我直搜，播放时再解析直链
//   netease —— 网易云搜索，免费曲走 outer url
//   audius  —— 去中心化曲库，英文/电子/独立
//   jamendo —— CC 授权独立曲库
// 统一转成 omTrack（guid = online:<source>:<id>），供飞牛音乐客户端识别与播放。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// omSourceNames 支持的在线源（顺序即合并去重时的优先级）
func omSourceNames() []string {
	return []string{"mitu", "kuwo", "netease", "audius", "jamendo"}
}

// omSourceLabel 来源中文名（标题前缀与面板展示）
func omSourceLabel(src string) string {
	switch src {
	case "mitu":
		return "Mitu"
	case "kuwo":
		return "酷我"
	case "netease":
		return "网易云"
	case "audius":
		return "Audius"
	case "jamendo":
		return "Jamendo"
	}
	return src
}

// omIsOnlineGUID 是否在线曲目 guid
func omIsOnlineGUID(guid string) bool {
	return strings.HasPrefix(guid, "online:")
}

// omGUID 生成在线曲目 guid
func omGUID(src, id string) string {
	return "online:" + src + ":" + id
}

// omParseGUID 解析 online:<source>:<id>
func omParseGUID(guid string) (src, id string, ok bool) {
	if !omIsOnlineGUID(guid) {
		return "", "", false
	}
	rest := guid[len("online:"):]
	i := strings.IndexByte(rest, ':')
	if i <= 0 || i == len(rest)-1 {
		return "", "", false
	}
	return rest[:i], rest[i+1:], true
}

// omDedupeKey 去重键：歌名 + 歌手（忽略大小写与首尾空白）
func omDedupeKey(name, artist string) string {
	return strings.ToLower(strings.TrimSpace(name)) + "|" + strings.ToLower(strings.TrimSpace(artist))
}

// omSourceFunc 单个源的搜索函数（返回候选，URL 可为空表示播放时再解析）
type omSourceFunc func(ctx context.Context, kw string) []*omTrack

// omSourceSearchers 各源搜索实现（按 omSourceNames 顺序）
func omSourceSearchers() map[string]omSourceFunc {
	return map[string]omSourceFunc{
		"mitu":    omSearchMitu,
		"kuwo":    omSearchKuwo,
		"netease": omSearchNetease,
		"audius":  omSearchAudius,
		"jamendo": omSearchJamendo,
	}
}

// searchOnline 并发搜索所有已启用在线源，最多等待配置的秒数（超时返回已到达的结果）。
// 结果按源优先级去重，并登记到曲目注册表（供官方客户端点播时反查）。
func (o *onlineMusic) searchOnline(ctx context.Context, kw string) []*omTrack {
	kw = strings.TrimSpace(kw)
	if kw == "" {
		return nil
	}
	o.mu.Lock()
	timeoutS := o.cfg.TimeoutS
	srcs := map[string]bool{}
	for k, v := range o.cfg.Sources {
		srcs[k] = v
	}
	o.mu.Unlock()
	if timeoutS <= 0 {
		timeoutS = omDefaultTimeout
	}
	names := omSourceNames()
	searchers := omSourceSearchers()
	type res struct {
		idx   int
		items []*omTrack
	}
	ch := make(chan res, len(names))
	pending := 0
	for i, name := range names {
		if !srcs[name] {
			continue
		}
		fn := searchers[name]
		if fn == nil {
			continue
		}
		pending++
		go func(i int, fn omSourceFunc) {
			defer func() { _ = recover(); ch <- res{idx: i} }()
			sctx, cancel := context.WithTimeout(ctx, time.Duration(timeoutS)*time.Second+2*time.Second)
			defer cancel()
			ch <- res{idx: i, items: fn(sctx, kw)}
		}(i, fn)
	}
	if pending == 0 {
		return nil
	}
	buckets := make([][]*omTrack, len(names))
	timer := time.NewTimer(time.Duration(timeoutS) * time.Second)
	defer timer.Stop()
	got := 0
collect:
	for got < pending {
		select {
		case r := <-ch:
			got++
			if r.items != nil {
				buckets[r.idx] = r.items
			}
		case <-timer.C:
			break collect
		case <-ctx.Done():
			break collect
		}
	}
	// 按源优先级去重合并
	seen := map[string]bool{}
	var out []*omTrack
	limit := o.snapshotConfig().OnlineLimit
	if limit <= 0 {
		limit = omDefaultLimit
	}
	for _, bucket := range buckets {
		for _, t := range bucket {
			if t == nil || strings.TrimSpace(t.Name) == "" || strings.TrimSpace(t.ID) == "" {
				continue
			}
			key := omDedupeKey(t.Name, t.Artist)
			if seen[key] {
				continue
			}
			seen[key] = true
			if t.GUID == "" {
				t.GUID = omGUID(t.Source, t.ID)
			}
			o.putTrack(t)
			out = append(out, t)
			if len(out) >= limit {
				break
			}
		}
		if len(out) >= limit {
			break
		}
	}
	if len(out) > 0 {
		o.saveTracks()
	}
	return out
}

// omTrackRelevant 用统一相关性规则过滤开放曲库结果（与音乐下载板块一致）
func omTrackRelevant(kw string, t *omTrack) bool {
	return dlFreeKwRelevant(kw, t.Name, t.Artist)
}

// omSearchMitu Mitu 搜索（搜索即解析直链）
func omSearchMitu(ctx context.Context, kw string) []*omTrack {
	list, err := dlMitResolveAll(ctx, kw, 5)
	if err != nil {
		return nil
	}
	out := make([]*omTrack, 0, len(list))
	for _, it := range list {
		t := &omTrack{
			GUID: omGUID("mitu", it.ID), Source: "mitu", ID: it.ID,
			Name: it.Name, Artist: it.Artist, Album: it.Album,
			DurMS: it.DurMS, Quality: it.Quality, URL: it.URL,
		}
		if !omTrackRelevant(kw, t) {
			continue
		}
		out = append(out, t)
	}
	return out
}

// omSearchKuwo 酷我搜索（直链在播放时通过 antiserver 解析）
func omSearchKuwo(ctx context.Context, kw string) []*omTrack {
	list, err := dlKwSearch(ctx, kw, 1)
	if err != nil {
		return nil
	}
	out := make([]*omTrack, 0, 6)
	for _, it := range list {
		if strings.TrimSpace(it.Rid) == "" {
			continue
		}
		t := &omTrack{
			GUID: omGUID("kuwo", it.Rid), Source: "kuwo", ID: it.Rid,
			Name: it.Name, Artist: it.Artist, Album: it.Album, DurMS: it.DurMS,
			Quality: 128,
		}
		if !omTrackRelevant(kw, t) {
			continue
		}
		out = append(out, t)
		if len(out) >= 6 {
			break
		}
	}
	return out
}

// omSearchNetease 网易云搜索（免版权费曲目走 outer url）
func omSearchNetease(ctx context.Context, kw string) []*omTrack {
	items, _, err := dlMusSearch(ctx, kw, 1)
	if err != nil {
		return nil
	}
	out := make([]*omTrack, 0, 4)
	for _, it := range items {
		if it.ID <= 0 || !it.CanDL {
			continue
		}
		t := &omTrack{
			GUID: omGUID("netease", fmt.Sprint(it.ID)), Source: "netease", ID: fmt.Sprint(it.ID),
			Name: it.Name, Artist: it.Artist, Album: it.Album, DurMS: it.DurMS, Quality: 128,
		}
		if !omTrackRelevant(kw, t) {
			continue
		}
		out = append(out, t)
		if len(out) >= 4 {
			break
		}
	}
	return out
}

// omSearchAudius Audius 搜索（stream 端点直链，下载/播放时自动跟随 302）
func omSearchAudius(ctx context.Context, kw string) []*omTrack {
	free := dlAudSearchFree(ctx, kw, 1)
	out := make([]*omTrack, 0, len(free))
	for _, it := range free {
		out = append(out, &omTrack{
			GUID: omGUID("audius", it.ID), Source: "audius", ID: it.ID,
			Name: it.Name, Artist: it.Artist, DurMS: it.DurMS, Quality: it.Quality, URL: it.URL,
		})
	}
	return out
}

// omSearchJamendo Jamendo 搜索
func omSearchJamendo(ctx context.Context, kw string) []*omTrack {
	free := dlJamSearchFree(ctx, kw, 1)
	out := make([]*omTrack, 0, len(free))
	for _, it := range free {
		out = append(out, &omTrack{
			GUID: omGUID("jamendo", it.ID), Source: "jamendo", ID: it.ID,
			Name: it.Name, Artist: it.Artist, DurMS: it.DurMS, Quality: it.Quality, URL: it.URL,
		})
	}
	return out
}

// jamTrackURL 用 Jamendo API 按 id 反查直链（注册表丢失或直链过期时兜底）
func jamTrackURL(ctx context.Context, id string) (string, error) {
	for _, cid := range dlJamClientIDs {
		if !dlJamClientOK(cid) {
			continue
		}
		list, ok := dlJamFetchByID(ctx, cid, id)
		if ok && len(list) > 0 && list[0].URL != "" {
			return list[0].URL, nil
		}
	}
	return "", fmt.Errorf("Jamendo 曲目不可用")
}

// dlJamFetchByID 按曲目 id 查询（Jamendo /tracks/?id=xxx）
func dlJamFetchByID(ctx context.Context, cid, id string) ([]dlJamItem, bool) {
	q := url.Values{}
	q.Set("client_id", cid)
	q.Set("format", "json")
	q.Set("id", id)
	q.Set("audioformat", "mp32")
	req, err := http.NewRequestWithContext(ctx, "GET", "https://api.jamendo.com/v3.0/tracks/?"+q.Encode(), nil)
	if err != nil {
		return nil, false
	}
	req.Header.Set("User-Agent", dlDefaultUA)
	req.Header.Set("Accept", "application/json")
	resp, err := dlHTTP.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, false
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, false
	}
	var doc struct {
		Headers struct {
			Status string `json:"status"`
		} `json:"headers"`
		Results []struct {
			ID            any    `json:"id"`
			Name          string `json:"name"`
			Duration      int    `json:"duration"`
			ArtistName    string `json:"artist_name"`
			Audio         string `json:"audio"`
			AudioDownload string `json:"audiodownload"`
		} `json:"results"`
	}
	if json.Unmarshal(b, &doc) != nil || !strings.EqualFold(doc.Headers.Status, "success") {
		return nil, false
	}
	out := make([]dlJamItem, 0, len(doc.Results))
	for _, r := range doc.Results {
		link := strings.TrimSpace(r.Audio)
		if link == "" {
			link = strings.TrimSpace(r.AudioDownload)
		}
		if link == "" {
			continue
		}
		if strings.HasPrefix(link, "//") {
			link = "https:" + link
		}
		out = append(out, dlJamItem{
			ID: fmt.Sprint(r.ID), Name: strings.TrimSpace(r.Name),
			Artist: strings.TrimSpace(r.ArtistName), DurMS: r.Duration * 1000, URL: link,
		})
	}
	return out, true
}

// omResolveTrackURL 取某条在线曲目的可播放直链（force=true 时重新解析，刷新过期直链）
func (o *onlineMusic) resolveTrackURL(ctx context.Context, t *omTrack, force bool) (string, error) {
	if t == nil {
		return "", fmt.Errorf("曲目不存在")
	}
	if !force && strings.HasPrefix(t.URL, "http") {
		return t.URL, nil
	}
	var link string
	var err error
	switch t.Source {
	case "mitu":
		var u string
		u, _, err = dlMitResolve(ctx, t.ID)
		link = u
	case "kuwo":
		link, err = dlKwResolveLink(ctx, t.ID)
	case "netease":
		link = "https://music.163.com/song/media/outer/url?id=" + url.QueryEscape(t.ID) + ".mp3"
	case "audius":
		hosts := dlAudNodes(ctx)
		if len(hosts) == 0 {
			err = fmt.Errorf("Audius 节点不可用")
		} else {
			link = hosts[0] + "/v1/tracks/" + url.PathEscape(t.ID) + "/stream?app_name=" + dlAudAppName
		}
	case "jamendo":
		link, err = jamTrackURL(ctx, t.ID)
	default:
		err = fmt.Errorf("不支持的在线源 %s", t.Source)
	}
	if err != nil || !strings.HasPrefix(link, "http") {
		if err == nil {
			err = fmt.Errorf("未解析到可用直链")
		}
		return "", err
	}
	o.updateTrackURL(t.GUID, link)
	t.URL = link
	return link, nil
}

// omResolveFromGUID 注册表查不到时按 guid 反查曲目信息（重启后直接点播旧 guid 的兜底）
func (o *onlineMusic) resolveFromGUID(guid string) *omTrack {
	src, id, ok := omParseGUID(guid)
	if !ok {
		return nil
	}
	// 去掉可能携带的子 guid 尾巴（:lyric / :album / :artist）
	for _, suf := range []string{":album", ":lyric", ":artist"} {
		if i := strings.Index(id, suf); i > 0 {
			id = id[:i]
		}
	}
	t := &omTrack{GUID: omGUID(src, id), Source: src, ID: id}
	o.mu.Lock()
	if saved := o.tracks[t.GUID]; saved != nil {
		cp := *saved
		o.mu.Unlock()
		return &cp
	}
	o.mu.Unlock()
	return t
}

// omLookupTrack 先查注册表，再按 guid 反查
func (o *onlineMusic) omLookupTrack(guid string) *omTrack {
	if t := o.getTrack(guid); t != nil {
		return t
	}
	return o.resolveFromGUID(guid)
}

// omResetOnlineForTest 重置全局管理器状态（测试用）
func omResetOnlineForTest() {
	om.mu.Lock()
	defer om.mu.Unlock()
	om.cfg = omDefaultConfig()
	om.running = false
	om.errMsg = ""
	om.stats = omStats{}
	om.tracks = map[string]*omTrack{}
	om.trackOrder = nil
	om.lyrics = map[string]string{}
	om.dataDir = ""
	om.upstreamCli = nil
	om.ln, om.srv, om.srvDone = nil, nil, nil
}
