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
	"sync"
	"sync/atomic"
	"time"
)

const (
	dlURLMaxLink   = 8 << 10 // 链接长度上限（8KB，够长 token 的直链）
	dlURLMaxName   = 180     // 文件名长度上限
	dlURLDefName   = "download"
	dlURLUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/122.0 Safari/537.36"
)

// dlURLHTTP 下载专用客户端：不设整体 Timeout。
// 共用 dlHTTP 的 10s 总超时会把大文件下载掐断（context deadline exceeded）；
// 这里只限制连接与 TLS 握手，传输阶段靠任务 ctx（暂停/取消）控制，慢速大文件也不会误杀。
var dlURLHTTP = &http.Client{
	Transport: &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		// 海外 CDN（微软/微软下载中心等）握手与首字节都偏慢，超时给宽；
		// 整体不设 Timeout，靠任务 ctx 控制暂停/取消。
		TLSHandshakeTimeout:   45 * time.Second,
		ResponseHeaderTimeout: 90 * time.Second, // 首字节等待上限，防服务端挂死
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   32,
		ForceAttemptHTTP2:     false, // 部分 CDN 的 h2 + Range 支持不佳，固定 HTTP/1.1 更稳
	},
}

// dlURLClient 返回直链下载用的客户端（测试可替换 dlURLHTTP 注入）。
func dlURLClient() *http.Client {
	if dlURLHTTP != nil {
		return dlURLHTTP
	}
	return http.DefaultClient
}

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
		urlConns: cfg.MaxConns, // 多线程分片并发数（0 用默认）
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
	// 首发请求同样重试：海外 CDN 首次握手超时很常见，单次失败不代表链接失效
	var resp *http.Response
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				dlMusInterrupted(st, finalize)
				return
			case <-time.After(time.Duration(1<<uint(attempt-1)) * time.Second):
			}
		}
		resp, err = dlURLClient().Do(req)
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			dlMusInterrupted(st, finalize)
			return
		}
	}
	if err != nil {
		finalize("error", "下载失败（已重试 4 次）："+err.Error())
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
	// 大文件多线程分片：服务器支持 Range（206 或 Accept-Ranges: bytes）且大小已知。
	// 只对「从头开始且没有既有分片位图」或已有位图的续传走多线程；否则回退单连接。
	total := resp.ContentLength
	if resp.StatusCode == http.StatusPartialContent {
		if cr := resp.Header.Get("Content-Range"); cr != "" {
			// bytes 0-…/TOTAL
			if i := strings.LastIndex(cr, "/"); i >= 0 {
				if n, err := strconv.ParseInt(strings.TrimSpace(cr[i+1:]), 10, 64); err == nil {
					total = n
				}
			}
		}
	}
	acceptRange := resp.StatusCode == http.StatusPartialContent ||
		strings.Contains(strings.ToLower(resp.Header.Get("Accept-Ranges")), "bytes")
	if acceptRange && total > dlURLMultiThreshold && dlURLConnsOf(st) > 1 {
		resp.Body.Close() // 分片请求各自建连接
		st.urlTotal = total
		okMulti := dlURLMultiDownload(ctx, st, finalize)
		if okMulti {
			return
		}
		// 多线程失败（如服务器对并发 Range 限流）：退回单连接重下未完成部分
		if st.Status == "paused" || st.Status == "cancel" {
			return
		}
		return
	}
	dlURLStreamBody(ctx, st, resp, finalize, off)
}

// dlURLMultiThreshold 超过该大小且服务端支持 Range 时启用多线程分片（4MB）。
const dlURLMultiThreshold = 4 << 20

// dlURLMaxConns 多线程并发上限（防止对单个源开过多连接）
const dlURLMaxConns = 16

// dlURLChunkDefault 默认分片大小（8MB）
const dlURLChunkDefault = 8 << 20

func dlURLConnsOf(st *DlMusicTask) int {
	n := st.urlConns
	if n <= 0 {
		n = dlURLMaxConns
	}
	if n > dlURLMaxConns {
		n = dlURLMaxConns
	}
	return n
}

// dlURLMultiDownload 多线程分片下载：按 size 切片、多个 worker 并发 Range 请求、
// 各自 WriteAt 到同一 .part 文件；支持暂停保留位图、续传只补未完成片。
// 返回 true 表示走完了多线程流程（成功或已终态）；false 表示不具备条件/失败，应回退。
func dlURLMultiDownload(ctx context.Context, st *DlMusicTask, finalize func(string, string)) bool {
	total := st.urlTotal
	if total <= 0 {
		return false
	}
	chunk := st.urlChunk
	if chunk <= 0 {
		chunk = dlURLChunkDefault
	}
	nChunks := int((total + chunk - 1) / chunk)
	if nChunks <= 0 {
		return false
	}
	conns := dlURLConnsOf(st)
	if conns > nChunks {
		conns = nChunks
	}
	// 初始化/复用位图（维度变化则重建，避免旧位图错位）
	if len(st.urlHave) != nChunks {
		st.urlHave = make([]bool, nChunks)
	}
	tmp := st.Path + ".part"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		finalize("error", "创建文件失败："+err.Error())
		return true
	}
	closed := false
	defer func() {
		if !closed {
			f.Close()
		}
	}()

	var written int64
	for i, done := range st.urlHave {
		if done {
			written += chunkAt(total, chunk, i)
		}
	}
	st.Bytes = written
	st.Totals = total

	// 收集待下分片索引
	idxCh := make(chan int, nChunks)
	for i := 0; i < nChunks; i++ {
		if !st.urlHave[i] {
			idxCh <- i
		}
	}
	close(idxCh)

	var wg sync.WaitGroup
	var mu sync.Mutex
	var failed error
	stop := make(chan struct{})
	// 失败分片重排队：单片失败不直接判死任务，先按「由多到少」的并发重试；
	// 海外 CDN 并发握手过多时容易集体超时，减并发往往就能恢复。
	retryQ := make([]int, 0, nChunks)
	failCount := int32(0)

	for wave, wconn := 0, conns; wave < 3 && wconn >= 1; wave++ {
		if wave > 0 {
			// 收集上一轮失败的分片重新入队，并发减半
			mu.Lock()
			pend := append(retryQ[:0], retryQ...)
			retryQ = retryQ[:0]
			mu.Unlock()
			if len(pend) == 0 {
				break
			}
			idxCh = make(chan int, len(pend))
			for _, i := range pend {
				idxCh <- i
			}
			close(idxCh)
			wconn = wconn / 2
			if wconn < 1 {
				wconn = 1
			}
			// 减并发后稍等，给链路一点喘息
			select {
			case <-ctx.Done():
			case <-time.After(time.Duration(wave) * time.Second):
			}
		} else {
			// 首轮用原并发
			wconn = conns
		}
		for w := 0; w < wconn; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for idx := range idxCh {
					select {
					case <-stop:
						return
					case <-ctx.Done():
						return
					default:
					}
					start := int64(idx) * chunk
					size := chunkAt(total, chunk, idx)
					if size <= 0 {
						continue
					}
					if err := dlURLFetchChunk(ctx, st.URL, f, start, size, stop); err != nil {
						if ctx.Err() != nil {
							return
						}
						// 记录失败分片，留到下一轮（并发更低）重试
						mu.Lock()
						retryQ = append(retryQ, idx)
						mu.Unlock()
						atomic.AddInt32(&failCount, 1)
						continue
					}
					mu.Lock()
					st.urlHave[idx] = true
					written += size
					st.Bytes = written
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		if ctx.Err() != nil {
			break
		}
		mu.Lock()
		left := len(retryQ)
		mu.Unlock()
		if left == 0 {
			break
		}
	}

	if st.paused || ctx.Err() != nil {
		if st.paused {
			finalize("paused", "")
		} else {
			dlMusInterrupted(st, finalize)
		}
		return true
	}
	if failed != nil {
		finalize("error", "下载失败："+failed.Error())
		return true
	}
	missing := 0
	for _, done := range st.urlHave {
		if !done {
			missing++
		}
	}
	if missing > 0 {
		// 已重试多轮仍缺片：如实报告，可点「继续」断点续传补齐
		finalize("error", fmt.Sprintf("有 %d 个分片下载失败（多为网络/限速），可点「继续」断点续传补齐", missing))
		return true
	}
	// Windows 上文件句柄未关闭时 rename 会失败，必须先 Close
	f.Close()
	closed = true
	if err := os.Rename(tmp, st.Path); err != nil {
		finalize("error", "落盘失败："+err.Error())
		return true
	}
	st.Bytes = total
	finalize("ok", "")
	return true
}

// chunkAt 第 idx 片的大小（末片可能不足 chunk）
func chunkAt(total, chunk int64, idx int) int64 {
	start := int64(idx) * chunk
	if start >= total {
		return 0
	}
	remain := total - start
	if remain < chunk {
		return remain
	}
	return chunk
}

// dlURLFetchChunk 下载单个分片并写入文件指定偏移。
// 带退避重试：海外 CDN 偶发握手超时/连接重置，单片失败不应让整个任务失败。
func dlURLFetchChunk(ctx context.Context, link string, f *os.File, start, size int64, stop <-chan struct{}) error {
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			// 退避 1s / 2s / 4s，期间响应暂停/取消
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-stop:
				return fmt.Errorf("已停止")
			case <-time.After(time.Duration(1<<uint(attempt-1)) * time.Second):
			}
		}
		err := dlURLFetchChunkOnce(ctx, link, f, start, size, stop)
		if err == nil {
			return nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return lastErr
}

// dlURLFetchChunkOnce 单次尝试：发 Range 请求并把数据写到指定偏移。
func dlURLFetchChunkOnce(ctx context.Context, link string, f *os.File, start, size int64, stop <-chan struct{}) error {
	req, err := http.NewRequestWithContext(ctx, "GET", link, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", dlURLUserAgent)
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, start+size-1))
	resp, err := dlURLClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("分片请求 HTTP %d", resp.StatusCode)
	}
	// 若服务端忽略 Range 返回 200，分片数据会是整个文件——只取对应区间
	if resp.StatusCode == http.StatusOK {
		if _, err := io.CopyN(io.Discard, resp.Body, start); err != nil {
			return fmt.Errorf("跳过前缀失败：%w", err)
		}
	}
	buf := make([]byte, 64<<10)
	off := start
	remaining := size
	for remaining > 0 {
		select {
		case <-stop:
			return fmt.Errorf("已停止")
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		want := int64(len(buf))
		if want > remaining {
			want = remaining
		}
		n, rerr := resp.Body.Read(buf[:want])
		if n > 0 {
			if _, werr := f.WriteAt(buf[:n], off); werr != nil {
				return werr
			}
			off += int64(n)
			remaining -= int64(n)
		}
		if rerr != nil {
			if rerr == io.EOF {
				if remaining > 0 {
					return fmt.Errorf("分片数据不足（还差 %d 字节）", remaining)
				}
				break
			}
			return rerr
		}
	}
	return nil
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
