package main

// 在线视频播放可靠性增强（v1.3.155）
//
// 手机/TV 端原生播放器（Flutter + ExoPlayer/AVPlayer/鸿蒙媒体）与 Web 端 hls.js
// 差异很大，结合实测与参考实现（fnmedia-ext）踩坑记录，这里补齐三类手机端硬伤：
//
//	1) AES-128 加密 HLS：部分移动端原生播放器拿到密钥后无法正确解密（直接「播放
//	   出错」）。改为：生成清单时按「原始分片序号」算好每片的密钥地址与 IV，并写进
//	   分片代理 URL（k/iv 参数）；代理分片时服务端取密钥并解出明文 TS 再回传，清单
//	   不再下发 #EXT-X-KEY（Web 端 hls.js 同样播放明文 TS）。删广告导致的分片序号
//	   位移（无显式 IV 时 IV=媒体序号）随之消除，因为 IV 是按原始序号预先算好的。
//	2) 源站/CDN 抖动：单次失败即回 502 会让原生播放器直接中断（Web 的 hls.js 会自
//	   己重试）。外站 GET（清单/分片/密钥/直链）统一做瞬时错误退避重试。
//	3) 起播首字节超时：飞牛 App 等 main.m3u8 首字节约 3 秒。play/info、play/play、
//	   stream 时后台预热并缓存生成好的清单，二次进入/刷新直接命中缓存；同时去掉主
//	   清单变体预检的一次额外回源（拍平变体时本来就拉了子清单，广告占位就地判坏线）。

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	ovRetryTries  = 3
	ovPLCacheTTL  = 5 * time.Minute
	ovPLCacheMax  = 80
	ovPLWaitMax   = 12 * time.Second // main.m3u8 等待在途构建的最长时间（随后自行构建）
	ovKeyCacheTTL = 30 * time.Minute
	ovKeyCacheMax = 256
)

var ovRetryBackoff = [ovRetryTries - 1]time.Duration{250 * time.Millisecond, 600 * time.Millisecond}

func ovRetryableStatus(code int) bool {
	switch code {
	case 429, 500, 502, 503, 504:
		return true
	}
	return false
}

func ovSleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// ovDoRetry 外站资源请求（GET/HEAD）：网络错误或 429/5xx 退避重试，最多 ovRetryTries 次。
// 成功（2xx/3xx 或不可重试状态码）即返回；最后一次仍失败则返回原始错误/响应交给调用方。
func ovDoRetry(ctx context.Context, cli *http.Client, method, remote, rng string) (*http.Response, error) {
	if method == "" {
		method = "GET"
	}
	var lastErr error
	for attempt := 0; attempt < ovRetryTries; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, remote, nil)
		if err != nil {
			return nil, err
		}
		ovSetMediaHeaders(req, remote)
		if rng != "" {
			req.Header.Set("Range", rng)
		}
		resp, err := cli.Do(req)
		if err == nil {
			if !ovRetryableStatus(resp.StatusCode) || attempt == ovRetryTries-1 {
				return resp, nil
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
		} else {
			lastErr = err
			if ctx.Err() != nil {
				return nil, err
			}
		}
		if attempt < ovRetryTries-1 && !ovSleepCtx(ctx, ovRetryBackoff[attempt]) {
			return nil, ctx.Err()
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("请求失败")
	}
	return nil, lastErr
}

// ---------- HLS AES-128 服务端解密 ----------

// ovSegCrypto 一个分片的解密参数（由生成清单时按原始播放顺序确定）
type ovSegCrypto struct {
	keyURI string // 绝对密钥地址（空 = 明文分片）
	iv     [16]byte
}

// ovCryptoPlan 一份播放列表的分片解密计划：按绝对分片地址分队列（同一地址多次出现也能对齐）
type ovCryptoPlan struct {
	byURI map[string][]ovSegCrypto
	next  map[string]int
}

func (p *ovCryptoPlan) take(absURI string) (ovSegCrypto, bool) {
	list, ok := p.byURI[absURI]
	if !ok || len(list) == 0 {
		return ovSegCrypto{}, false
	}
	i := p.next[absURI]
	if i >= len(list) {
		i = len(list) - 1
	}
	p.next[absURI] = i + 1
	return list[i], true
}

// ovAttrValue 解析 m3u8 标签属性（如 #EXT-X-KEY:METHOD=AES-128,URI="..."）。
// 仅匹配「行首冒号后 / 逗号后 / 空格后」的属性名，值可带双引号。
func ovAttrValue(line, key string) string {
	up := strings.ToUpper(line)
	k := strings.ToUpper(key) + "="
	idx := 0
	for {
		i := strings.Index(up[idx:], k)
		if i < 0 {
			return ""
		}
		i += idx
		if i == 0 || (line[i-1] != ':' && line[i-1] != ',' && line[i-1] != ' ' && line[i-1] != '\t') {
			idx = i + len(k)
			continue
		}
		rest := strings.TrimSpace(line[i+len(k):])
		if strings.HasPrefix(rest, `"`) {
			if j := strings.Index(rest[1:], `"`); j >= 0 {
				return rest[1 : 1+j]
			}
			return ""
		}
		if j := strings.Index(rest, ","); j >= 0 {
			return strings.TrimSpace(rest[:j])
		}
		return strings.TrimSpace(rest)
	}
}

// ovParseHexIV 解析 IV=0x... 十六进制 IV（不足 32 位左补 0）
func ovParseHexIV(s string) ([16]byte, bool) {
	var out [16]byte
	s = strings.TrimSpace(strings.ToLower(s))
	s = strings.TrimPrefix(s, "0x")
	if s == "" || len(s) > 32 {
		return out, false
	}
	if len(s)%2 == 1 {
		s = "0" + s
	}
	b, err := hex.DecodeString(s)
	if err != nil {
		return out, false
	}
	copy(out[16-len(b):], b)
	return out, true
}

// ovPlanHLSDecrypt 解析播放列表，为每个分片生成（密钥地址, IV）计划。
// 以下情况返回 nil（调用方退回原来的密钥标签透传方式，由端侧解密）：
//   - 没有 AES-128 加密；
//   - 含 #EXT-X-BYTERANGE / #EXT-X-MAP（单文件区间 / fMP4 初始化段，不适合按分片解密）；
//   - 不支持的加密方式（SAMPLE-AES 等）或密钥标签缺 URI / IV 非法。
func ovPlanHLSDecrypt(text, baseURL string) *ovCryptoPlan {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var base *url.URL
	if baseURL != "" {
		if u, err := url.Parse(baseURL); err == nil {
			base = u
		}
	}
	resolve := func(ref string) string {
		ref = strings.TrimSpace(ref)
		u, err := url.Parse(ref)
		if err != nil {
			return ref
		}
		if base != nil {
			u = base.ResolveReference(u)
		}
		return u.String()
	}
	plan := &ovCryptoPlan{byURI: map[string][]ovSegCrypto{}, next: map[string]int{}}
	mediaSeq := 0
	method, keyURI := "", ""
	var expIV [16]byte
	hasExpIV := false
	hasAES := false
	segIdx := 0
	for _, raw := range lines {
		t := strings.TrimSpace(raw)
		if t == "" {
			continue
		}
		if strings.HasPrefix(t, "#") {
			switch {
			case strings.HasPrefix(t, "#EXT-X-MEDIA-SEQUENCE:"):
				if n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(t, "#EXT-X-MEDIA-SEQUENCE:"))); err == nil && n >= 0 {
					mediaSeq = n
				}
			case strings.HasPrefix(t, "#EXT-X-BYTERANGE"), strings.HasPrefix(t, "#EXT-X-MAP"):
				return nil
			case strings.HasPrefix(t, "#EXT-X-KEY"):
				m := strings.ToUpper(ovAttrValue(t, "METHOD"))
				switch m {
				case "NONE", "":
					method, keyURI, hasExpIV = "", "", false
				case "AES-128":
					ku := ovAttrValue(t, "URI")
					if ku == "" {
						return nil
					}
					if ivs := ovAttrValue(t, "IV"); ivs != "" {
						iv, ok := ovParseHexIV(ivs)
						if !ok {
							return nil
						}
						expIV, hasExpIV = iv, true
					} else {
						hasExpIV = false
					}
					method, keyURI = "AES-128", resolve(ku)
					hasAES = true
				default:
					return nil
				}
			}
			continue
		}
		abs := resolve(t)
		sc := ovSegCrypto{}
		if method == "AES-128" {
			sc.keyURI = keyURI
			if hasExpIV {
				sc.iv = expIV
			} else {
				// 无显式 IV：IV = 媒体序号（按原始播放列表计数，删广告前）
				binary.BigEndian.PutUint64(sc.iv[8:], uint64(mediaSeq+segIdx))
			}
		}
		plan.byURI[abs] = append(plan.byURI[abs], sc)
		segIdx++
	}
	if !hasAES {
		return nil
	}
	return plan
}

// ovProxyURLDec 带服务端解密参数的分片代理地址（k=密钥地址 b64url，iv=16 字节 hex）
func ovProxyURLDec(mg, absURL, keyURI string, iv [16]byte) string {
	return ovOnlinePrefix + "/" + url.PathEscape(mg) + "/proxy?u=" + base64.RawURLEncoding.EncodeToString([]byte(absURL)) +
		"&k=" + base64.RawURLEncoding.EncodeToString([]byte(keyURI)) + "&iv=" + hex.EncodeToString(iv[:])
}

var (
	ovKeyMu    sync.Mutex
	ovKeyCache = map[string]ovCachedKey{}
)

type ovCachedKey struct {
	key []byte
	at  time.Time
}

// ovAESKey 取 AES-128 密钥（16 字节），带内存缓存与外站重试
func (o *onlineVideo) ovAESKey(ctx context.Context, keyURL string) ([]byte, error) {
	ovKeyMu.Lock()
	if e, ok := ovKeyCache[keyURL]; ok && time.Since(e.at) < ovKeyCacheTTL && len(e.key) == 16 {
		k := e.key
		ovKeyMu.Unlock()
		return k, nil
	}
	ovKeyMu.Unlock()
	resp, err := ovDoRetry(ctx, ovStreamHTTP, "GET", keyURL, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("密钥 HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return nil, err
	}
	if len(b) != 16 {
		return nil, fmt.Errorf("密钥长度异常 %d", len(b))
	}
	ovKeyMu.Lock()
	if len(ovKeyCache) >= ovKeyCacheMax {
		ovKeyCache = map[string]ovCachedKey{}
	}
	ovKeyCache[keyURL] = ovCachedKey{key: b, at: time.Now()}
	ovKeyMu.Unlock()
	return b, nil
}

// ovAES128Decrypt AES-128-CBC 解密并去 PKCS#7 填充（容错零填充）
func ovAES128Decrypt(cipherText, key, iv []byte) ([]byte, error) {
	if len(key) != 16 || len(iv) != 16 {
		return nil, fmt.Errorf("密钥/IV 长度异常")
	}
	if len(cipherText) == 0 || len(cipherText)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("密文长度异常 %d", len(cipherText))
	}
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(cipherText))
	cipher.NewCBCDecrypter(blk, iv).CryptBlocks(out, cipherText)
	// PKCS#7 去填充
	if n := int(out[len(out)-1]); n >= 1 && n <= aes.BlockSize && n <= len(out) {
		ok := true
		for _, c := range out[len(out)-n:] {
			if int(c) != n {
				ok = false
				break
			}
		}
		if ok {
			out = out[:len(out)-n]
		}
	}
	// 容错：个别打包器用零填充（去填充后长度不是 TS 包长整数倍时尝试裁掉尾部零字节）
	if len(out)%188 != 0 {
		z := len(out)
		for z > 0 && out[z-1] == 0 {
			z--
		}
		if z > 0 && z%188 == 0 {
			out = out[:z]
		}
	}
	return out, nil
}

// ovParseByteRange 解析单段 Range（bytes=start-end / bytes=start- / bytes=-suffix）
func ovParseByteRange(rng string, size int64) (int64, int64, bool) {
	rng = strings.ToLower(strings.TrimSpace(rng))
	if !strings.HasPrefix(rng, "bytes=") {
		return 0, 0, false
	}
	spec := strings.TrimSpace(strings.TrimPrefix(rng, "bytes="))
	if i := strings.Index(spec, ","); i >= 0 {
		spec = spec[:i]
	}
	parts := strings.SplitN(spec, "-", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	s, e := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	if s == "" {
		n, err := strconv.ParseInt(e, 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, false
		}
		if n > size {
			n = size
		}
		return size - n, size - 1, true
	}
	start, err := strconv.ParseInt(s, 10, 64)
	if err != nil || start < 0 {
		return 0, 0, false
	}
	end := size - 1
	if e != "" {
		if v, err2 := strconv.ParseInt(e, 10, 64); err2 == nil && v >= start {
			end = v
		}
	}
	return start, end, true
}

// ovServeProxyAES 代理 AES-128 分片：取密文（重试）→ 取密钥（缓存）→ 解密 → 回传明文 TS
// 返回 true 表示已处理请求。
func (o *onlineVideo) ovServeProxyAES(w http.ResponseWriter, r *http.Request, remote, keyParam, ivHex string) bool {
	kuRaw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(keyParam))
	if err != nil || len(kuRaw) == 0 {
		http.Error(w, "密钥地址非法", 400)
		return true
	}
	keyURL := string(kuRaw)
	if !strings.HasPrefix(keyURL, "http://") && !strings.HasPrefix(keyURL, "https://") {
		http.Error(w, "密钥地址非法", 400)
		return true
	}
	ivb, err := hex.DecodeString(strings.TrimSpace(ivHex))
	if err != nil || len(ivb) != 16 {
		http.Error(w, "IV 非法", 400)
		return true
	}
	ctx := r.Context()
	resp, err := ovDoRetry(ctx, ovStreamHTTP, "GET", remote, "")
	if err != nil {
		o.noteErr("分片获取失败：%v", err)
		http.Error(w, "资源获取失败："+err.Error(), 502)
		return true
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		o.noteErr("分片获取失败：上游 HTTP %d", resp.StatusCode)
		http.Error(w, fmt.Sprintf("资源获取失败：上游 HTTP %d", resp.StatusCode), 502)
		return true
	}
	cipherText, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		http.Error(w, "读取分片失败", 502)
		return true
	}
	key, err := o.ovAESKey(ctx, keyURL)
	if err != nil {
		o.noteErr("密钥获取失败：%v", err)
		http.Error(w, "密钥获取失败："+err.Error(), 502)
		return true
	}
	plain, err := ovAES128Decrypt(cipherText, key, ivb)
	if err != nil {
		o.noteErr("分片解密失败：%v", err)
		http.Error(w, "分片解密失败："+err.Error(), 502)
		return true
	}
	h := w.Header()
	h.Set("Content-Type", "video/mp2t")
	h.Set("Accept-Ranges", "bytes")
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Cache-Control", "no-store")
	total := int64(len(plain))
	if rng := strings.TrimSpace(r.Header.Get("Range")); rng != "" {
		start, end, ok := ovParseByteRange(rng, total)
		if ok {
			if start >= total || total == 0 {
				h.Set("Content-Range", fmt.Sprintf("bytes */%d", total))
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return true
			}
			if end >= total {
				end = total - 1
			}
			part := plain[start : end+1]
			h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
			h.Set("Content-Length", strconv.FormatInt(int64(len(part)), 10))
			w.WriteHeader(http.StatusPartialContent)
			if r.Method != "HEAD" {
				_, _ = w.Write(part)
			}
			o.ovCountProxy(int64(len(part)))
			return true
		}
	}
	h.Set("Content-Length", strconv.Itoa(len(plain)))
	w.WriteHeader(http.StatusOK)
	if r.Method != "HEAD" {
		_, _ = w.Write(plain)
	}
	o.ovCountProxy(total)
	return true
}

func (o *onlineVideo) ovCountProxy(n int64) {
	o.mu.Lock()
	o.stats.Proxy++
	o.stats.ProxyMB += n / (1 << 20)
	o.mu.Unlock()
}

// ---------- 清单缓存与后台预热 ----------

type ovPLCacheEntry struct {
	body string
	at   time.Time
}

// ovPLGet 取缓存的成品清单（已过滤去广告/改写/带解密参数）
func (o *onlineVideo) ovPLGet(mg string) (string, bool) {
	o.plMu.Lock()
	defer o.plMu.Unlock()
	e, ok := o.plCache[mg]
	if !ok || e.body == "" {
		return "", false
	}
	if time.Since(e.at) > ovPLCacheTTL {
		delete(o.plCache, mg)
		return "", false
	}
	return e.body, true
}

// ovPLPut 写入成品清单缓存（超过上限淘汰最旧一条）
func (o *onlineVideo) ovPLPut(mg, body string) {
	if mg == "" || body == "" {
		return
	}
	o.plMu.Lock()
	if o.plCache == nil {
		o.plCache = map[string]ovPLCacheEntry{}
	}
	if _, exists := o.plCache[mg]; !exists && len(o.plCache) >= ovPLCacheMax {
		var oldK string
		var oldT time.Time
		for k, e := range o.plCache {
			if oldK == "" || e.at.Before(oldT) {
				oldK, oldT = k, e.at
			}
		}
		if oldK != "" {
			delete(o.plCache, oldK)
		}
	}
	o.plCache[mg] = ovPLCacheEntry{body: body, at: time.Now()}
	o.plMu.Unlock()
}

// ovClearPlaylistCache 清空清单缓存（配置/源变更后调用）
func ovClearPlaylistCache() {
	ov.plMu.Lock()
	ov.plCache = nil
	ov.plMu.Unlock()
}

// ovPLBegin 登记某 mg 的构建中状态；owner=true 表示调用方负责构建并在结束后 ovPLEnd
func (o *onlineVideo) ovPLBegin(mg string) (chan struct{}, bool) {
	o.plMu.Lock()
	defer o.plMu.Unlock()
	if o.plFly == nil {
		o.plFly = map[string]chan struct{}{}
	}
	if ch, ok := o.plFly[mg]; ok {
		return ch, false
	}
	ch := make(chan struct{})
	o.plFly[mg] = ch
	return ch, true
}

func (o *onlineVideo) ovPLEnd(mg string) {
	o.plMu.Lock()
	if ch, ok := o.plFly[mg]; ok {
		delete(o.plFly, mg)
		close(ch)
	}
	o.plMu.Unlock()
}

// ovPrewarmPlaylist play/info、play/play、stream 时后台预热清单：
// App 客户端等 main.m3u8 首字节约 3 秒，提前构建并缓存可显著降低手机端「播放出错」。
// 测试环境（srv==nil）不启动后台协程。
func (o *onlineVideo) ovPrewarmPlaylist(mg string) {
	if mg == "" || o.srv == nil {
		return
	}
	if _, ok := o.ovPLGet(mg); ok {
		return
	}
	if _, owner := o.ovPLBegin(mg); !owner {
		return // 已有在途构建
	}
	go func() {
		defer func() {
			_ = recover()
			o.ovPLEnd(mg)
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		res := o.ovBuildPlaylist(ctx, mg)
		if res.body != "" {
			o.ovPLPut(mg, res.body)
		}
	}()
}

// ovPrewarmFirstEpisode 预热默认线路第一集的播放清单（剧集详情/片单/季列表时调用）。
// 剧集点击后默认从第 1 集起播最常见，提前预热让 main.m3u8 首字节直接命中缓存。
func (o *onlineVideo) ovPrewarmFirstEpisode(t *ovTitle) {
	if t == nil {
		return
	}
	li := ovDefaultLine(t)
	ln := ovClampLine(t, li)
	if ln == nil || len(ln.Episodes) == 0 {
		return
	}
	o.ovPrewarmPlaylist(ovMediaGUID("e", t.SourceID, t.VodID, li, 0))
}
