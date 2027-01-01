package main

// 在线视频 HLS(m3u8) 去广告（v1.3.151）
//
// 很多苹果 CMS 资源站会在正片 m3u8 里插入广告段（片头/中插），常见形态：
//   1) #EXT-X-DISCONTINUITY 夹住一小段：广告分片来自其它域名/绝对路径/其它目录
//      （如 360 的 vod.360zyx.vip、量子 /2026xxxx/xxx_lz/...），或与正片同 CDN
//      但单独成块且很短（如非凡 17~25 秒、4~7 段）；
//   2) SCTE-35 标记（#EXT-X-CUE-OUT ... #EXT-X-CUE-IN）之间的分片；
//   3) 分片 URL 带广告关键字（/ad/、advert、guanggao、preroll 等）；
//   4) 极少数源把「一段循环播放的广告」当播放列表（分片高度重复或全是广告 URL）。
// 手机原生播放器（ExoPlayer/AVPlayer）遇到广告段容易卡在广告上循环，网页端 hls.js
// 也会先播广告。这里在清单层直接剥掉广告分片，不重编码、不碰正片。
//
// 安全原则（与 fnmedia-ext 对齐）：不确定不删；过滤后若分片为 0 或删得过多
// （超过一半），放弃过滤返回原清单，绝不因去广告导致不能播放。
// 另外静态点播清单若缺少 #EXT-X-ENDLIST，原生播放器会把它当直播在播完后回到
// 开头循环（广告段因此反复播放），这里统一补上 ENDLIST。

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var (
	// 广告分片 URL 特征（路径关键字，小写匹配）
	ovAdURLWordsRe = regexp.MustCompile(`(?i)(/ad/|/ads/|/adv/|advert|guanggao|preroll|/promo/|/gg/|sponsor/)`)
	// #EXTINF 时长
	ovAdExtinfRe = regexp.MustCompile(`#EXTINF:\s*([0-9]*\.?[0-9]+)`)
	// 需要清理的 SCTE 广告标记（整行删）
	ovAdCueTagPrefixes = []string{
		"#EXT-X-CUE-OUT", "#EXT-X-CUE-IN", "#EXT-X-CUE", "#EXT-X-SCTE35",
		"#EXT-OATCLS-SCTE35", "#EXT-X-ASSET", "#EXT-X-DATERANGE",
	}
)

type ovAdSeg struct {
	extIdx int
	uriIdx int
	uri    string
	dur    float64
	cue    bool // 处于 CUE-OUT..CUE-IN（SCTE-35 广告区间）内
}

type ovAdBlock struct {
	disc     bool  // 块前有 #EXT-X-DISCONTINUITY
	startLn  int   // 块起始行（含前置 discontinuity 行）
	endLn    int   // 块最后一行（最后一个分片 URI 行）+1
	segs     []int // 指向 segs 切片的下标
	dur      float64
	style    string // 块内 URL 风格（一致时非空；不一致为空）
	allAdURL bool   // 块内所有分片 URL 都命中广告关键字
}

// ovLooksAdLoopHLS 判断一份媒体清单是否就是「循环播放的广告占位清单」：
// 分片高度重复（少量 URL 反复出现）或全部是广告 URL。主清单（#EXT-X-STREAM-INF）不算。
func ovLooksAdLoopHLS(text string) bool {
	if !strings.Contains(text, "#EXTINF") {
		return false
	}
	// #EXT-X-BYTERANGE 单文件切片清单里所有分片 URI 本就相同，不按「重复」判广告
	if strings.Contains(text, "#EXT-X-BYTERANGE") {
		return false
	}
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var uris []string
	pend := false
	for _, raw := range lines {
		t := strings.TrimSpace(raw)
		if t == "" {
			continue
		}
		if strings.HasPrefix(t, "#EXTINF") {
			pend = true
			continue
		}
		if strings.HasPrefix(t, "#") {
			continue
		}
		if pend {
			uris = append(uris, t)
			pend = false
		}
	}
	if len(uris) == 0 {
		return false
	}
	allAd := true
	uniq := map[string]bool{}
	for _, u := range uris {
		uniq[u] = true
		if !ovAdURLWordsRe.MatchString(u) {
			allAd = false
		}
	}
	if allAd && len(uris) >= 2 {
		return true
	}
	// 高度重复：>=6 段且唯一 URL <=3、总段数至少是唯一数的 3 倍 → 循环占位
	if len(uris) >= 6 && len(uniq) <= 3 && len(uris) >= len(uniq)*3 {
		return true
	}
	// 半重复（同一广告序列循环两遍以上）：唯一数 <= 6 且总段数 >= 12 且明显重复
	if len(uris) >= 12 && len(uniq) <= 6 && len(uris)*10 >= len(uniq)*25 {
		return true
	}
	return false
}

// ovAdExtinfDur 解析 #EXTINF 行的时长
func ovAdExtinfDur(ext string) float64 {
	m := ovAdExtinfRe.FindStringSubmatch(ext)
	if len(m) < 2 {
		return 0
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil || v < 0 {
		return 0
	}
	return v
}

// ovAdURLStyle 分片 URL 风格：绝对(协议+主机) / 根相对(/...) / 相对（文件名/子路径）
func ovAdURLStyle(u string) string {
	u = strings.TrimSpace(u)
	lu := strings.ToLower(u)
	if strings.HasPrefix(lu, "http://") || strings.HasPrefix(lu, "https://") {
		if pu, err := url.Parse(u); err == nil && pu.Host != "" {
			return "abs:" + strings.ToLower(pu.Host)
		}
		return "abs"
	}
	if strings.HasPrefix(u, "/") {
		return "root"
	}
	return "rel"
}

// ovFilterHLSAds 过滤 m3u8 广告分片并补全 ENDLIST。
// 返回 (结果文本, 是否有改动)。无 #EXTINF 的主清单只补 ENDLIST（若有分段则不会）。
// 过滤后若分片为 0 或删除超过一半，返回原文本不变（安全兜底）。
func ovFilterHLSAds(text string) (string, bool) {
	hasSeg := strings.Contains(text, "#EXTINF")
	hasEnd := strings.Contains(text, "#EXT-X-ENDLIST")
	if !hasSeg {
		return text, false
	}
	if strings.Contains(text, "#EXT-X-BYTERANGE") {
		// 单文件切片清单：只补 ENDLIST，不做广告块删减（按 URI 去重会误判）
		if !hasEnd {
			return strings.TrimRight(text, "\n") + "\n#EXT-X-ENDLIST\n", true
		}
		return text, false
	}
	orig := text
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")

	var segs []ovAdSeg
	var blocks []ovAdBlock
	cur := ovAdBlock{disc: false, startLn: -1, endLn: -1}
	cueOn := false
	pendExt := -1
	lastURI := -1
	blockStart := func(i int) {
		if cur.startLn < 0 {
			cur.startLn = i
		}
	}
	flush := func() {
		if len(cur.segs) > 0 {
			cur.endLn = lastURI + 1
			blocks = append(blocks, cur)
		}
		cur = ovAdBlock{startLn: -1, endLn: -1}
	}
	for i, raw := range lines {
		t := strings.TrimSpace(raw)
		if t == "" {
			continue
		}
		if strings.HasPrefix(t, "#EXT-X-DISCONTINUITY") && !strings.HasPrefix(t, "#EXT-X-DISCONTINUITY-SEQUENCE") {
			flush()
			cur.disc = true
			cur.startLn = i
			pendExt = -1
			continue
		}
		if strings.HasPrefix(t, "#EXT-X-CUE-OUT") {
			cueOn = true
			continue
		}
		if strings.HasPrefix(t, "#EXT-X-CUE-IN") {
			cueOn = false
			continue
		}
		if strings.HasPrefix(t, "#EXTINF") {
			blockStart(i)
			pendExt = i
			continue
		}
		if strings.HasPrefix(t, "#") {
			// 标签行（KEY/MAP/PROGRAM 等）：不参与分片计数，但不影响块边界
			if pendExt < 0 && len(cur.segs) == 0 && cur.startLn < 0 {
				continue
			}
			continue
		}
		// 分片 URI 行
		if pendExt >= 0 {
			seg := ovAdSeg{extIdx: pendExt, uriIdx: i, uri: t, dur: ovAdExtinfDur(strings.TrimSpace(lines[pendExt])), cue: cueOn}
			segs = append(segs, seg)
			cur.segs = append(cur.segs, len(segs)-1)
			lastURI = i
			pendExt = -1
		}
	}
	flush()

	total := len(segs)
	if total == 0 {
		if !hasEnd {
			return strings.TrimRight(orig, "\n") + "\n#EXT-X-ENDLIST\n", true
		}
		return orig, false
	}

	// 块特征
	for bi := range blocks {
		b := &blocks[bi]
		var dur float64
		styleSet := map[string]bool{}
		allAd := true
		for _, si := range b.segs {
			s := segs[si]
			dur += s.dur
			styleSet[ovAdURLStyle(s.uri)] = true
			if !ovAdURLWordsRe.MatchString(s.uri) {
				allAd = false
			}
		}
		b.dur = dur
		b.allAdURL = allAd
		if len(styleSet) == 1 {
			for k := range styleSet {
				b.style = k
			}
		}
	}

	delSeg := map[int]bool{}
	delLine := map[int]bool{}
	delBlock := map[int]bool{}

	// 规则 1：SCTE-35 区间内分片（逐段删）
	for i, s := range segs {
		if s.cue {
			delSeg[i] = true
		}
	}
	// 规则 2：分片 URL 自带广告关键字（逐段删）
	for i, s := range segs {
		if ovAdURLWordsRe.MatchString(s.uri) {
			delSeg[i] = true
		}
	}
	// 规则 3/4：整块广告（被 DISCONTINUITY 隔离的短块，或 URL 风格与相邻正片明显不同）
	for bi := range blocks {
		b := &blocks[bi]
		if len(b.segs) == 0 {
			continue
		}
		// 相邻块（优先后一块，其次前一块）
		var adj *ovAdBlock
		if bi+1 < len(blocks) && len(blocks[bi+1].segs) > 0 {
			adj = &blocks[bi+1]
		} else if bi-1 >= 0 && len(blocks[bi-1].segs) > 0 {
			adj = &blocks[bi-1]
		}
		// 若块内所有分片都是广告 URL → 整块删（即使没被 DISCONTINUITY 隔离）
		if b.allAdURL {
			delBlock[bi] = true
			continue
		}
		if !b.disc || adj == nil {
			continue
		}
		// 3) URL 风格与相邻块不同 + 短块（≤40s 且 ≤12 段）
		if b.style != "" && adj.style != "" && b.style != adj.style && b.dur <= 40 && len(b.segs) <= 12 {
			delBlock[bi] = true
			continue
		}
		// 4) 与正片同 CDN 的短块：被 DISCONTINUITY 隔离、≤35s、≤12 段，且相邻块很长
		if b.dur <= 35 && len(b.segs) <= 12 && (adj.dur >= 120 || len(adj.segs) >= 20) {
			delBlock[bi] = true
			continue
		}
	}

	// 应用删除
	dropped := 0
	for bi, b := range blocks {
		if delBlock[bi] {
			dropped += len(b.segs)
			start := b.startLn
			if start < 0 {
				start = segs[b.segs[0]].extIdx
			}
			end := b.endLn
			if end <= start {
				// 兜底：按段行逐段删（含块首 DISCONTINUITY）
				if b.disc && b.startLn >= 0 {
					delLine[b.startLn] = true
				}
				for _, si := range b.segs {
					s := segs[si]
					for ln := s.extIdx; ln <= s.uriIdx; ln++ {
						delLine[ln] = true
					}
				}
			} else {
				for ln := start; ln < end; ln++ {
					delLine[ln] = true
				}
			}
			continue
		}
		for _, si := range b.segs {
			if delSeg[si] {
				dropped++
				s := segs[si]
				for ln := s.extIdx; ln <= s.uriIdx; ln++ {
					delLine[ln] = true
				}
			}
		}
	}

	// 安全兜底：删得过多或删光 → 放弃过滤（只补 ENDLIST）
	if dropped == 0 && hasEnd {
		return orig, false
	}
	if dropped > 0 && (total-dropped <= 0 || dropped*2 > total) {
		dropped = 0
		delLine = map[int]bool{}
	}

	// 组装：跳过被删行与 SCTE 标签行；去掉重复的 DISCONTINUITY
	out := make([]string, 0, len(lines)+1)
	prevDisc := false
	for i, raw := range lines {
		t := strings.TrimSpace(raw)
		if t == "" {
			continue
		}
		if delLine[i] {
			continue
		}
		isCueTag := false
		for _, p := range ovAdCueTagPrefixes {
			if strings.HasPrefix(t, p) {
				isCueTag = true
				break
			}
		}
		if isCueTag {
			continue
		}
		isDisc := strings.HasPrefix(t, "#EXT-X-DISCONTINUITY") && !strings.HasPrefix(t, "#EXT-X-DISCONTINUITY-SEQUENCE")
		if isDisc {
			if prevDisc {
				continue // 连续两个 DISCONTINUITY：合并为一个
			}
			prevDisc = true
		} else {
			prevDisc = false
		}
		out = append(out, raw)
	}
	// 末尾多余的 DISCONTINUITY 无意义
	for len(out) > 0 && strings.HasPrefix(strings.TrimSpace(out[len(out)-1]), "#EXT-X-DISCONTINUITY") {
		out = out[:len(out)-1]
	}
	// 静态点播清单补 ENDLIST（缺它时原生播放器会把清单当直播循环播放）
	if !hasEnd {
		out = append(out, "#EXT-X-ENDLIST")
	}
	res := strings.Join(out, "\n") + "\n"
	if dropped == 0 && hasEnd && res == orig {
		return orig, false
	}
	return res, true
}
