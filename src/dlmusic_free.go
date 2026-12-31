package main

// 免费音乐源统一模式（v1.3.143）
//
// 背景：音乐下载原本只有「网易云 + 酷我 + 煎饼搜 + 咪咕」四条路，
// 其中咪咕的 listen 接口实测已失效（返回 code=000000 但 url 为空），
// 酷我/网易云对 VIP 曲也无能为力。为了提升命中率，本节新增多个**真正能取到
// 真实音频字节**的免费源，并用统一结构对外暴露，避免每个源各写一套渲染逻辑。
//
// 已实测可用的源（2026-12-31 实测，均返回完整 mp3，非占位片段）：
//   - mitu    ：api.qqmp3.vip，聚合酷我曲库，实测 3/3 命中 320kbps（8~12MB）
//   - audius  ：去中心化免费曲库，stream 直链 320kbps，英文/电子覆盖好
//   - jamendo ：CC 授权独立音乐库，直链 179~320kbps，器乐/独立覆盖好
//
// 已实测失效，**不要恢复**（避免重复踩坑）：
//   - GDStudio 音乐台：带正确签名（VERSION 2026.09.25）仍返回 403
//   - TuneHub：域名 tunehub.sayqz.com 解析失败
//   - Meting 公共实例：api.injahow.cn / api.qijieya.cn / api.i-meto.com 等全部失效
//   - 酷狗 trackercdn / QQ vkey 直连：取链返回空（平台已收紧）

import (
	"context"
	"strings"
	"sync"
)

// dlMusicFreeItem 免费源统一搜索结果（前端按 source 分组渲染）
type dlMusicFreeItem struct {
	Source  string `json:"source"`            // mitu / audius / jamendo
	ID      string `json:"id,omitempty"`      // 源内标识
	Name    string `json:"name"`              // 歌名
	Artist  string `json:"artist,omitempty"`  // 歌手
	Album   string `json:"album,omitempty"`   // 专辑（可选）
	DurMS   int    `json:"durMs,omitempty"`   // 时长（毫秒，0=未知）
	URL     string `json:"url"`               // 可直接 GET 的音频地址（Audius 为 stream 端点，下载时自动跟随 302）
	Quality int    `json:"quality,omitempty"` // 展示用码率（kbps，0=未知）
}

// dlFreeSourceLabel 免费源中文名（前端与日志共用）
func dlFreeSourceLabel(src string) string {
	switch src {
	case "mitu":
		return "Mitu 聚合"
	case "audius":
		return "Audius"
	case "jamendo":
		return "Jamendo"
	case "kuwo":
		return "酷我"
	case "netease":
		return "网易云"
	case "jbsou":
		return "煎饼搜"
	case "migu":
		return "咪咕"
	}
	return src
}

// dlFreeKwRelevant 判断免费源结果是否与搜索关键词相关。
// Audius / Jamendo 是开放曲库，关键词对不上时也会返回一堆无关曲目；
// 若不过滤，中文歌搜索会被随机英文结果刷屏，反而误导用户。
// 规则：关键词按空白切分，token 出现在歌名或歌手里即算命中，
// 多 token 时要求命中数 ≥ 一半（至少 1 个）。歌名歌手都为空判不相关。
func dlFreeKwRelevant(kw, name, artist string) bool {
	kw = strings.ToLower(strings.TrimSpace(kw))
	if kw == "" {
		return true
	}
	hay := strings.ToLower(strings.TrimSpace(name + " " + artist))
	if hay == "" {
		return false
	}
	tokens := strings.Fields(kw)
	if len(tokens) == 0 {
		return true
	}
	hit := 0
	for _, t := range tokens {
		if strings.Contains(hay, t) {
			hit++
		}
	}
	need := (len(tokens) + 1) / 2
	if need < 1 {
		need = 1
	}
	return hit >= need
}

// dlAudSearchFree Audius 搜索结果转统一结构（供搜索接口并发调用）。
// 只取歌名非空且与关键词相关的条目；失败返回 nil（前端该块不显示，不影响其它源）。
func dlAudSearchFree(ctx context.Context, kw string, page int) []dlMusicFreeItem {
	if page > 1 {
		return nil // Audius 搜索接口不支持分页，只在第一页展示
	}
	list, err := dlAudSearch(ctx, kw, 8)
	if err != nil || len(list) == 0 {
		return nil
	}
	out := make([]dlMusicFreeItem, 0, len(list))
	for _, it := range list {
		name := strings.TrimSpace(it.Name)
		if name == "" || strings.TrimSpace(it.URL) == "" {
			continue
		}
		if !dlFreeKwRelevant(kw, name, it.Artist) {
			continue
		}
		out = append(out, dlMusicFreeItem{
			Source: "audius", ID: it.ID, Name: name, Artist: it.Artist,
			DurMS: it.DurMS, URL: it.URL, Quality: 320,
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// dlJamSearchFree Jamendo 搜索结果转统一结构（同样做相关性过滤）。
func dlJamSearchFree(ctx context.Context, kw string, page int) []dlMusicFreeItem {
	if page > 1 {
		return nil
	}
	list, err := dlJamSearch(ctx, kw, 8)
	if err != nil || len(list) == 0 {
		return nil
	}
	out := make([]dlMusicFreeItem, 0, len(list))
	for _, it := range list {
		name := strings.TrimSpace(it.Name)
		if name == "" || strings.TrimSpace(it.URL) == "" {
			continue
		}
		if !dlFreeKwRelevant(kw, name, it.Artist) {
			continue
		}
		out = append(out, dlMusicFreeItem{
			Source: "jamendo", ID: it.ID, Name: name, Artist: it.Artist,
			DurMS: it.DurMS, URL: it.URL, Quality: 192,
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// dlMitSearchFree Mitu 搜索结果（已含可用直链）转统一结构。
// 只返回成功换到直链且与关键词相关的条目，避免前端点了才发现下不了。
func dlMitSearchFree(ctx context.Context, kw string, page int) []dlMusicFreeItem {
	if page > 1 {
		return nil
	}
	list, err := dlMitResolveAll(ctx, kw, 6)
	if err != nil || len(list) == 0 {
		return nil
	}
	out := make([]dlMusicFreeItem, 0, len(list))
	for _, it := range list {
		if strings.TrimSpace(it.URL) == "" {
			continue
		}
		if !dlFreeKwRelevant(kw, it.Name, it.Artist) {
			continue
		}
		out = append(out, dlMusicFreeItem{
			Source: "mitu", ID: it.ID, Name: it.Name, Artist: it.Artist,
			Album: it.Album, DurMS: it.DurMS, URL: it.URL, Quality: it.Quality,
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// dlAllFreeSearch 并发向全部免费源取结果，用于「一个关键词搜全部免费源」。
// 任一源失败只影响自己那一块（返回 nil），不影响其它源。
func dlAllFreeSearch(ctx context.Context, kw string, page int) []dlMusicFreeItem {
	type job struct {
		fn func(context.Context, string, int) []dlMusicFreeItem
	}
	jobs := []job{{fn: dlMitSearchFree}, {fn: dlAudSearchFree}, {fn: dlJamSearchFree}}
	results := make([][]dlMusicFreeItem, len(jobs))
	var wg sync.WaitGroup
	for i := range jobs {
		wg.Add(1)
		go func(i int) {
			defer func() { _ = recover(); wg.Done() }()
			results[i] = jobs[i].fn(ctx, kw, page)
		}(i)
	}
	wg.Wait()
	var out []dlMusicFreeItem
	for _, r := range results {
		out = append(out, r...)
	}
	return out
}
