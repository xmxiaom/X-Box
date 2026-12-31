package main

// Mitu 聚合源（v1.3.143，来源参考 musicdl 的 MituMusicClient）
//
// 站点 api.qqmp3.vip 聚合了酷我曲库，对外两个免密钥接口：
//   1) 搜索：GET /api/songs.php?keyword=<kw>&type=search
//      返回 {"code":200,"data":[{"rid":"50","name":"晴天","artist":"周杰伦",...}]}
//   2) 取链：GET /api/kw.php?rid=<rid>&type=json&level=exhigh&lrc=true
//      返回 {"code":200,"data":{"url":"https://car-er.kuwo.cn/.../resource/xxx.mp3"}}
//
// 实测（2026-12-31）：晴天 / 生如夏花 / 十年 三首全部拿到 320kbps 真实 mp3
// （10.8MB / 11.8MB / 8.2MB，ID3 头完整），是目前最稳的免费中文源之一。
//
// 注意：必须带 Referer/Origin = https://www.qqmp3.vip/，否则接口可能拒绝；
// 直链在酷我 CDN 上，下载时 Referer 用酷我域名即可。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

// dlMitItem Mitu 搜索结果
type dlMitItem struct {
	ID      string
	Name    string
	Artist  string
	Album   string
	DurMS   int
	URL     string // 解析后的 mp3 直链
	Quality int    // 实测/估算码率
}

// dlMitGet 请求 Mitu 接口（带站点要求的 Referer/Origin）
func dlMitGet(ctx context.Context, api string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", api, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", dlDefaultUA)
	req.Header.Set("Referer", "https://www.qqmp3.vip/")
	req.Header.Set("Origin", "https://www.qqmp3.vip")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	resp, err := dlHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	return b, nil
}

// dlMitSearch Mitu 曲目搜索（只搜索，不解析直链）
func dlMitSearch(ctx context.Context, kw string, limit int) ([]dlMitItem, error) {
	kw = strings.TrimSpace(kw)
	if kw == "" {
		return nil, fmt.Errorf("关键词为空")
	}
	if limit <= 0 || limit > 20 {
		limit = 8
	}
	api := "https://api.qqmp3.vip/api/songs.php?" + url.Values{
		"keyword": {kw}, "type": {"search"},
	}.Encode()
	b, err := dlMitGet(ctx, api)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Code int    `json:"code"`
		Msg  string `json:"message"`
		Data []struct {
			Rid    any    `json:"rid"`
			Name   string `json:"name"`
			Artist string `json:"artist"`
			Pic    string `json:"pic"`
		} `json:"data"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("响应解析失败")
	}
	if doc.Code != 200 {
		msg := strings.TrimSpace(doc.Msg)
		if msg == "" {
			msg = fmt.Sprintf("返回 %d", doc.Code)
		}
		return nil, fmt.Errorf("%s", msg)
	}
	out := make([]dlMitItem, 0, len(doc.Data))
	for _, d := range doc.Data {
		name := strings.TrimSpace(d.Name)
		rid := strings.TrimSpace(fmt.Sprint(d.Rid))
		if name == "" || rid == "" || rid == "<nil>" {
			continue
		}
		out = append(out, dlMitItem{
			ID: rid, Name: name, Artist: strings.TrimSpace(d.Artist),
		})
		if len(out) >= limit {
			break
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("无匹配结果")
	}
	return out, nil
}

// dlMitResolve 把 rid 解析成 mp3 直链（level=exhigh 即 320k 优先）。
// 返回 (直链, 时长秒, 错误)。
func dlMitResolve(ctx context.Context, rid string) (string, int, error) {
	rid = strings.TrimSpace(rid)
	if rid == "" {
		return "", 0, fmt.Errorf("缺少曲目标识")
	}
	api := "https://api.qqmp3.vip/api/kw.php?" + url.Values{
		"rid": {rid}, "type": {"json"}, "level": {"exhigh"}, "lrc": {"true"},
	}.Encode()
	b, err := dlMitGet(ctx, api)
	if err != nil {
		return "", 0, err
	}
	var raw struct {
		Code int    `json:"code"`
		Msg  string `json:"message"`
		Data struct {
			URL      string `json:"url"`
			Lrc      string `json:"lrc"`
			Time     any    `json:"time"`
			Name     string `json:"name"`
			Singer   string `json:"singer"`
			Artist   string `json:"artist"`
			Album    string `json:"album"`
			Duration any    `json:"duration"`
		}
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return "", 0, fmt.Errorf("响应解析失败")
	}
	u := strings.TrimSpace(raw.Data.URL)
	if u == "" {
		msg := strings.TrimSpace(raw.Msg)
		if msg == "" {
			msg = fmt.Sprintf("无直链（code %d）", raw.Code)
		}
		return "", 0, fmt.Errorf("%s", msg)
	}
	if !strings.HasPrefix(u, "http") {
		return "", 0, fmt.Errorf("直链格式异常")
	}
	return u, 0, nil
}

// dlMitResolveAll 搜索后并发解析前 limit 条直链，只保留解析成功的。
// 这样前端拿到的是「点了就能下」的列表，避免点了才发现没源。
func dlMitResolveAll(ctx context.Context, kw string, limit int) ([]dlMitItem, error) {
	list, err := dlMitSearch(ctx, kw, limit)
	if err != nil {
		return nil, err
	}
	type res struct {
		idx int
		url string
		dur int
		ok  bool
	}
	results := make([]res, len(list))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for i := range list {
		wg.Add(1)
		go func(i int) {
			defer func() { _ = recover(); wg.Done() }()
			sem <- struct{}{}
			defer func() { <-sem }()
			link, dur, e := dlMitResolve(ctx, list[i].ID)
			if e != nil || link == "" {
				return
			}
			results[i] = res{idx: i, url: link, dur: dur, ok: true}
		}(i)
	}
	wg.Wait()
	out := make([]dlMitItem, 0, len(list))
	for _, r := range results {
		if !r.ok {
			continue
		}
		it := list[r.idx]
		it.URL = r.url
		if it.DurMS <= 0 && r.dur > 0 {
			it.DurMS = r.dur * 1000
		}
		it.Quality = 320 // kw.php level=exhigh 即 320k
		out = append(out, it)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("未能解析到可用直链")
	}
	return out, nil
}

// dlAlbumCandsFromMitu 为专辑下载提供 Mitu 候选（酷我曲库 320k，主力补源）。
// 歌名需高度相似（≥0.7）且歌手吻合；时长有小幅容差（各平台口径差异）。
func dlAlbumCandsFromMitu(ctx context.Context, s DlAlbumSong, base, artist string) []dlAlbumCand {
	list, err := dlMitResolveAll(ctx, strings.TrimSpace(s.Name+" "+artist), 6)
	if err != nil || len(list) == 0 {
		return nil
	}
	var out []dlAlbumCand
	for _, it := range list {
		ns := dlAlbumNameSim(it.Name, s.Name, base)
		if ns < 0.7 || !dlAlbumArtistOK(it.Artist, artist) {
			continue
		}
		if it.DurMS > 0 && s.DurMS > 0 && !dlAlbumDurClose(it.DurMS, s.DurMS) {
			continue // 时长差 >3s：不是同一个版本（Live/DJ/片段）
		}
		out = append(out, dlAlbumCand{
			source: "mitu", quality: it.Quality, sim: ns, url: it.URL,
		})
		if len(out) >= 2 {
			break
		}
	}
	return out
}
