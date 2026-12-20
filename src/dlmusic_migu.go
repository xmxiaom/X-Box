package main

// 咪咕音乐免费源（v1.3.138 全量下载用）：
//   - 搜索：pd.musicapp.migu.cn search_all.do（可行）
//   - 免费直链：app.c.nf.migu.cn MIGUM3.0 listen/v1.0，toneFlag=PQ（128k 免费，HQ 需登录）
// 仅当酷我/网易云找不到可用源时作为补源，提高专辑整张下载成功率。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// dlMigItem 咪咕搜索结果
type dlMigItem struct {
	ContentID   string
	CopyrightID string
	Name        string
	Artist      string
}

const dlMigAppUA = "Mozilla/5.0 (iPhone; CPU iPhone OS 16_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/16.0 Mobile/15E148 Safari/604.1"

func dlMigGet(ctx context.Context, api, referer string, extra map[string]string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", api, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", dlMigAppUA)
	req.Header.Set("Referer", referer)
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	resp, err := dlHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 2<<20))
}

// dlMigSearch 咪咕歌曲搜索
func dlMigSearch(ctx context.Context, kw string) ([]dlMigItem, error) {
	const sw = `{"song":1,"album":0,"singer":0,"tagSong":0,"mvSong":0,"songlist":0,"bestShow":1}`
	api := "https://pd.musicapp.migu.cn/MIGUM2.0/v1.0/content/search_all.do?text=" + url.QueryEscape(kw) +
		"&pageNo=1&pageSize=6&searchSwitch=" + url.QueryEscape(sw)
	b, err := dlMigGet(ctx, api, "https://m.music.migu.cn/", nil)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Code           string `json:"code"`
		SongResultData struct {
			Result []struct {
				ContentID   string `json:"contentId"`
				CopyrightID string `json:"copyrightId"`
				Name        string `json:"name"`
				Singers     []struct {
					Name string `json:"name"`
				} `json:"singers"`
			} `json:"result"`
		} `json:"songResultData"`
	}
	if json.Unmarshal(b, &doc) != nil {
		return nil, fmt.Errorf("响应解析失败")
	}
	if doc.Code != "000000" {
		return nil, fmt.Errorf("接口返回 %s", doc.Code)
	}
	out := make([]dlMigItem, 0, len(doc.SongResultData.Result))
	for _, r := range doc.SongResultData.Result {
		if r.ContentID == "" || strings.TrimSpace(r.Name) == "" {
			continue
		}
		var ns []string
		for _, s := range r.Singers {
			if n := strings.TrimSpace(s.Name); n != "" {
				ns = append(ns, n)
			}
		}
		out = append(out, dlMigItem{
			ContentID: r.ContentID, CopyrightID: r.CopyrightID,
			Name: r.Name, Artist: strings.Join(ns, "、"),
		})
	}
	return out, nil
}

// dlMigListenURL 取咪咕 PQ（128k）免费播放直链；需登录/版权受限时返回错误
func dlMigListenURL(ctx context.Context, it dlMigItem) (string, error) {
	api := "https://app.c.nf.migu.cn/MIGUM3.0/strategy/pc/listen/v1.0?scene=&netType=01&resourceType=2" +
		"&copyrightId=" + url.QueryEscape(it.CopyrightID) + "&contentId=" + url.QueryEscape(it.ContentID) + "&toneFlag=PQ"
	b, err := dlMigGet(ctx, api, "https://music.migu.cn/", map[string]string{"channel": "0146951", "uid": "1234"})
	if err != nil {
		return "", err
	}
	var doc struct {
		Code string `json:"code"`
		Data struct {
			URL  string `json:"url"`
			Info string `json:"info"`
		} `json:"data"`
	}
	if json.Unmarshal(b, &doc) != nil {
		return "", fmt.Errorf("响应解析失败")
	}
	u := strings.TrimSpace(doc.Data.URL)
	if u == "" {
		return "", fmt.Errorf("无免费直链（%s）", doc.Code)
	}
	if strings.HasPrefix(u, "//") {
		u = "https:" + u
	}
	// 咪咕直链里 + 需转义，否则 CDN 可能 403
	u = strings.ReplaceAll(u, "+", "%2B")
	return u, nil
}
