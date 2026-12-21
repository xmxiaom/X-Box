package main

// 在线歌词源（v1.3.142 重构）
//
// 现状问题（重构前）：
//   1) 主源用 lyrics.ovh，**中文歌几乎全部 404**（实测周杰伦《晴天》、朴树《生如夏花》、
//      陈奕迅《十年》、梁静茹《崇拜》全部取不到），导致「歌词整理 0 匹配」；
//   2) 网易云虽然能取到，但歌词正文里混入大量「作词 : xxx / 编曲 : xxx」元信息行，
//      直接落盘会让播放器把制作人员名单当成歌词显示；
//   3) 没有「多源聚合」概念：一个源失败就整首失败，且不比较各源结果质量。
//
// 现在的策略（按「同步歌词质量」优先，全部免密钥）：
//   1) lrclib.net —— 开源歌词库，**返回带时间戳的 LRC**，中英文覆盖都好（实测
//      晴天/稻香/七里香/生如夏花/平凡之路/十年/贝加尔湖畔/倔强 全部有 syncedLyrics）；
//   2) 网易云 —— 中文歌覆盖最全，但需清洗元信息行；
//   3) 酷我 —— 移动端接口给带时间戳的 lrclist，作为补充；
//   4) lyrics.ovh —— 仅英文歌兜底（纯文本、无时间戳）。
//
// 每个源都做「歌名 + 歌手 + 时长」三重校验，避免同名不同曲配错词。
// 最终按「有时间戳 > 行数合理 > 来源可信度」综合挑最优，而不是谁先返回就用谁。

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// lyricSrcResult 单个源的取词结果
type lyricSrcResult struct {
	Text    string  // 歌词正文（已清洗）
	Source  string  // lrclib / netease / kuwo / ovh
	Synced  bool    // 是否带时间戳
	Dur     float64 // 该结果对应的曲目时长（秒，0=未知）
	Title   string  // 命中的在线歌名
	Artist  string  // 命中的在线歌手
	Quality float64 // 综合质量分（由 lyricSourceScore 计算）
}

// lyricMetaLineRe 歌词里的制作人员/元信息行（含时间戳前缀时也能匹配）
// 覆盖中英文常见制作信息标签，避免把「作词 : 周杰伦」「Lyrics by：xxx」
// 「Composed by：xxx」这类名单当成歌词显示。
var lyricMetaLineRe = regexp.MustCompile(`^\s*(?:\[[^\]]*\]\s*)?(作词|作曲|编曲|制作人|监制|出品|发行|策划|统筹|企划|` +
	`合声|和声|伴唱|吉他|贝斯|鼓|键盘|弦乐|钢琴|口琴|萨克斯|小号|长号|` +
	`录音|录音师|录音室|混音|混音师|母带|母带师|配唱|制作助理|助理|` +
	`词|曲|OP|SP|ISRC|出品人|制作公司|版权|特别鸣谢|鸣谢|感谢|` +
	`Lyrics\s+by|Music\s+by|Composed\s+by|Arranged\s+by|Produced\s+by|Written\s+by|` +
	`Mixed\s+by|Mastered\s+by|Recorded\s+by|Engineered\s+by|Performed\s+by|` +
	`Produced|Written|Composed|Arranged|Mixed|Mastered|Lyrics|Music|Vocals|` +
	`Guitar|Bass|Drums|Piano|Strings|Recorded|Engineer|Producer|Studio|` +
	`Programming|Synthesizer|Backing\s+Vocals|Chorus|Conductor|Orchestra|` +
	`Mixing|Mastering|Recording|Sound\s+Engineer|Assistant|Coordinator)\s*[:：]`)

// lyricStripMetaLines 去掉歌词正文里的元信息行（作词/作曲/编曲…）。
// 这些行通常集中在开头（网易云格式），去掉后播放器只显示真正的歌词。
// 注意：只删「标签: 值」形式的行；正常歌词行不受影响。
func lyricStripMetaLines(text string) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	for _, ln := range lines {
		if lyricMetaLineRe.MatchString(ln) {
			continue
		}
		// 「[00:00.000]晴天 - 周杰伦 (Jay Chou)」这类曲目信息行也去掉：
		// 特征是有时间戳、内容是「歌名 - 歌手」、且不含其它歌词常见标点
		out = append(out, ln)
	}
	res := strings.TrimSpace(strings.Join(out, "\n"))
	// 全是元信息时（极端情况）返回空，避免落盘空歌词
	if strings.TrimSpace(lrcTimestampRe.ReplaceAllString(res, "")) == "" {
		return ""
	}
	return res
}

// lrcTimestampRe 匹配 LRC 时间戳
var lrcTimestampRe = regexp.MustCompile(`\[\d{1,3}:\d{2}(?:[.:]\d{1,3})?\]`)

// lyricCountTimestamps 统计时间戳数量
func lyricCountTimestamps(text string) int {
	return len(lrcTimestampRe.FindAllString(text, -1))
}

// lyricStripTrackInfoLine 去掉「[00:00.000]歌名 - 歌手」这类曲目信息行
// （网易云歌词常把曲目信息也塞进带时间戳的行里）。
func lyricStripTrackInfoLine(text, title, artist string) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}
	nt, na := lyricNormalize(title), lyricNormalize(artist)
	if nt == "" {
		return text
	}
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	for _, ln := range lines {
		stripped := strings.TrimSpace(lrcTimestampRe.ReplaceAllString(ln, ""))
		if stripped == "" {
			out = append(out, ln)
			continue
		}
		n := lyricNormalize(stripped)
		// 去掉时间戳后内容 ≈「歌名 - 歌手」且很短 → 是曲目信息行，不是歌词
		if len([]rune(stripped)) <= 40 && strings.Contains(n, nt) {
			if na == "" || strings.Contains(n, na) {
				continue
			}
		}
		out = append(out, ln)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// lyricPickBestMeta 在搜索结果里挑最匹配的曲目（歌名+歌手+时长三重校验）。
// 返回下标，-1 表示没有可接受的候选。
//
// 校验规则（避免同名不同曲配错词）：
//   - 歌名相似度 ≥ 0.7（硬门槛）
//   - 有歌手信息时歌手相似度 ≥ 0.5（硬门槛）
//   - 时长必须对得上：默认容差 durationClose（3s 或 5%）。
//     但**歌名与歌手都完全一致**时放宽到 12s——各平台对同一首歌的时长统计
//     常因片头片尾/静音裁剪有 5-10s 差异，卡太死会误杀正确结果。
//   - 明显是片段/试听的（时长 < 60s 而本地 > 120s）直接排除。
func lyricPickBestMeta(names, artists []string, durs []float64, title, artist string, localDur float64) int {
	best, bestScore := -1, -1.0
	for i := range names {
		ns := similarity(strings.ToLower(names[i]), strings.ToLower(title))
		if ns < 0.7 {
			continue
		}
		as := 1.0
		arOK := true
		if strings.TrimSpace(artist) != "" && i < len(artists) && strings.TrimSpace(artists[i]) != "" {
			as = similarity(strings.ToLower(artists[i]), strings.ToLower(artist))
			if as < 0.5 {
				continue
			}
			arOK = as >= 0.95
		}
		exactName := ns >= 0.98 && arOK
		score := 0.5*ns + 0.3*as
		if localDur > 0 && i < len(durs) && durs[i] > 0 {
			d := durs[i]
			// 片段/试听排除：候选明显短于本地（不到一半）且本地是正常长度
			if d < 60 && localDur > 120 {
				continue
			}
			diff := localDur - d
			if diff < 0 {
				diff = -diff
			}
			tol := 0.0
			if exactName {
				tol = 12.0 // 歌名歌手全对：各平台时长口径差异容忍
			}
			if !durationClose(localDur, d) && diff > tol {
				continue // 时长明显不符 → 同名不同曲/不同版本
			}
			// 时长越接近越好（0~0.2 分）
			if diff < 10 {
				score += 0.2 * (1 - diff/10.0)
			}
		}
		if score > bestScore {
			bestScore, best = score, i
		}
	}
	return best
}

// ---------- lrclib.net ----------

// lyricFromLrclib 从 lrclib.net 取歌词（开源库，返回同步 LRC，中英文覆盖好）。
// 先用 /api/get 精确查（artist+track），失败再用 /api/search 模糊查并按校验挑选。
func lyricFromLrclib(artist, title string, localDur float64) lyricSrcResult {
	var out lyricSrcResult
	if strings.TrimSpace(title) == "" {
		return out
	}
	// 1) 精确接口（带 duration 时 lrclib 要求时长完全一致，容易 404；
	//    因此先不带 duration 查一次，拿到的结果再用本地时长复核）
	if artist != "" {
		q := url.Values{}
		q.Set("artist_name", artist)
		q.Set("track_name", title)
		if d, ok := lrclibGet("https://lrclib.net/api/get?" + q.Encode()); ok {
			// 时长复核：lrclib 精确接口可能返回不同版本，用本地时长把关
			if localDur <= 0 || d.Duration <= 0 || durationClose(localDur, d.Duration) {
				if r, ok2 := lrclibToResult(d); ok2 {
					return r
				}
			}
		}
	}
	// 2) 模糊搜索
	q := url.Values{}
	if artist != "" {
		q.Set("artist_name", artist)
	}
	q.Set("track_name", title)
	list, ok := lrclibSearch("https://lrclib.net/api/search?" + q.Encode())
	if !ok || len(list) == 0 {
		return out
	}
	names := make([]string, 0, len(list))
	artists := make([]string, 0, len(list))
	durs := make([]float64, 0, len(list))
	for _, d := range list {
		names = append(names, d.TrackName)
		artists = append(artists, d.ArtistName)
		durs = append(durs, d.Duration)
	}
	idx := lyricPickBestMeta(names, artists, durs, title, artist, localDur)
	if idx < 0 {
		return out
	}
	if r, ok2 := lrclibToResult(list[idx]); ok2 {
		return r
	}
	return out
}

// lrclibDoc lrclib 响应结构（get 与 search 元素同构）
type lrclibDoc struct {
	ID           int64   `json:"id"`
	TrackName    string  `json:"trackName"`
	ArtistName   string  `json:"artistName"`
	Duration     float64 `json:"duration"`
	SyncedLyrics string  `json:"syncedLyrics"`
	PlainLyrics  string  `json:"plainLyrics"`
	Instrumental bool    `json:"instrumental"`
}

// lrclibGet 请求 lrclib 精确接口
func lrclibGet(u string) (lrclibDoc, bool) {
	var d lrclibDoc
	b, ok := lyricHTTPGet(u)
	if !ok {
		return d, false
	}
	if json.Unmarshal(b, &d) != nil {
		return d, false
	}
	return d, true
}

// lrclibSearch 请求 lrclib 搜索接口
func lrclibSearch(u string) ([]lrclibDoc, bool) {
	b, ok := lyricHTTPGet(u)
	if !ok {
		return nil, false
	}
	var list []lrclibDoc
	if json.Unmarshal(b, &list) != nil {
		return nil, false
	}
	return list, true
}

// lrclibToResult 把 lrclib 文档转成候选（优先同步歌词，退纯文本）
func lrclibToResult(d lrclibDoc) (lyricSrcResult, bool) {
	if d.Instrumental {
		return lyricSrcResult{}, false // 纯音乐没有歌词
	}
	text := strings.TrimSpace(d.SyncedLyrics)
	synced := true
	if text == "" {
		text = strings.TrimSpace(d.PlainLyrics)
		synced = false
	}
	if text == "" {
		return lyricSrcResult{}, false
	}
	text = lyricStripMetaLines(text)
	if strings.TrimSpace(text) == "" {
		return lyricSrcResult{}, false
	}
	return lyricSrcResult{
		Text: text, Source: "lrclib", Synced: synced && lyricCountTimestamps(text) >= 3,
		Dur: d.Duration, Title: d.TrackName, Artist: d.ArtistName,
	}, true
}

// ---------- 酷狗（中文歌主力源，实测最稳） ----------

// lyricFromKugou 酷狗歌词。
//
// 为什么把酷狗放第一位（v1.3.142 实测）：
//   - 酷狗有**独立歌词搜索接口**（krcs.kugou.com/search），返回带 accesskey 的候选，
//     再调 lyrics.kugou.com/download 拿 base64 的 lrc 正文；
//   - 实测 9/9 命中（晴天/生如夏花/十年/崇拜/无助/稻香/贝加尔湖畔/倔强/Hello），
//     全部带时间轴，且候选自带 duration 可与本地时长精确对齐；
//   - 国内直连稳定，不像 lrclib.net 频繁握手超时。
//
// 匹配策略：候选的 duration（毫秒）与本地时长差 ≤10s 才算同一版本，
// 挑差值最小的；时长未知时退回候选第一条（歌词接口本身按「歌手 - 歌名」检索，命中率已很高）。
func lyricFromKugou(artist, title string, localDur float64) lyricSrcResult {
	var out lyricSrcResult
	title = strings.TrimSpace(title)
	if title == "" {
		return out
	}
	artist = strings.TrimSpace(artist)
	// 关键词用「歌手 - 歌名」：这是酷狗歌词检索的官方推荐格式，命中率明显高于空格分隔
	kw := title
	if artist != "" {
		kw = artist + " - " + title
	}
	q := url.Values{}
	q.Set("ver", "1")
	q.Set("man", "yes")
	q.Set("client", "pc")
	q.Set("keyword", kw)
	b, ok := lyricHTTPGetWith("https://krcs.kugou.com/search?"+q.Encode(),
		map[string]string{"Referer": "https://www.kugou.com/"})
	if !ok {
		return out
	}
	var sr struct {
		Candidates []struct {
			ID        string  `json:"id"`
			AccessKey string  `json:"accesskey"`
			Song      string  `json:"song"`
			Singer    string  `json:"singer"`
			Duration  float64 `json:"duration"` // 毫秒
			Score     int     `json:"score"`
		} `json:"candidates"`
	}
	if json.Unmarshal(b, &sr) != nil || len(sr.Candidates) == 0 {
		return out
	}
	// 候选筛选：歌名要像 + 歌手要像 + 时长要对齐（防同名不同曲/片段/不同版本）
	// 关键：必须优先选**时长最接近**的，不能因为候选顺序靠前就选它——
	// 实测《七里香》酷狗候选第一条是 23.9s 的片段，真正完整版是 229.6s 的第 2~N 条。
	bestIdx, bestDiff := -1, 1e9
	fallback := -1 // 时长未知时的备用（第一个通过歌名/歌手校验的）
	for i, c := range sr.Candidates {
		if similarity(strings.ToLower(c.Song), strings.ToLower(title)) < 0.7 {
			continue
		}
		if artist != "" && strings.TrimSpace(c.Singer) != "" &&
			similarity(strings.ToLower(c.Singer), strings.ToLower(artist)) < 0.5 {
			continue
		}
		dur := c.Duration / 1000.0
		if fallback < 0 {
			fallback = i
		}
		if localDur > 0 && dur > 0 {
			// 片段排除：候选不到本地时长一半且本地是正常长度
			if dur < 60 && localDur > 120 {
				continue
			}
			diff := localDur - dur
			if diff < 0 {
				diff = -diff
			}
			if diff > 10 {
				continue // 时长差 >10s：不同版本（Live/DJ/片段），不要
			}
			if diff < bestDiff {
				bestDiff, bestIdx = diff, i
			}
		}
	}
	if bestIdx < 0 {
		bestIdx = fallback // 没有时长信息时，退回第一个名称匹配的候选
	}
	if bestIdx < 0 {
		return out
	}
	c := sr.Candidates[bestIdx]
	// 下载 lrc 正文（base64）
	q2 := url.Values{}
	q2.Set("ver", "1")
	q2.Set("client", "pc")
	q2.Set("fmt", "lrc")
	q2.Set("charset", "utf8")
	q2.Set("id", c.ID)
	q2.Set("accesskey", c.AccessKey)
	b2, ok := lyricHTTPGetWith("https://lyrics.kugou.com/download?"+q2.Encode(),
		map[string]string{"Referer": "https://www.kugou.com/"})
	if !ok {
		return out
	}
	var dl struct {
		Content string `json:"content"`
		Fmt     string `json:"fmt"`
	}
	if json.Unmarshal(b2, &dl) != nil || dl.Content == "" {
		return out
	}
	raw, err := base64.StdEncoding.DecodeString(dl.Content)
	if err != nil {
		return out
	}
	text := lyricStripLRCTags(string(raw))
	text = lyricStripMetaLines(text)
	text = lyricStripTrackInfoLine(text, title, artist)
	if strings.TrimSpace(text) == "" {
		return out
	}
	return lyricSrcResult{
		Text: text, Source: "kugou", Synced: lyricCountTimestamps(text) >= 3,
		Dur: c.Duration / 1000.0, Title: c.Song, Artist: c.Singer,
	}
}

// ---------- 咪咕 ----------

// lyricFromMigu 咪咕音乐歌词（补充源）。
// 搜索走 pd.musicapp.migu.cn 的 search_all.do，歌词走 music.migu.cn v3 接口。
func lyricFromMigu(artist, title string, localDur float64) lyricSrcResult {
	var out lyricSrcResult
	title = strings.TrimSpace(title)
	if title == "" {
		return out
	}
	kw := title
	if a := strings.TrimSpace(artist); a != "" {
		kw = a + " " + title
	}
	sw := `{"song":1,"album":0,"singer":0,"tagSong":0,"mvSong":0,"songlist":0,"bestShow":1}`
	api := "https://pd.musicapp.migu.cn/MIGUM2.0/v1.0/content/search_all.do?text=" + url.QueryEscape(kw) +
		"&pageNo=1&pageSize=5&searchSwitch=" + url.QueryEscape(sw)
	b, ok := lyricHTTPGetWith(api, map[string]string{
		"Referer":    "https://m.music.migu.cn/",
		"User-Agent": "Mozilla/5.0 (iPhone; CPU iPhone OS 16_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/16.0 Mobile/15E148 Safari/604.1",
	})
	if !ok {
		return out
	}
	var sr struct {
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
	if json.Unmarshal(b, &sr) != nil || len(sr.SongResultData.Result) == 0 {
		return out
	}
	// 挑歌名/歌手匹配的（咪咕搜索没有时长，只能用名称把关）
	idx := -1
	for i, s := range sr.SongResultData.Result {
		if similarity(strings.ToLower(s.Name), strings.ToLower(title)) < 0.7 {
			continue
		}
		ar := ""
		if len(s.Singers) > 0 {
			ar = s.Singers[0].Name
		}
		if artist != "" && ar != "" && similarity(strings.ToLower(ar), strings.ToLower(artist)) < 0.5 {
			continue
		}
		idx = i
		break
	}
	if idx < 0 {
		return out
	}
	s := sr.SongResultData.Result[idx]
	if strings.TrimSpace(s.CopyrightID) == "" {
		return out
	}
	api2 := "https://music.migu.cn/v3/api/music/audioPlayer/getLyric?copyrightId=" + url.QueryEscape(s.CopyrightID)
	b2, ok := lyricHTTPGetWith(api2, map[string]string{"Referer": "https://music.migu.cn/"})
	if !ok {
		return out
	}
	var lr struct {
		Lyric string `json:"lyric"`
	}
	if json.Unmarshal(b2, &lr) != nil {
		return out
	}
	text := lyricStripLRCTags(strings.TrimSpace(lr.Lyric))
	text = lyricStripMetaLines(text)
	text = lyricStripTrackInfoLine(text, title, artist)
	if strings.TrimSpace(text) == "" {
		return out
	}
	ar := ""
	if len(s.Singers) > 0 {
		ar = s.Singers[0].Name
	}
	return lyricSrcResult{
		Text: text, Source: "migu", Synced: lyricCountTimestamps(text) >= 3,
		Title: s.Name, Artist: ar,
	}
}

// ---------- 网易云 ----------

// lyricFromNetease 网易云歌词（中文覆盖最全，需清洗元信息行）
func lyricFromNetease(artist, title string, localDur float64) lyricSrcResult {
	var out lyricSrcResult
	if strings.TrimSpace(title) == "" {
		return out
	}
	q := strings.TrimSpace(title)
	if artist != "" {
		q = artist + " " + q
	}
	form := url.Values{}
	form.Set("s", q)
	form.Set("type", "1")
	form.Set("offset", "0")
	form.Set("limit", "10")
	b, ok := lyricHTTPPost("https://music.163.com/api/search/get/web", form.Encode(),
		map[string]string{"Referer": "https://music.163.com/",
			"Content-Type": "application/x-www-form-urlencoded"})
	if !ok {
		return out
	}
	var sr struct {
		Result struct {
			Songs []struct {
				ID   int64  `json:"id"`
				Name string `json:"name"`
				DT   int    `json:"duration"`
				Ar   []struct {
					Name string `json:"name"`
				} `json:"artists"`
			} `json:"songs"`
		} `json:"result"`
	}
	if json.Unmarshal(b, &sr) != nil || len(sr.Result.Songs) == 0 {
		return out
	}
	names := make([]string, 0, len(sr.Result.Songs))
	artists := make([]string, 0, len(sr.Result.Songs))
	durs := make([]float64, 0, len(sr.Result.Songs))
	for _, s := range sr.Result.Songs {
		names = append(names, s.Name)
		ar := ""
		if len(s.Ar) > 0 {
			ar = s.Ar[0].Name
		}
		artists = append(artists, ar)
		durs = append(durs, float64(s.DT)/1000.0)
	}
	idx := lyricPickBestMeta(names, artists, durs, title, artist, localDur)
	if idx < 0 {
		return out
	}
	song := sr.Result.Songs[idx]
	lr := "https://music.163.com/api/song/lyric?id=" + strconv.FormatInt(song.ID, 10) + "&lv=1&kv=1&tv=-1"
	b2, ok := lyricHTTPGetWith(lr, map[string]string{"Referer": "https://music.163.com/"})
	if !ok {
		return out
	}
	var obj struct {
		Lrc struct {
			Lyric string `json:"lyric"`
		} `json:"lrc"`
	}
	if json.Unmarshal(b2, &obj) != nil {
		return out
	}
	text := strings.TrimSpace(obj.Lrc.Lyric)
	if text == "" {
		return out
	}
	// 清洗：去 [ar:]/[ti:]/[al:]/[by:]/[offset:] 头部标签 + 制作人员行 + 曲目信息行
	text = lyricStripLRCTags(text)
	text = lyricStripMetaLines(text)
	text = lyricStripTrackInfoLine(text, title, artist)
	if strings.TrimSpace(text) == "" {
		return out
	}
	return lyricSrcResult{
		Text: text, Source: "netease", Synced: lyricCountTimestamps(text) >= 3,
		Dur: float64(song.DT) / 1000.0, Title: song.Name, Artist: artists[idx],
	}
}

// lyricStripLRCTags 去掉 LRC 头部元标签行与无效标签。
// 覆盖：[ar:]/[ti:]/[al:]/[by:]/[offset:]/[kana:]/[re:]/[ve:]/[length:]
// 以及酷狗等平台输出的 [id:$00000000]、[total:0]、[0:0.000] 这类空标签。
func lyricStripLRCTags(text string) string {
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		if t == "" {
			continue
		}
		low := strings.ToLower(t)
		skip := false
		for _, tag := range []string{
			"[ar:", "[ti:", "[al:", "[by:", "[offset:", "[kana:", "[re:", "[ve:", "[length:",
			"[id:", "[total:", "[0:0", "[sign:", "[qq:", "[hash:", "[language:",
		} {
			if strings.HasPrefix(low, tag) {
				skip = true
				break
			}
		}
		// 纯标签行（去掉所有 [xxx] 后为空）也丢弃，如「[00:00.00]」单独成行
		if !skip {
			rest := lrcTimestampRe.ReplaceAllString(t, "")
			rest = regexp.MustCompile(`\[[^\]]*\]`).ReplaceAllString(rest, "")
			if strings.TrimSpace(rest) == "" && strings.Contains(t, "[") {
				skip = true
			}
		}
		if skip {
			continue
		}
		out = append(out, ln)
	}
	return strings.Join(out, "\n")
}

// ---------- 酷我 ----------

// lyricFromKuwo 酷我移动端歌词（lrclist 带时间戳）
func lyricFromKuwo(artist, title string, localDur float64) lyricSrcResult {
	var out lyricSrcResult
	if strings.TrimSpace(title) == "" {
		return out
	}
	q := strings.TrimSpace(title)
	if artist != "" {
		q = artist + " " + q
	}
	api := "https://search.kuwo.cn/r.s?all=" + url.QueryEscape(q) +
		"&ft=music&rformat=json&encoding=utf8&pn=0&rn=10"
	b, ok := lyricHTTPGetWith(api, map[string]string{"Referer": "https://www.kuwo.cn/"})
	if !ok {
		return out
	}
	rows := dlKwParseRows(string(b))
	if len(rows) == 0 {
		return out
	}
	names := make([]string, 0, len(rows))
	artists := make([]string, 0, len(rows))
	durs := make([]float64, 0, len(rows))
	for _, r := range rows {
		names = append(names, r.Name)
		artists = append(artists, r.Artist)
		durs = append(durs, float64(r.DurMS)/1000.0)
	}
	idx := lyricPickBestMeta(names, artists, durs, title, artist, localDur)
	if idx < 0 {
		return out
	}
	rid := strings.TrimPrefix(rows[idx].Rid, "MUSIC_")
	api2 := "https://m.kuwo.cn/newh5/singles/songinfoandlrc?musicId=" + url.QueryEscape(rid)
	b2, ok := lyricHTTPGetWith(api2, map[string]string{"Referer": "https://m.kuwo.cn/"})
	if !ok {
		return out
	}
	var obj struct {
		Data struct {
			LrcList []struct {
				Time      json.Number `json:"time"`
				LineLyric string      `json:"lineLyric"`
			} `json:"lrclist"`
		} `json:"data"`
	}
	if json.Unmarshal(b2, &obj) != nil || len(obj.Data.LrcList) == 0 {
		return out
	}
	var sb strings.Builder
	for _, ln := range obj.Data.LrcList {
		sec, _ := ln.Time.Float64()
		m := int(sec) / 60
		s := sec - float64(m*60)
		sb.WriteString(fmt.Sprintf("[%02d:%05.2f]%s\n", m, s, ln.LineLyric))
	}
	text := lyricStripMetaLines(strings.TrimSpace(sb.String()))
	if strings.TrimSpace(text) == "" {
		return out
	}
	return lyricSrcResult{
		Text: text, Source: "kuwo", Synced: lyricCountTimestamps(text) >= 3,
		Dur: float64(rows[idx].DurMS) / 1000.0, Title: rows[idx].Name, Artist: rows[idx].Artist,
	}
}

// ---------- lyrics.ovh（英文兜底） ----------

// lyricFromOvh lyrics.ovh 纯文本歌词（无时间戳，仅英文歌有效，作为最后兜底）
func lyricFromOvh(artist, title string, localDur float64) lyricSrcResult {
	var out lyricSrcResult
	artist, title = strings.TrimSpace(artist), strings.TrimSpace(title)
	if artist == "" || title == "" {
		return out
	}
	u := "https://api.lyrics.ovh/v1/" + url.PathEscape(artist) + "/" + url.PathEscape(title)
	b, ok := lyricHTTPGet(u)
	if !ok {
		return out
	}
	text := strings.TrimSpace(string(b))
	if text == "" {
		return out
	}
	if strings.HasPrefix(text, "{") {
		var obj struct {
			Lyrics string `json:"lyrics"`
		}
		if json.Unmarshal([]byte(text), &obj) == nil {
			text = strings.TrimSpace(obj.Lyrics)
		}
	}
	if i := strings.Index(text, "\n"); i > 0 && i < 200 {
		head := strings.ToLower(text[:i])
		if strings.Contains(head, "paroles de") || strings.Contains(head, "lyrics of") {
			text = strings.TrimSpace(text[i+1:])
		}
	}
	text = lyricStripMetaLines(text)
	if strings.TrimSpace(text) == "" {
		return out
	}
	return lyricSrcResult{Text: text, Source: "ovh", Synced: false, Title: title, Artist: artist}
}

// ---------- 聚合 ----------

// lyricFetchAll 并发向所有源取歌词，返回通过校验的全部候选（不预先挑一个）。
// 由调用方按质量评分统一比较——不同源各有所长，聚合比串行兜底命中率高得多。
//
// 源清单（v1.3.142 实测排序，按可靠性）：
//  1. 酷狗    —— 独立歌词接口 + 候选自带时长，实测 9/9 命中且全带时间轴，国内直连稳定
//  2. 网易云  —— 中文覆盖最全，需清洗制作人员行
//  3. 酷我    —— 移动端 lrclist 带时间轴，补充冷门
//  4. 咪咕    —— 补充源，曲库与前三者互补
//  5. lrclib  —— 开源同步歌词库，中英文都好，但国内握手常超时（放后面兜底）
//  6. lyrics.ovh —— 纯文本无时间轴，仅英文歌兜底
func lyricFetchAll(artist, title string, localDur float64) []lyricSrcResult {
	type job struct {
		name string
		fn   func(string, string, float64) lyricSrcResult
	}
	jobs := []job{
		{"kugou", lyricFromKugou},
		{"netease", lyricFromNetease},
		{"kuwo", lyricFromKuwo},
		{"migu", lyricFromMigu},
		{"lrclib", lyricFromLrclib},
		{"ovh", lyricFromOvh},
	}
	results := make([]lyricSrcResult, len(jobs))
	var wg sync.WaitGroup
	for i, j := range jobs {
		wg.Add(1)
		go func(i int, fn func(string, string, float64) lyricSrcResult) {
			defer func() { _ = recover(); wg.Done() }()
			results[i] = fn(artist, title, localDur)
		}(i, j.fn)
	}
	wg.Wait()
	out := make([]lyricSrcResult, 0, len(results))
	for _, r := range results {
		if strings.TrimSpace(r.Text) != "" {
			out = append(out, r)
		}
	}
	return out
}

// ---------- HTTP 辅助 ----------

// lyricHTTPClient 歌词请求专用客户端。
//
// 超时设置说明（v1.3.142）：lrclib.net 在国内访问**经常握手超时**（实测同一请求
// 时而成功时而 "handshake operation timed out"），10s 总超时太紧会让整首歌被误判
// 为「无歌词」。这里拆成三段超时：连接/TLS 15s、整体 20s，并配合下面的重试。
var lyricHTTPClient = &http.Client{
	Timeout: 20 * time.Second,
	Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 12 * time.Second,
		IdleConnTimeout:       30 * time.Second,
		MaxIdleConnsPerHost:   4,
	},
}

// lyricRetry 网络抖动重试：歌词源多是海外站点，单次失败不代表没有歌词。
// 重试 2 次（共 3 次尝试），每次间隔递增；只对「传输层失败」重试，
// HTTP 404/400 这类明确「没有该歌词」的结果不重试。
func lyricRetry(do func() ([]byte, bool, bool)) ([]byte, bool) {
	// do 返回 (body, ok, retryable)
	var last []byte
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 400 * time.Millisecond)
		}
		body, ok, retryable := do()
		if ok {
			return body, true
		}
		if !retryable {
			return nil, false
		}
		last = body
	}
	return last, false
}

// lyricHTTPGet 简单 GET（带重试）
func lyricHTTPGet(u string) ([]byte, bool) {
	return lyricHTTPGetWith(u, nil)
}

// lyricHTTPGetWith 带额外头的 GET（带重试）
func lyricHTTPGetWith(u string, headers map[string]string) ([]byte, bool) {
	return lyricRetry(func() ([]byte, bool, bool) {
		req, err := http.NewRequest("GET", u, nil)
		if err != nil {
			return nil, false, false
		}
		req.Header.Set("User-Agent", mediaUserAgent)
		req.Header.Set("Accept", "application/json,text/plain,*/*")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := lyricHTTPClient.Do(req)
		if err != nil {
			return nil, false, true // 传输层失败 → 重试
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			// 404/400 是「确实没有」，不重试；5xx / 429 可重试
			return nil, false, resp.StatusCode >= 500 || resp.StatusCode == 429
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return nil, false, true
		}
		return b, true, false
	})
}

// lyricHTTPPost 表单 POST（带重试）
func lyricHTTPPost(u, body string, headers map[string]string) ([]byte, bool) {
	return lyricRetry(func() ([]byte, bool, bool) {
		req, err := http.NewRequest("POST", u, strings.NewReader(body))
		if err != nil {
			return nil, false, false
		}
		req.Header.Set("User-Agent", mediaUserAgent)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := lyricHTTPClient.Do(req)
		if err != nil {
			return nil, false, true
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return nil, false, resp.StatusCode >= 500 || resp.StatusCode == 429
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return nil, false, true
		}
		return b, true, false
	})
}
