package main

// Audius 免费音乐源（v1.3.143）：
//
// Audius 是去中心化音乐平台，对外提供**免密钥**的公开 API，曲目由独立音乐人上传，
// 可完整试听/下载（非 VIP 限制的占位片段）。实测直链返回真实 mp3：
//   ID3 头完整、320kbps、6~10MB，与曲目时长对得上。
//
// 链路（三步）：
//  1) 节点发现：GET https://api.audius.co → {"data":["https://discoveryprovider...", ...]}
//     节点可能失效，缓存 10 分钟并逐个尝试；
//  2) 搜索：GET {host}/v1/tracks/search?query=<kw>&app_name=XBox
//  3) 播放直链：GET {host}/v1/tracks/<id>/stream?app_name=XBox
//     该端点 302 到 CDN 上的 mp3，下载时由 HTTP 客户端自动跟随。
//
// 该源的价值：中文流行曲库较弱，但**英文/电子/独立音乐覆盖极好且完全免费**，
// 与网易云（中文全）、酷我（免费直链）形成互补。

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

const dlAudAppName = "XBox"

// dlAudItem Audius 搜索结果（前端直接渲染）
type dlAudItem struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Artist string `json:"artist"`
	DurMS  int    `json:"durMs,omitempty"`
	URL    string `json:"url"` // 播放直链（stream 端点，下载时自动跟随 302）
}

// dlAudNodeCache 节点列表缓存（10 分钟）
var dlAudNodeCache struct {
	mu    sync.Mutex
	hosts []string
	at    time.Time
}

// dlAudNodes 取 Audius 可用发现节点；失败返回 nil（调用方按「源不可用」跳过）。
func dlAudNodes(ctx context.Context) []string {
	dlAudNodeCache.mu.Lock()
	if len(dlAudNodeCache.hosts) > 0 && time.Since(dlAudNodeCache.at) < 10*time.Minute {
		hosts := append([]string(nil), dlAudNodeCache.hosts...)
		dlAudNodeCache.mu.Unlock()
		return hosts
	}
	dlAudNodeCache.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, "GET", "https://api.audius.co", nil)
	if err != nil {
		return nil
	}
	req.Header.Set("User-Agent", dlDefaultUA)
	resp, err := dlHTTP.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil
	}
	var doc struct {
		Data []string `json:"data"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 512<<10)).Decode(&doc) != nil {
		return nil
	}
	var hosts []string
	for _, h := range doc.Data {
		h = strings.TrimRight(strings.TrimSpace(h), "/")
		if strings.HasPrefix(h, "https://") {
			hosts = append(hosts, h)
		}
	}
	if len(hosts) > 6 {
		hosts = hosts[:6]
	}
	if len(hosts) == 0 {
		return nil
	}
	dlAudNodeCache.mu.Lock()
	dlAudNodeCache.hosts, dlAudNodeCache.at = hosts, time.Now()
	dlAudNodeCache.mu.Unlock()
	return hosts
}

// dlAudSearch Audius 曲目搜索。
// 返回结果里的 URL 是 stream 端点（下载时 302 到 CDN 的 mp3）。
// 空关键词或全部节点失败时返回错误。
func dlAudSearch(ctx context.Context, kw string, limit int) ([]dlAudItem, error) {
	kw = strings.TrimSpace(kw)
	if kw == "" {
		return nil, fmt.Errorf("关键词为空")
	}
	if limit <= 0 || limit > 20 {
		limit = 10
	}
	hosts := dlAudNodes(ctx)
	if len(hosts) == 0 {
		return nil, fmt.Errorf("Audius 节点不可用")
	}
	var lastErr error
	for _, host := range hosts {
		q := url.Values{}
		q.Set("query", kw)
		q.Set("app_name", dlAudAppName)
		req, err := http.NewRequestWithContext(ctx, "GET", host+"/v1/tracks/search?"+q.Encode(), nil)
		if err != nil {
			lastErr = err
			continue
		}
		req.Header.Set("User-Agent", dlDefaultUA)
		resp, err := dlHTTP.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		resp.Body.Close()
		if resp.StatusCode != 200 {
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
			continue
		}
		var doc struct {
			Data []struct {
				ID       string `json:"id"`
				Title    string `json:"title"`
				Duration int    `json:"duration"` // 秒
				User     struct {
					Name string `json:"name"`
				} `json:"user"`
			} `json:"data"`
		}
		if json.Unmarshal(b, &doc) != nil {
			lastErr = fmt.Errorf("响应解析失败")
			continue
		}
		out := make([]dlAudItem, 0, len(doc.Data))
		for _, t := range doc.Data {
			if strings.TrimSpace(t.ID) == "" || strings.TrimSpace(t.Title) == "" {
				continue
			}
			out = append(out, dlAudItem{
				ID:     t.ID,
				Name:   t.Title,
				Artist: strings.TrimSpace(t.User.Name),
				DurMS:  t.Duration * 1000,
				URL:    host + "/v1/tracks/" + url.PathEscape(t.ID) + "/stream?app_name=" + dlAudAppName,
			})
			if len(out) >= limit {
				break
			}
		}
		return out, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("所有节点均失败")
	}
	return nil, lastErr
}

// dlAlbumCandsFromAudius 为专辑下载提供 Audius 候选（英文/独立音乐为主，可作补源）。
// 只取歌名与目标匹配的曲目；歌名必须是其中一段（避免把别的歌当真）。
func dlAlbumCandsFromAudius(ctx context.Context, s DlAlbumSong, base, artist string) []dlAlbumCand {
	list, err := dlAudSearch(ctx, strings.TrimSpace(s.Name+" "+artist), 10)
	if err != nil || len(list) == 0 {
		return nil
	}
	var out []dlAlbumCand
	for _, it := range list {
		ns := dlAlbumNameSim(it.Name, s.Name, base)
		if ns < 0.8 {
			continue // Audius 是开放曲库，同名翻唱多，阈值要更严
		}
		if !dlAlbumArtistOK(it.Artist, artist) {
			continue
		}
		if it.DurMS > 0 && s.DurMS > 0 && !dlAlbumDurClose(it.DurMS, s.DurMS) {
			continue // 时长明显不符：不是同一个版本
		}
		out = append(out, dlAlbumCand{
			source: "audius", quality: 320, sim: ns, url: it.URL,
		})
		if len(out) >= 2 {
			break
		}
	}
	return out
}
