package main

// Jamendo 免费音乐源（v1.3.143）：
//
// Jamendo 是 CC 授权独立音乐库，公开 API 免密钥，曲目允许免费下载与播放。
// 实测直链返回真实 mp3（ID3 头完整，179~320kbps，6MB+），不是占位片段。
//
// 链路（两步）：
//  1) 搜索：GET https://api.jamendo.com/v3.0/tracks/
//     ?client_id=<id>&format=json&limit=N&search=<kw>&audioformat=mp32&include=musicinfo
//  2) 直链：结果里的 audio 字段（形如 https://prod-1.storage.jamendo.com/?trackid=..&format=mp31&from=app-..）
//     可直接 GET；audiodownload 字段是下载版，audio 为空时用它兜底。
//
// client_id 说明：Jamendo 官方文档示例用的是公开测试 id，这里内置多个按序尝试；
// 任一返回 status=success 且有结果就采用（失败的 id 结论会缓存 10 分钟，避免反复试）。
//
// 该源定位：英文/电子/独立/器乐覆盖好，中文流行几乎没有，作为网易云的补充源。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// dlJamItem Jamendo 搜索结果
type dlJamItem struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Artist string `json:"artist"`
	DurMS  int    `json:"durMs,omitempty"`
	URL    string `json:"url"` // mp3 直链
}

// dlJamClientIDs 公开可用 client_id（按序尝试；官方文档示例值）
var dlJamClientIDs = []string{"2c9a11b9", "b6747d04"}

// dlJamBadClients 已确认无结果的 client_id（带时间，10 分钟过期）
var dlJamBadClients struct {
	mu sync.Mutex
	at map[string]time.Time
}

// dlJamClientOK client_id 是否还可尝试
func dlJamClientOK(id string) bool {
	dlJamBadClients.mu.Lock()
	defer dlJamBadClients.mu.Unlock()
	t, ok := dlJamBadClients.at[id]
	return !ok || time.Since(t) > 10*time.Minute
}

// dlJamMarkBad 标记 client_id 无结果
func dlJamMarkBad(id string) {
	dlJamBadClients.mu.Lock()
	defer dlJamBadClients.mu.Unlock()
	if dlJamBadClients.at == nil {
		dlJamBadClients.at = map[string]time.Time{}
	}
	dlJamBadClients.at[id] = time.Now()
}

// dlJamFetch 用指定 client_id 查一次；返回结果列表与是否成功。
func dlJamFetch(ctx context.Context, cid, kw string, limit int) ([]dlJamItem, bool) {
	q := url.Values{}
	q.Set("client_id", cid)
	q.Set("format", "json")
	q.Set("limit", fmt.Sprintf("%d", limit))
	q.Set("search", kw)
	q.Set("audioformat", "mp32")
	q.Set("include", "musicinfo")
	q.Set("order", "relevance")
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
	b, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, false
	}
	var doc struct {
		Headers struct {
			Status string `json:"status"`
			Code   int    `json:"code"`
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
	if json.Unmarshal(b, &doc) != nil {
		return nil, false
	}
	if !strings.EqualFold(strings.TrimSpace(doc.Headers.Status), "success") {
		return nil, false
	}
	out := make([]dlJamItem, 0, len(doc.Results))
	for _, r := range doc.Results {
		name := strings.TrimSpace(r.Name)
		if name == "" {
			continue
		}
		// audio 优先（在线播放版）；为空时退 audiodownload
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
			ID:     fmt.Sprint(r.ID),
			Name:   name,
			Artist: strings.TrimSpace(r.ArtistName),
			DurMS:  r.Duration * 1000,
			URL:    link,
		})
	}
	return out, true
}

// dlJamSearch Jamendo 曲目搜索（多 client_id 兜底）。
// 全部 client_id 失败时返回错误，调用方按「源不可用」跳过。
func dlJamSearch(ctx context.Context, kw string, limit int) ([]dlJamItem, error) {
	kw = strings.TrimSpace(kw)
	if kw == "" {
		return nil, fmt.Errorf("关键词为空")
	}
	if limit <= 0 || limit > 20 {
		limit = 10
	}
	var lastErr error
	tried := 0
	for _, cid := range dlJamClientIDs {
		if !dlJamClientOK(cid) {
			continue
		}
		tried++
		list, ok := dlJamFetch(ctx, cid, kw, limit)
		if !ok {
			lastErr = fmt.Errorf("Jamendo 请求失败")
			continue
		}
		if len(list) == 0 {
			// 该 id 本次无结果：标记后换下一个
			dlJamMarkBad(cid)
			lastErr = fmt.Errorf("Jamendo 无匹配结果")
			continue
		}
		return list, nil
	}
	if tried == 0 {
		return nil, fmt.Errorf("Jamendo 暂不可用（客户端额度已用尽，稍后自动恢复）")
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("Jamendo 无结果")
	}
	return nil, lastErr
}

// dlAlbumCandsFromJamendo 为专辑下载提供 Jamendo 候选（英文/独立音乐补源）。
// Jamendo 是开放曲库，同名翻唱多，歌名阈值取 0.8，并要求时长吻合。
func dlAlbumCandsFromJamendo(ctx context.Context, s DlAlbumSong, base, artist string) []dlAlbumCand {
	list, err := dlJamSearch(ctx, strings.TrimSpace(s.Name+" "+artist), 10)
	if err != nil || len(list) == 0 {
		return nil
	}
	var out []dlAlbumCand
	for _, it := range list {
		ns := dlAlbumNameSim(it.Name, s.Name, base)
		if ns < 0.8 {
			continue
		}
		if !dlAlbumArtistOK(it.Artist, artist) {
			continue
		}
		if it.DurMS > 0 && s.DurMS > 0 && !dlAlbumDurClose(it.DurMS, s.DurMS) {
			continue
		}
		out = append(out, dlAlbumCand{source: "jamendo", quality: 192, sim: ns, url: it.URL})
		if len(out) >= 2 {
			break
		}
	}
	return out
}
