package main

// 专辑维度取源（v1.3.141）：解决「全量下载整张专辑下不全」。
//
// 原实现逐首按「歌名 + 歌手」去各站搜索，再靠歌名相似度筛选——专辑同名曲、
// 冷门曲目、带符号曲名经常搜不到（相似度不足被丢弃），整张专辑因此缺歌。
//
// 酷我有「专辑」维度接口，可以按专辑拿到**权威曲目表**（每首带 rid 与时长），
// 逐首取直链即可，不依赖歌名搜索：
//   - 专辑搜索：search.kuwo.cn/r.s?all=<专辑名 歌手>&ft=album
//   - 专辑曲目：search.kuwo.cn/r.s?stype=albuminfo&albumid=<id>
// 实测「跨时代」「叶惠美」各 11 首全部可取到有效 mp3 直链。
//
// 曲目对齐：曲目数一致按顺序对齐（最可靠）；不一致按「歌名相似度 + 时长」贪心匹配，
// 只有歌名够像或时长几乎一致（≤3s）才认，避免把别的歌当成专辑曲目。

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// dlKwAlbumMeta 酷我专辑条目
type dlKwAlbumMeta struct {
	ID     string
	Name   string
	Artist string
	Cnt    int // 曲目数
}

// dlKwAlbumTrack 酷我专辑内一首曲目
type dlKwAlbumTrack struct {
	Rid     string
	Name    string
	Artist  string
	DurMS   int
	Bitrate int // MINFO 里最高 mp3 码率
	Pay     string
	Free    bool // 该曲目是否免费可取（pay 字段判断）
}

// dlKwPayFree 酷我 pay 字段判断是否免费。
// 实测免费曲 pay 多为 "0"，付费/会员曲为 16711935（0x00FFFFFF）等大数值。
// 付费曲取链会返回统一的占位假文件（约 181521 字节、非真实音频），必须排除。
func dlKwPayFree(pay string) bool {
	pay = strings.TrimSpace(pay)
	if pay == "" || pay == "0" {
		return true
	}
	return false
}

var (
	dlKwAlbumRowRe = map[string]*regexp.Regexp{
		"ID":       regexp.MustCompile(`'albumid':'(\d+)'`),
		"NAME":     regexp.MustCompile(`'name':'([^']*)'`),
		"ARTIST":   regexp.MustCompile(`'artist':'([^']*)'`),
		"MUSICCNT": regexp.MustCompile(`'musiccnt':'?(\d+)`),
	}
	dlKwTrackNameRe  = regexp.MustCompile(`'songname':'([^']*)'`)
	dlKwTrackName2Re = regexp.MustCompile(`'name':'([^']*)'`)
	dlKwTrackRidRe   = regexp.MustCompile(`'musicrid':'(\d+)'`)
	dlKwTrackRid2Re  = regexp.MustCompile(`'MUSICRID':'MUSIC_(\d+)'`)
	dlKwTrackDurRe   = regexp.MustCompile(`'duration':'?(\d+)`)
	dlKwTrackArtRe   = regexp.MustCompile(`'artist':'([^']*)'`)
	dlKwTrackMinfoRe = regexp.MustCompile(`'MINFO':'([^']*)'`)
	dlKwTrackPayRe   = regexp.MustCompile(`'pay':'([^']*)'`)
)

// dlKwGet 请求酷我 r.s 接口（返回 UTF-8 文本）
func dlKwGet(ctx context.Context, api string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", api, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", dlDefaultUA)
	req.Header.Set("Referer", "https://www.kuwo.cn/")
	resp, err := dlHTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// dlKwParseAlbumList 解析专辑搜索响应（伪 JSON，按 {' 分段取值）
func dlKwParseAlbumList(raw string) []dlKwAlbumMeta {
	i := strings.Index(raw, "albumlist':[")
	if i < 0 {
		return nil
	}
	body := raw[i+len("albumlist':["):]
	if j := strings.Index(body, "}],"); j > 0 {
		body = body[:j+1]
	}
	var out []dlKwAlbumMeta
	for _, seg := range strings.Split(body, "},{") {
		m := dlKwAlbumRowRe["ID"].FindStringSubmatch(seg)
		if m == nil {
			continue
		}
		a := dlKwAlbumMeta{ID: m[1]}
		if mm := dlKwAlbumRowRe["NAME"].FindStringSubmatch(seg); mm != nil {
			a.Name = dlKwUnesc(mm[1])
		}
		if mm := dlKwAlbumRowRe["ARTIST"].FindStringSubmatch(seg); mm != nil {
			a.Artist = dlKwUnesc(mm[1])
		}
		if mm := dlKwAlbumRowRe["MUSICCNT"].FindStringSubmatch(seg); mm != nil {
			a.Cnt, _ = strconv.Atoi(mm[1])
		}
		if a.Name == "" {
			continue
		}
		out = append(out, a)
	}
	return out
}

// dlKwParseAlbumTracks 解析专辑曲目响应（musiclist 段）
func dlKwParseAlbumTracks(raw string) []dlKwAlbumTrack {
	i := strings.Index(raw, "musiclist':[")
	if i < 0 {
		return nil
	}
	body := raw[i+len("musiclist':["):]
	if j := strings.Index(body, "}],"); j > 0 {
		body = body[:j+1]
	}
	var out []dlKwAlbumTrack
	for _, seg := range strings.Split(body, "},{") {
		name := ""
		if m := dlKwTrackNameRe.FindStringSubmatch(seg); m != nil {
			name = dlKwUnesc(m[1])
		} else if m := dlKwTrackName2Re.FindStringSubmatch(seg); m != nil {
			name = dlKwUnesc(m[1])
		}
		if name == "" {
			continue
		}
		rid := ""
		if m := dlKwTrackRidRe.FindStringSubmatch(seg); m != nil {
			rid = "MUSIC_" + m[1]
		} else if m := dlKwTrackRid2Re.FindStringSubmatch(seg); m != nil {
			rid = "MUSIC_" + m[1]
		}
		if rid == "" {
			continue
		}
		t := dlKwAlbumTrack{Rid: rid, Name: name}
		if m := dlKwTrackArtRe.FindStringSubmatch(seg); m != nil {
			t.Artist = dlKwUnesc(m[1])
		}
		if m := dlKwTrackDurRe.FindStringSubmatch(seg); m != nil {
			if sec, _ := strconv.Atoi(m[1]); sec > 0 {
				t.DurMS = sec * 1000
			}
		}
		if m := dlKwTrackMinfoRe.FindStringSubmatch(seg); m != nil {
			t.Bitrate = dlKwBestMP3Bitrate(dlKwUnesc(m[1]))
		}
		if m := dlKwTrackPayRe.FindStringSubmatch(seg); m != nil {
			t.Pay = strings.TrimSpace(m[1])
		}
		t.Free = dlKwPayFree(t.Pay)
		out = append(out, t)
	}
	return out
}

// dlKwAlbumSearch 按「专辑名 歌手」搜专辑
func dlKwAlbumSearch(ctx context.Context, q string) ([]dlKwAlbumMeta, error) {
	api := "https://search.kuwo.cn/r.s?all=" + url.QueryEscape(q) +
		"&ft=album&rformat=json&encoding=utf8&pn=0&rn=10"
	raw, err := dlKwGet(ctx, api)
	if err != nil {
		return nil, err
	}
	if !strings.Contains(raw, "albumlist") {
		return nil, fmt.Errorf("搜索被拒绝（无专辑字段）")
	}
	return dlKwParseAlbumList(raw), nil
}

// dlKwAlbumTracks 按专辑 id 取全部曲目
func dlKwAlbumTracks(ctx context.Context, albumID string) ([]dlKwAlbumTrack, error) {
	api := "http://search.kuwo.cn/r.s?stype=albuminfo&albumid=" + url.QueryEscape(albumID) +
		"&vipver=1&encoding=utf8&rformat=json"
	raw, err := dlKwGet(ctx, api)
	if err != nil {
		return nil, err
	}
	tracks := dlKwParseAlbumTracks(raw)
	if len(tracks) == 0 {
		return nil, fmt.Errorf("专辑无曲目")
	}
	return tracks, nil
}

// dlKwPickAlbum 从候选里挑与目标专辑最匹配的一张。
// 评分：专辑名相似度为主；歌手一致加分，曲目数接近加分。
//
// 注意（v1.3.141）：不能因为歌手不一致就否决——影视原声带、合辑在酷我上的
// 歌手常被标成「华语群星」「群星」，与网易云的「周杰伦」完全不同，
// 直接否决会导致整张专辑拿不到曲目表，退回逐首搜索（覆盖率明显下降）。
func dlKwPickAlbum(list []dlKwAlbumMeta, albumName, artist string, wantCnt int) (dlKwAlbumMeta, bool) {
	best, bestScore := -1, 0.0
	for i, a := range list {
		ns := similarity(a.Name, albumName)
		if ns < 0.6 {
			continue
		}
		score := ns * 2
		if strings.TrimSpace(artist) != "" && strings.TrimSpace(a.Artist) != "" {
			as := similarity(a.Artist, artist)
			switch {
			case as >= 0.5:
				score += 1.2 // 歌手一致：强证据
			case dlKwIsVariousArtist(a.Artist):
				score += 0.6 // 群星/原声带：歌手不同也合理
			default:
				// 歌手完全不像：靠曲目数兜底判断（同一张专辑曲目数通常一致）
				if wantCnt > 0 && a.Cnt > 0 && dlAlbumCntClose(a.Cnt, wantCnt) {
					score += 0.5
				} else {
					continue
				}
			}
		}
		if wantCnt > 0 && a.Cnt > 0 && dlAlbumCntClose(a.Cnt, wantCnt) {
			score += 0.8
		}
		if score > bestScore {
			bestScore, best = score, i
		}
	}
	if best < 0 {
		return dlKwAlbumMeta{}, false
	}
	return list[best], true
}

// dlKwIsVariousArtist 是否「群星/合辑/原声带」这类多人合集歌手
func dlKwIsVariousArtist(s string) bool {
	s = strings.ToLower(strings.TrimSpace(s))
	for _, kw := range []string{"群星", "华语群星", "various", "原声", "soundtrack", "合集", "精选"} {
		if strings.Contains(s, kw) {
			return true
		}
	}
	return false
}

// dlAlbumCntClose 曲目数是否接近（允许 ±3 首或 ±20%：各站曲目数常有个位数差异）
func dlAlbumCntClose(a, b int) bool {
	if a <= 0 || b <= 0 {
		return false
	}
	d := a - b
	if d < 0 {
		d = -d
	}
	if d <= 3 {
		return true
	}
	return float64(d)/float64(b) <= 0.2
}

// dlAlbumDurClose 两段时长是否几乎一致（≤3s）
func dlAlbumDurClose(a, b int) bool {
	if a <= 0 || b <= 0 {
		return false
	}
	d := a - b
	if d < 0 {
		d = -d
	}
	return d <= 3000
}

// dlAlbumAlignTracks 把专辑曲目与目标曲目对齐，返回每个目标曲目对应的曲目下标（-1 表示没对上）。
// 曲目数一致按顺序对齐（同一专辑的曲目表顺序一致，最可靠）；否则按歌名+时长贪心匹配。
func dlAlbumAlignTracks(songs []DlAlbumSong, tracks []dlKwAlbumTrack) []int {
	out := make([]int, len(songs))
	for i := range out {
		out[i] = -1
	}
	if len(songs) == 0 || len(tracks) == 0 {
		return out
	}
	if len(songs) == len(tracks) {
		// 顺序对齐，但校验整体像不像：平均歌名相似度太低说明挑错专辑，退回匹配
		sum := 0.0
		for i := range songs {
			sum += similarity(songs[i].Name, tracks[i].Name)
		}
		if sum/float64(len(songs)) >= 0.4 {
			for i := range out {
				out[i] = i
			}
			return out
		}
	}
	used := make([]bool, len(tracks))
	for i, s := range songs {
		best, bestScore := -1, 0.0
		for j, t := range tracks {
			if used[j] {
				continue
			}
			ns := similarity(s.Name, t.Name)
			dur := dlAlbumDurClose(s.DurMS, t.DurMS)
			// 歌名够像，或「时长一致且歌名不算离谱」才认
			if ns < 0.5 && !(dur && ns >= 0.25) {
				continue
			}
			score := ns
			if dur {
				score += 0.5
			}
			if score > bestScore {
				bestScore, best = score, j
			}
		}
		if best >= 0 {
			used[best] = true
			out[i] = best
		}
	}
	return out
}

// dlAlbumKwTracks 取与目标专辑对应的酷我曲目表（对齐到 songs 的下标，-1 表示无对应）。
// 失败返回 nil（调用方回退到逐首搜索）。
func dlAlbumKwTracks(ctx context.Context, albumName, artist string, songs []DlAlbumSong) []dlKwAlbumTrack {
	if len(songs) == 0 {
		return nil
	}
	albumName = strings.TrimSpace(albumName)
	if albumName == "" {
		return nil
	}
	queries := []string{strings.TrimSpace(albumName + " " + artist)}
	if strings.TrimSpace(artist) != "" {
		queries = append(queries, albumName)
	}
	var metas []dlKwAlbumMeta
	for _, q := range queries {
		list, err := dlKwAlbumSearch(ctx, q)
		if err != nil || len(list) == 0 {
			continue
		}
		if m, ok := dlKwPickAlbum(list, albumName, artist, len(songs)); ok {
			metas = []dlKwAlbumMeta{m}
			break
		}
	}
	if len(metas) == 0 {
		return nil
	}
	tracks, err := dlKwAlbumTracks(ctx, metas[0].ID)
	if err != nil || len(tracks) == 0 {
		return nil
	}
	idx := dlAlbumAlignTracks(songs, tracks)
	out := make([]dlKwAlbumTrack, len(songs))
	for i := range out {
		if idx[i] >= 0 {
			out[i] = tracks[idx[i]]
		}
	}
	return out
}

// dlAlbumKwProbe 校验某条酷我曲目能否取到**真实可用**的 mp3 直链。
// 返回 (可用, 直链, 码率)。durMS 用于按文件大小估算实际码率。
//
// 关键校验（v1.3.141）：酷我对付费/会员曲目会返回统一的占位假文件
// （实测恒为 181521 字节的 8kHz 单声道），只校验 mp3 头会被骗过，
// 结果是整张专辑每首都下到同一个 177KB 假文件。因此必须按「文件大小 ÷ 时长」
// 估算实际码率，明显低于正常 mp3（<64kbps）一律判为占位文件丢弃。
func dlAlbumKwProbe(ctx context.Context, t dlKwAlbumTrack, durMS int) (bool, string, int) {
	link, err := dlKwResolveLink(ctx, t.Rid)
	if err != nil || link == "" {
		return false, "", 0
	}
	_, total, ok := dlMusProbeURL(ctx, link, "kuwo")
	if !ok {
		return false, "", 0
	}
	// 实测码率必须像正常 mp3，否则是占位假文件
	good, kbps := dlAlbumAudioOK(total, durMS)
	if !good {
		return false, "", 0
	}
	return true, link, kbps
}

// dlAlbumMinKbps 判定「真实音频」的最低码率（kbps）。
// 正常音乐 mp3 最低也有 96k（多为 128/192/320），
// 酷我占位假文件按专辑曲目时长换算仅 4-9kbps，取 64 留足余量。
const dlAlbumMinKbps = 64

// dlAlbumMaxKbps 判定「文件大小与目标时长是否属于同一首歌」的码率上限。
// mp3 物理上限 320k，留到 400k 容错；超过说明两者根本不是同一首歌。
const dlAlbumMaxKbps = 400

// dlAlbumJbsouProbe 用煎饼搜聚合源（QQ/酷我/酷狗/网易）取某首歌的真实直链。
// 返回 (可用, 直链, 码率, 实际总字节)。
//
// 为什么整盘下载优先走这里（v1.3.141）：酷我 antiserver 直链对**付费/会员专辑**
// 会统一返回同一个占位假文件（实测恒 181521 字节），整张专辑每首都拿到同一份假音频；
// 而煎饼搜聚合源解析出的是 QQ/酷我 CDN 上的真实 320k 文件（实测 7-12MB，码率 320k）。
// 酷我专辑维度只用来取「权威曲目表」（歌名/时长/rid），下载地址改由这里解析。
func dlAlbumJbsouProbe(ctx context.Context, s DlAlbumSong, base, artist string) (bool, string, int, int64) {
	return dlAlbumJbsouProbeAlbum(ctx, s, base, artist, "")
}

// dlAlbumJbsouProbeAlbum 同上，额外支持「专辑名」参与搜索。
//
// 为什么需要专辑名（v1.3.141）：影视原声带/合辑里同一首歌可能有多人演唱版本，
// 网易云标注的歌手（如「周杰伦」）与真实演唱者（如「黄雨勋」）不一致，
// 只按「歌名 + 歌手」搜不到正确版本。带上专辑名可以精确命中
// （实测「无助 天台」→ 黄雨勋 70s 版本，正是原声带那首）。
// 命中后仍用**时长**严格校验，避免把同名不同曲（如 BEYOND《无助》290s）当成本曲。
func dlAlbumJbsouProbeAlbum(ctx context.Context, s DlAlbumSong, base, artist, albumName string) (bool, string, int, int64) {
	type qtry struct{ q string }
	var tries []qtry
	add := func(q string) {
		q = strings.TrimSpace(q)
		if q == "" {
			return
		}
		for _, t := range tries {
			if strings.EqualFold(t.q, q) {
				return
			}
		}
		tries = append(tries, qtry{q})
	}
	add(s.Name + " " + artist)
	if !strings.EqualFold(base, s.Name) {
		add(base + " " + artist)
	}
	if albumName = strings.TrimSpace(albumName); albumName != "" {
		add(s.Name + " " + albumName)
		add(base + " " + albumName)
	}
	// 最后一档：只按歌名搜（靠时长把关）
	add(s.Name)
	if !strings.EqualFold(base, s.Name) {
		add(base)
	}
	for _, t := range tries {
		for _, typ := range []string{"qq", "kuwo", "kugou"} {
			list, err := dlJbsouSearch(ctx, typ, t.q)
			if err != nil || len(list) == 0 {
				continue
			}
			for _, it := range list {
				if dlAlbumNameSim(it.Name, s.Name, base) < 0.7 {
					continue
				}
				if strings.TrimSpace(it.URL) == "" {
					continue
				}
				// 歌手：严格模式（同名歌手才算）只在有歌手信息时生效；
				// 但「歌名 + 专辑名」这一档允许歌手不同（原声带歌手标注常不一致），
				// 由下面的时长校验兜住正确性。
				sameArtist := dlAlbumArtistOK(it.Artist, artist)
				if !sameArtist && !strings.Contains(t.q, albumName) {
					continue
				}
				link, err := dlJbsouResolve(ctx, it.URL)
				if err != nil || link == "" {
					continue
				}
				_, total, ok := dlMusProbeURL(ctx, link, "jbsou")
				if !ok {
					continue
				}
				// 实测码率必须像正常音频（拦占位/试听片段）
				good, q := dlAlbumAudioOK(total, s.DurMS)
				if !good {
					continue
				}
				// 时长必须吻合——**不看歌手是否匹配**。
				// 实测事故：原声带《无助》(70s) 被配成《亡命追逐》(234s) 的同一份文件
				// （md5 相同），因为歌手「黄雨勋」匹配就跳过了时长校验，
				// 而 kugou 返回的同名版本是 316s。时长是唯一可靠的曲目身份证据。
				if !dlAlbumDurMatchBySize(total, s.DurMS) {
					continue
				}
				return true, link, q, total
			}
		}
	}
	return false, "", 0, 0
}

// dlAlbumRawKbps 按「文件字节 ÷ 时长」算实际码率（kbps），不做合理性夹紧。
// 与 dlAlbumEstQuality 的区别：后者对离谱值返回 0（当作「无法估算」），
// 而这里必须拿到真实数字——低到 7kbps 正是占位假文件的特征，不能当成「未知」放过。
func dlAlbumRawKbps(totalBytes int64, durMS int) int {
	if totalBytes <= 0 || durMS <= 0 {
		return 0
	}
	return int(float64(totalBytes) * 8 / float64(durMS))
}

// dlAlbumAudioOK 判断「总字节 + 时长」对应的音频是否真实可用。
// 只要两者都有，就必须按实测码率判定，绝不能退回按 URL 猜码率——
// 酷我/部分聚合源对受限曲目返回的占位假文件头部也是合法 mp3
// （实测 181521 或 76766 字节），按 URL 猜会被判成 320k 混过去。
//
// 上限卡 400kbps 是另一道关键防线：mp3 最高 320k，超过说明「字节数」与
// 「目标时长」根本不是同一首歌（实测《无助》70s 被配上 12.6MB 的《亡命追逐》，
// 隐含码率 1446kbps）。缺任一项时返回 (false, 0)：宁可换源，不下假文件。
func dlAlbumAudioOK(totalBytes int64, durMS int) (bool, int) {
	kbps := dlAlbumRawKbps(totalBytes, durMS)
	if kbps <= 0 {
		return false, 0
	}
	if kbps < dlAlbumMinKbps || kbps > dlAlbumMaxKbps {
		return false, 0
	}
	return true, kbps
}

// dlAlbumDurMatchBySize 判断「文件字节数」与「目标时长」是否属于同一首歌。
// 做法：按正常 mp3 码率区间（96k–320k）反推该文件应有的时长范围，
// 目标时长落在范围内才认。同名不同曲（如 BEYOND《无助》290s）会明显落在范围外。
func dlAlbumDurMatchBySize(totalBytes int64, durMS int) bool {
	if totalBytes <= 0 || durMS <= 0 {
		return false
	}
	want := float64(durMS) / 1000
	lo := float64(totalBytes) * 8 / 320000 // 320k 时对应的时长（最短）
	hi := float64(totalBytes) * 8 / 96000  // 96k 时对应的时长（最长）
	return want >= lo*0.85 && want <= hi*1.15
}
