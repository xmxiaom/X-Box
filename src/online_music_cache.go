package main

// 在线音乐：播放缓存（v1.3.148）
//
// 在飞牛音乐（经 X-Box 接管代理）里播放过的在线歌曲，自动把完整歌曲文件缓存
// 到用户配置的缓存目录，文件名为「歌手 - 歌名.mp3」（非法字符替换为下划线）。
// 规则：
//   - 缓存关闭或缓存目录为空时不缓存；
//   - 同名文件已存在且非空时跳过（绝不覆盖用户已有文件）；
//   - 先写 .part 临时文件，完整下载后原子改名；HTML 错误页/过小响应不落盘；
//   - 同一首歌并发播放只缓存一次（busy 去重）；
//   - 异步执行，不阻塞播放音频流。

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
)

// omCacheState 缓存任务的并发去重状态
var omCacheState = struct {
	mu   sync.Mutex
	busy map[string]bool
}{busy: map[string]bool{}}

// omCacheHTTP 缓存下载用 HTTP 客户端（测试可替换；无整体超时，靠 ctx 控制）
var omCacheHTTP = &http.Client{Transport: omAudioClient.Transport}

// omCacheMinSize 缓存文件最小字节数（过小视为错误页/损坏响应，不落盘）
const omCacheMinSize = 8 * 1024

// omSanitizeFileName 清理文件名中的路径分隔符与非法字符
func omSanitizeFileName(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '/' || r == '\\' || r == ':' || r == '*' || r == '?' || r == '"' ||
			r == '<' || r == '>' || r == '|' || r == '\n' || r == '\r' || r == '\t' ||
			unicode.IsControl(r):
			b.WriteRune('_')
		default:
			b.WriteRune(r)
		}
	}
	out := strings.Trim(b.String(), " .")
	// 限制长度（按字符，避免超长文件名）
	r := []rune(out)
	if len(r) > 120 {
		out = string(r[:120])
	}
	return strings.TrimSpace(out)
}

// omAudioExtFromURL 从音频地址推断扩展名（默认 .mp3）
func omAudioExtFromURL(u string) string {
	lu := strings.ToLower(u)
	if i := strings.IndexAny(lu, "?#"); i >= 0 {
		lu = lu[:i]
	}
	for _, ext := range []string{".flac", ".m4a", ".aac", ".ogg", ".wav", ".ape", ".wma"} {
		if strings.HasSuffix(lu, ext) {
			return ext
		}
	}
	return ".mp3"
}

// omCacheFileName 生成缓存文件名：歌手 - 歌名.mp3
func omCacheFileName(t *omTrack) string {
	if t == nil {
		return ""
	}
	name := strings.TrimSpace(t.Name)
	artist := strings.TrimSpace(t.Artist)
	base := name
	if artist != "" && name != "" {
		base = artist + " - " + name
	} else if name == "" {
		base = artist
	}
	base = omSanitizeFileName(base)
	if base == "" {
		base = "online-" + omSanitizeFileName(t.ID)
	}
	if base == "" {
		base = "online-track"
	}
	return base + omAudioExtFromURL(t.URL)
}

// startCacheTrack 播放成功后触发异步缓存（配置关闭/目录为空时直接返回）
func (o *onlineMusic) startCacheTrack(t *omTrack, link string) {
	if t == nil || link == "" || !strings.HasPrefix(link, "http") {
		return
	}
	cfg := o.snapshotConfig()
	if !cfg.CacheEnabled || strings.TrimSpace(cfg.CacheDir) == "" {
		return
	}
	dir := strings.TrimSpace(cfg.CacheDir)
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("在线音乐缓存异常：%v", rec)
			}
		}()
		o.cacheTrack(dir, t, link)
	}()
}

// cacheTrack 同步执行一次缓存下载（同歌并发去重；已存在跳过；原子落盘）
func (o *onlineMusic) cacheTrack(dir string, t *omTrack, link string) {
	if t == nil || strings.TrimSpace(dir) == "" || !strings.HasPrefix(link, "http") {
		return
	}
	final := filepath.Join(dir, omCacheFileName(t))
	if fi, err := os.Stat(final); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 {
		return // 已缓存（同名文件不覆盖）
	}
	key := t.GUID
	if key == "" {
		key = t.Source + "|" + t.ID + "|" + t.Name
	}
	omCacheState.mu.Lock()
	if omCacheState.busy == nil {
		omCacheState.busy = map[string]bool{}
	}
	if omCacheState.busy[key] {
		omCacheState.mu.Unlock()
		return
	}
	omCacheState.busy[key] = true
	omCacheState.mu.Unlock()
	defer func() {
		omCacheState.mu.Lock()
		delete(omCacheState.busy, key)
		omCacheState.mu.Unlock()
	}()

	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Printf("在线音乐缓存：创建目录失败 %s: %v", dir, err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", link, nil)
	if err != nil {
		return
	}
	req.Header.Set("User-Agent", dlDefaultUA)
	if ref := dlMusDirectReferer(link); ref != "" {
		req.Header.Set("Referer", ref)
	}
	resp, err := omCacheHTTP.Do(req)
	if err != nil {
		log.Printf("在线音乐缓存：下载失败 %s: %v", t.Name, err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 && resp.StatusCode != 206 {
		log.Printf("在线音乐缓存：HTTP %d %s", resp.StatusCode, t.Name)
		return
	}
	if ct := strings.ToLower(resp.Header.Get("Content-Type")); strings.Contains(ct, "text/html") {
		return // 错误页不缓存
	}
	tmp := final + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		log.Printf("在线音乐缓存：创建文件失败 %s: %v", tmp, err)
		return
	}
	buf := make([]byte, 256<<10)
	n, cpErr := io.CopyBuffer(f, resp.Body, buf)
	cErr := f.Close()
	if cpErr != nil || cErr != nil || n < omCacheMinSize {
		_ = os.Remove(tmp)
		if cpErr != nil {
			log.Printf("在线音乐缓存：写入失败 %s: %v", t.Name, cpErr)
		}
		return
	}
	if err := os.Rename(tmp, final); err != nil {
		_ = os.Remove(tmp)
		log.Printf("在线音乐缓存：落盘失败 %s: %v", final, err)
		return
	}
	log.Printf("在线音乐缓存：已缓存 %s（%d KB）", filepath.Base(final), n/1024)
}

// omAudioExtSet 音频缓存文件扩展名集合
var omAudioExtSet = map[string]bool{
	".mp3": true, ".flac": true, ".m4a": true, ".aac": true,
	".ogg": true, ".wav": true, ".ape": true, ".wma": true,
}

// omCountCacheDir 统计缓存目录里的音频文件数量与总字节（状态卡片展示用）
func omCountCacheDir(dir string) (count int, bytes int64) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return 0, 0
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, 0
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := strings.ToLower(e.Name())
		if strings.HasSuffix(name, ".part") {
			continue
		}
		if !omAudioExtSet[filepath.Ext(name)] {
			continue
		}
		if fi, err := e.Info(); err == nil {
			count++
			bytes += fi.Size()
		}
	}
	return count, bytes
}

// omCacheDebugString 测试/日志辅助
func omCacheDebugString(t *omTrack) string {
	return fmt.Sprintf("%s (%s)", omCacheFileName(t), t.GUID)
}
