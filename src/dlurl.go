package main

// 通用下载链接（直链）支持（v1.3.127）
//
// 背景：下载列表此前只能从搜索结果加入磁力，或搜索音乐后下载；用户希望直接
// 粘贴一个下载链接（HTTP/HTTPS 直链，或磁力链接）就能下载。
//
// 设计：直链任务复用 DlMusicTask 的任务表 / 并发槽 / 暂停续传 / 取消 / 持久化链路，
// 只用一个独立来源标记 source="url"，下载走通用流式落盘 dlURLStreamBody
// （不校验 mp3 头——直链可以是任意文件）。磁力链接继续走 /api/dl/start 原逻辑。
//
// 安全：SSRF 防护——禁止非 http/https 协议；下载目录必须落在已配置的可写目录内
// （safeDownloadDir），文件名从 URL path 提取并清洗，防目录穿越。

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	dlURLMaxLink  = 8 << 10   // 链接长度上限（8KB，够长 token 的直链）
	dlURLMaxName  = 180       // 文件名长度上限
	dlURLDefName  = "download"
	dlURLUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/122.0 Safari/537.36"
)

// dlURLKind 判断输入链接类型：magnet / url / 空。
func dlURLKind(s string) string {
	v := strings.TrimSpace(s)
	if v == "" {
		return ""
	}
	low := strings.ToLower(v)
	if strings.HasPrefix(low, "magnet:?xt=urn:btih:") {
		return "magnet"
	}
	if strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://") {
		u, err := url.Parse(v)
		if err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
			return "url"
		}
	}
	return ""
}

// dlURLFileName 从链接推断落地文件名：优先 URL path 末段，其次 Content-Disposition，
// 再退回查询参数，最后 download.ext；统一清洗掉路径分隔符与危险字符。
func dlURLFileName(rawURL, contentDisp string) string {
	var name string
	if u, err := url.Parse(rawURL); err == nil {
		name = path.Base(u.Path)
	}
	if name == "" || name == "." || name == "/" {
		name = ""
	}
	// 从 Content-Disposition 提取文件名：URL path 无扩展名时优先采用，
	// 这样 https://x/download?id=1 也能落盘成有扩展名的真实文件。
	cdName := ""
	if contentDisp != "" {
		if i := strings.Index(contentDisp, "filename="); i >= 0 {
			seg := strings.TrimSpace(contentDisp[i+len("filename="):])
			seg = strings.Split(seg, ";")[0]
			cdName = strings.Trim(seg, "\"' ")
		}
	}
	if cdName != "" && (name == "" || filepath.Ext(name) == "") {
		name = cdName
	}
	if name == "" || name == "." || name == "/" {
		return dlURLDefName
	}
	decoded, err := url.QueryUnescape(name)
	if err == nil {
		name = decoded
	}
	name = dlURLCleanName(name)
	if name == "" {
		return dlURLDefName
	}
	if len(name) > dlURLMaxName {
		ext := filepath.Ext(name)
		keep := dlURLMaxName - len(ext)
		if keep < 1 {
			keep = 1
		}
		name = name[:keep] + ext
	}
	return name
}

// dlURLCleanName 文件名清洗：去路径分隔符、控制字符与 Windows 非法字符；
// 保留中文与常见 Unicode（NAS 上文件名多为中文）。
func dlURLCleanName(s string) string {
	s = strings.TrimSpace(s)
	replacer := strings.NewReplacer("/", "_", "\\", "_", "..", "_",
		":", "_", "*", "_", "?", "_", "\"", "_", "<", "_", ">", "_", "|", "_")
	s = replacer.Replace(s)
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	return strings.Trim(strings.TrimSpace(b.String()), ". ")
}

// dlURLStart 提交一个 HTTP/HTTPS 直链下载任务（复用 DlMusicTask 的 source="url"）。
func dlURLStart(cfg DlConfig, rawURL, wantName string) (*DlMusicTask, bool, error) {
	rawURL = strings.TrimSpace(rawURL)
	if dlURLKind(rawURL) != "url" {
		return nil, false, fmt.Errorf("不是有效的下载直链（仅支持 http/https）")
	}
	if len(rawURL) > dlURLMaxLink {
		return nil, false, fmt.Errorf("链接过长")
	}
	dir := strings.TrimSpace(cfg.VideoDir)
	if dir == "" {
		dir = dlDefaultDir("video")
	}
	if dir == "" {
		return nil, false, fmt.Errorf("请先在「设置」里选择视频下载目录")
	}
	if _, safe := safeDownloadDir(dir); !safe {
		return nil, false, fmt.Errorf("下载目录不可用：%s", dir)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, false, fmt.Errorf("创建下载目录失败：%s", err.Error())
	}
	name := dlURLCleanName(wantName)
	if name == "" {
		name = dlURLFileName(rawURL, "")
	}
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	if base == "" {
		base = dlURLDefName
	}
	id := fmt.Sprintf("url%d", time.Now().UnixNano())
	dlMusInit()
	dlMusStore.mu.Lock()
	for _, ex := range dlMusStore.tasks {
		if ex != nil && ex.Source == "url" && ex.URL == rawURL &&
			ex.Status != "error" && ex.Status != "cancel" {
			dlMusStore.mu.Unlock()
			return ex, true, nil
		}
	}
	path := dlMusUniquePath(dir, name)
	st := &DlMusicTask{
		ID: id, Song: base, Artist: "", Source: "url", Path: path,
		Status: "pending", Dir: dir, At: time.Now(),
		URL: rawURL,
	}
	dlMusStore.tasks[id] = st
	dlMusStore.mu.Unlock()
	dlMusLaunch(st)
	return st, false, nil
}

// dlURLDoDownload 直链下载执行体：支持 Range 断点续传，任意文件类型。
func dlURLDoDownload(ctx context.Context, st *DlMusicTask, gen int) {
	defer dlMusRecoverPanic(st)
	defer dlMusEndRound(st, gen)
	finalize := func(status, errMsg string) {
		st.Status = status
		st.Err = errMsg
		st.At = time.Now()
	}
	link := strings.TrimSpace(st.URL)
	if link == "" {
		finalize("error", "下载链接为空")
		return
	}
	off := dlMusPartOffset(st)
	req, err := http.NewRequestWithContext(ctx, "GET", link, nil)
	if err != nil {
		finalize("error", err.Error())
		return
	}
	req.Header.Set("User-Agent", dlURLUserAgent)
	req.Header.Set("Accept", "*/*")
	if off > 0 {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(off, 10)+"-")
	}
	resp, err := dlHTTP.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			dlMusInterrupted(st, finalize)
		} else {
			finalize("error", "下载失败："+err.Error())
		}
		return
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		cd := resp.Header.Get("Content-Disposition")
		resp.Body.Close()
		finalize("error", fmt.Sprintf("HTTP %d（链接可能需要登录或已失效）%s",
			resp.StatusCode, cdHint(cd)))
		return
	}
	// 服务器忽略 Range（返回 200）时从头下，丢弃旧 .part
	if resp.StatusCode == http.StatusOK && off > 0 {
		off = 0
	}
	// 首次下载用响应头修正文件名（URL path 无扩展名时很有用）。
	// 必须在打开 .part 之前定好最终路径，避免下载到一半改路径。
	if off == 0 {
		if nm := dlURLFileName(link, resp.Header.Get("Content-Disposition")); nm != "" {
			st.Song = strings.TrimSuffix(nm, filepath.Ext(nm))
			if filepath.Ext(st.Path) == "" && filepath.Ext(nm) != "" {
				st.Path = strings.TrimSuffix(st.Path, filepath.Base(st.Path)) + nm
			}
		}
	}
	dlURLStreamBody(ctx, st, resp, finalize, off)
}

// cdHint 从 Content-Disposition 提取简短提示（帮助用户判断 404 原因）
func cdHint(cd string) string {
	if cd == "" {
		return ""
	}
	if nm := dlURLFileName("", cd); nm != dlURLDefName {
		return "（服务端返回：" + nm + "）"
	}
	return ""
}

// dlURLStreamBody 通用流式落盘：空体拦截 / 取消保留 .part / 完成 rename。
// 与 dlMusStreamBody 的差别：不校验 mp3 头，任意文件均可下载。
func dlURLStreamBody(ctx context.Context, st *DlMusicTask, resp *http.Response, finalize func(string, string), off int64) {
	defer resp.Body.Close()
	if resp.ContentLength == 0 && off == 0 {
		finalize("error", "响应为空（链接可能需要登录或已失效）")
		return
	}
	if off == 0 {
		st.Totals = resp.ContentLength
	}
	st.Bytes = off
	tmp := st.Path + ".part"
	flags := os.O_CREATE | os.O_WRONLY
	if off > 0 {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(tmp, flags, 0o644)
	if err != nil {
		finalize("error", "创建文件失败："+err.Error())
		return
	}
	buf := make([]byte, 64<<10)
	for {
		select {
		case <-ctx.Done():
			f.Close()
			if st.paused {
				finalize("paused", "")
			} else {
				os.Remove(tmp)
				finalize("cancel", "已取消")
			}
			return
		default:
		}
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := f.Write(buf[:n]); werr != nil {
				f.Close()
				finalize("error", "写文件失败："+werr.Error())
				return
			}
			st.Bytes += int64(n)
		}
		if rerr != nil {
			f.Close()
			if rerr == io.EOF {
				break
			}
			if ctx.Err() != nil {
				if st.paused {
					finalize("paused", "")
				} else {
					os.Remove(tmp)
					finalize("cancel", "已取消")
				}
				return
			}
			finalize("error", "传输中断："+rerr.Error())
			return
		}
	}
	if st.Bytes == 0 {
		os.Remove(tmp)
		finalize("error", "传输为空")
		return
	}
	if err := os.Rename(tmp, st.Path); err != nil {
		finalize("error", "落盘失败："+err.Error())
		return
	}
	finalize("ok", "")
}
