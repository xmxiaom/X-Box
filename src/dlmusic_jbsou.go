package main

// 煎饼搜（jbsou.cn）公开聚合源（v1.3.138 全量下载用）：
//   - 一个入口聚合 QQ / 网易云 / 酷狗 / 酷我 四个源，解析出的直链多为 M800（320k mp3）；
//   - 协议：先 GET 首页拿 JS 写入的会话 cookie（document.cookie），
//     再 POST 首页（input/filter=name/type/page，Referer 带查询串）搜索；
//     结果里的 api.php?get=url&type=..&id=..&sign=..&t=.. 再 GET 会 302 到最终 mp3 直链。
// 该站有 cookie 校验（缺 cookie 时返回 {"code":403,"error":"请刷新页面后重试"}），
// 这里自动维持会话，403 时刷新 cookie 重试一次。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// dlHTTPSourceTimeout 解析取链等 JSON/跳转接口的单请求超时
const dlHTTPSourceTimeout = 15 * time.Second

const dlJbsouBase = "https://www.jbsou.cn/"

// dlJbsouItem 一条搜索结果
type dlJbsouItem struct {
	SongID string `json:"songid"`
	Name   string `json:"name"`
	Artist string `json:"artist"`
	URL    string `json:"url"` // 签名取链 api.php?get=url&...
}

var dlJbsouState struct {
	mu     sync.Mutex
	cookie string
}

var dlJbsouCookieRe = regexp.MustCompile(`document\.cookie\s*=\s*"([^"]+)"`)

// dlJbsouNewSession 拉首页拿 JS 写入的 cookie（name=value），并再访问一次确认会话
func dlJbsouNewSession(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", dlJbsouBase, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", dlDefaultUA)
	resp, err := dlHTTP.Do(req)
	if err != nil {
		return "", err
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	ck := ""
	if m := dlJbsouCookieRe.FindSubmatch(b); m != nil {
		ck = strings.SplitN(string(m[1]), ";", 2)[0]
	}
	if ck == "" {
		return "", fmt.Errorf("未取到会话 cookie")
	}
	// 带 cookie 再访问一次，建立会话（站点脚本 location.replace("/") 的效果）
	req2, err := http.NewRequestWithContext(ctx, "GET", dlJbsouBase, nil)
	if err != nil {
		return "", err
	}
	req2.Header.Set("User-Agent", dlDefaultUA)
	req2.Header.Set("Cookie", ck)
	if resp2, err := dlHTTP.Do(req2); err == nil {
		io.Copy(io.Discard, io.LimitReader(resp2.Body, 64<<10))
		resp2.Body.Close()
	}
	return ck, nil
}

// dlJbsouCookie 取（必要时刷新）会话 cookie
func dlJbsouCookie(ctx context.Context, refresh bool) (string, error) {
	dlJbsouState.mu.Lock()
	defer dlJbsouState.mu.Unlock()
	if refresh || dlJbsouState.cookie == "" {
		ck, err := dlJbsouNewSession(ctx)
		if err != nil {
			return "", err
		}
		dlJbsouState.cookie = ck
	}
	return dlJbsouState.cookie, nil
}

// dlJbsouSearch 聚合搜索：typ = qq / netease / kugou / kuwo
func dlJbsouSearch(ctx context.Context, typ, input string) ([]dlJbsouItem, error) {
	for attempt := 0; attempt < 2; attempt++ {
		ck, err := dlJbsouCookie(ctx, attempt > 0)
		if err != nil {
			return nil, err
		}
		form := url.Values{}
		form.Set("input", input)
		form.Set("filter", "name")
		form.Set("type", typ)
		form.Set("page", "1")
		req, err := http.NewRequestWithContext(ctx, "POST", dlJbsouBase, strings.NewReader(form.Encode()))
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", dlDefaultUA)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Referer", dlJbsouBase+"?name="+url.QueryEscape(input)+"&type="+typ)
		req.Header.Set("Origin", "https://www.jbsou.cn")
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		req.Header.Set("Cookie", ck)
		resp, err := dlHTTP.Do(req)
		if err != nil {
			return nil, err
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		var doc struct {
			Code  int           `json:"code"`
			Error string        `json:"error"`
			Data  []dlJbsouItem `json:"data"`
		}
		if json.Unmarshal(b, &doc) != nil {
			return nil, fmt.Errorf("响应解析失败")
		}
		if doc.Code == 200 {
			return doc.Data, nil
		}
		if doc.Code == 403 && attempt == 0 {
			continue // 会话过期：刷新 cookie 再试一次
		}
		msg := doc.Error
		if msg == "" {
			msg = fmt.Sprintf("返回 %d", doc.Code)
		}
		return nil, fmt.Errorf("%s", msg)
	}
	return nil, fmt.Errorf("搜索失败")
}

// dlJbsouResolve 把结果里的签名取链 api.php?... 解析为最终 mp3 直链
func dlJbsouResolve(ctx context.Context, rel string) (string, error) {
	rel = strings.TrimSpace(rel)
	if rel == "" {
		return "", fmt.Errorf("缺少取链地址")
	}
	full := rel
	if strings.HasPrefix(rel, "api.php") {
		full = dlJbsouBase + rel
	} else if strings.HasPrefix(rel, "/") {
		full = strings.TrimRight(dlJbsouBase, "/") + rel
	}
	ck, err := dlJbsouCookie(ctx, false)
	if err != nil {
		return "", err
	}
	// 不自动跟随：拿到 302 Location（最终 CDN 直链）
	client := &http.Client{
		Transport: dlHTTP.Transport,
		Timeout:   dlHTTPSourceTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, "GET", full, nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("User-Agent", dlDefaultUA)
		req.Header.Set("Referer", dlJbsouBase)
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		req.Header.Set("Cookie", ck)
		resp, err := client.Do(req)
		if err != nil {
			return "", err
		}
		loc := resp.Header.Get("Location")
		ct := strings.ToLower(resp.Header.Get("Content-Type"))
		io.Copy(io.Discard, io.LimitReader(resp.Body, 8<<10))
		resp.Body.Close()
		if loc != "" {
			if strings.HasPrefix(loc, "//") {
				loc = "https:" + loc
			}
			return loc, nil
		}
		if resp.StatusCode == 200 && strings.Contains(ct, "audio") {
			return full, nil
		}
		if attempt == 0 {
			// 会话可能过期：刷新后重试
			ck, _ = dlJbsouCookie(ctx, true)
		}
	}
	return "", fmt.Errorf("未解析到直链")
}
