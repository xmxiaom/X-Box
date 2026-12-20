// 在线元数据客户端：全部使用免密钥的公开 API
//
//	MusicBrainz（https://musicbrainz.org/ws/2）
//	  权威音乐元数据（歌手/专辑/歌名/年份/音轨号），无需 API Key。
//	  硬性要求：必须带可识别的 User-Agent，否则 403；限速 1 请求/秒/IP。
//	iTunes Search（https://itunes.apple.com/search）
//	  免密钥，用于补充封面、时长、专辑；限速约 20 次/分钟。
//	Cover Art Archive（https://coverartarchive.org）
//	  按 MusicBrainz release MBID 取封面，无需密钥。
//	lyrics.ovh（https://api.lyrics.ovh/v1）
//	  免密钥歌词接口，返回纯文本歌词。
//
// 所有请求均带超时与失败降级：在线服务不可用时退回本地启发式结果。
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// mediaHTTP 全局客户端（在线元数据）
var mediaHTTP = &http.Client{Timeout: 12 * time.Second}

// mediaUserAgent MusicBrainz 要求可识别的 UA（应用名/版本/联系方式）
const mediaUserAgent = "X-Box-MediaManager/1.0 (https://github.com/xmxiaom/X-Box)"

// musicBrainzLimiter 限速器：保证两次请求间隔 ≥1.1 秒
var musicBrainzLimiter = struct {
	sync.Mutex
	last time.Time
}{}

// mbWait 等待限速窗口
func mbWait() {
	musicBrainzLimiter.Lock()
	defer musicBrainzLimiter.Unlock()
	wait := 1100*time.Millisecond - time.Since(musicBrainzLimiter.last)
	if wait > 0 {
		time.Sleep(wait)
	}
	musicBrainzLimiter.last = time.Now()
}

// ---------- MusicBrainz ----------

// mbRecording 搜索结果
type mbRecording struct {
	ID           string `json:"id"`
	Title        string `json:"title"`
	Score        int    `json:"score"`
	Length       int    `json:"length"`
	ArtistCredit []struct {
		Name   string `json:"name"`
		Artist struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"artist"`
	} `json:"artist-credit"`
	Releases []struct {
		ID     string `json:"id"`
		Title  string `json:"title"`
		Date   string `json:"date"`
		Status string `json:"status"`
		Media  []struct {
			Format     string `json:"format"`
			TrackCount int    `json:"track-count"`
			Position   int    `json:"position"`
		} `json:"media"`
	} `json:"releases"`
}

// mbSearchResp MusicBrainz 搜索响应
type mbSearchResp struct {
	Recordings []mbRecording `json:"recordings"`
	Count      int           `json:"count"`
}

// mbFetchJSON 发起 MusicBrainz 请求（自动限速 + UA）
func mbFetchJSON(path string, out any) error {
	mbWait()
	req, err := http.NewRequest("GET", "https://musicbrainz.org/ws/2"+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", mediaUserAgent)
	req.Header.Set("Accept", "application/json")
	resp, err := mediaHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("MusicBrainz HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// mbSearchRecording 按歌名+歌手搜索录音
// 返回按得分排序的候选列表
func mbSearchRecording(title, artist string, limit int) ([]mbRecording, error) {
	if limit <= 0 || limit > 25 {
		limit = 5
	}
	q := url.QueryEscape("recording:" + title)
	if artist != "" {
		q += " AND " + url.QueryEscape("artist:"+artist)
	}
	path := fmt.Sprintf("/recording?query=%s&fmt=json&limit=%d", q, limit)
	var resp mbSearchResp
	if err := mbFetchJSON(path, &resp); err != nil {
		return nil, err
	}
	return resp.Recordings, nil
}

// mbMetaFromRecording 把 MusicBrainz 录音结果转成 MediaMeta
func mbMetaFromRecording(rec mbRecording) MediaMeta {
	var m MediaMeta
	m.Title = rec.Title
	if len(rec.ArtistCredit) > 0 {
		// 拼接全部 artist-credit（feat. 等）
		names := make([]string, 0, len(rec.ArtistCredit))
		for _, ac := range rec.ArtistCredit {
			if ac.Name != "" {
				names = append(names, ac.Name)
			} else if ac.Artist.Name != "" {
				names = append(names, ac.Artist.Name)
			}
		}
		m.Artist = strings.Join(names, ", ")
	}
	// 选一个 release 作为专辑来源（优先官方发行）
	if len(rec.Releases) > 0 {
		best := rec.Releases[0]
		for _, r := range rec.Releases {
			if r.Status == "Official" {
				best = r
				break
			}
		}
		m.Album = best.Title
		m.Year = parseYear(best.Date)
		for _, med := range best.Media {
			if med.TrackCount > 0 {
				m.TrackTotal = med.TrackCount
			}
			break
		}
	}
	m.Duration = float64(rec.Length) / 1000.0
	return m
}

// mbLookupRelease 取 release 的 MBID（用于封面）
func mbLookupRelease(title, artist string) (string, string) {
	q := url.QueryEscape("release:" + title)
	if artist != "" {
		q += " AND " + url.QueryEscape("artist:"+artist)
	}
	path := fmt.Sprintf("/release?query=%s&fmt=json&limit=3", q)
	var resp struct {
		Releases []struct {
			ID    string `json:"id"`
			Title string `json:"title"`
			Date  string `json:"date"`
		} `json:"releases"`
	}
	if err := mbFetchJSON(path, &resp); err != nil {
		return "", ""
	}
	if len(resp.Releases) == 0 {
		return "", ""
	}
	return resp.Releases[0].ID, resp.Releases[0].Title
}

// mbFetchCover 按 release MBID 取封面（front cover）
func mbFetchCover(mbid string) []byte {
	if mbid == "" {
		return nil
	}
	url := "https://coverartarchive.org/release/" + url.PathEscape(mbid)
	resp, err := mediaHTTP.Get(url)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil
	}
	var list []struct {
		Front bool     `json:"front"`
		Image string   `json:"image"`
		Thumb string   `json:"thumbnail"`
		Types []string `json:"types"`
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil
	}
	if err := json.Unmarshal(b, &list); err != nil {
		return nil
	}
	for _, it := range list {
		if it.Front {
			return downloadImage(it.Image)
		}
	}
	if len(list) > 0 {
		return downloadImage(list[0].Image)
	}
	return nil
}

// downloadImage 下载图片（限制大小）
func downloadImage(u string) []byte {
	if u == "" {
		return nil
	}
	resp, err := mediaHTTP.Get(u)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil
	}
	ct := resp.Header.Get("Content-Type")
	if ct != "" && !strings.Contains(ct, "image") {
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil
	}
	return b
}

// ---------- iTunes Search（兜底 + 封面） ----------

// itunesResp iTunes 搜索响应
type itunesResp struct {
	ResultCount int           `json:"resultCount"`
	Results     []itunesTrack `json:"results"`
}

// itunesTrack iTunes 单条结果
type itunesTrack struct {
	TrackName        string `json:"trackName"`
	ArtistName       string `json:"artistName"`
	CollectionName   string `json:"collectionName"`
	ReleaseDate      string `json:"releaseDate"`
	TrackTimeMillis  int    `json:"trackTimeMillis"`
	TrackNumber      int    `json:"trackNumber"`
	TrackCount       int    `json:"trackCount"`
	PrimaryGenreName string `json:"primaryGenreName"`
	ArtworkUrl100    string `json:"artworkUrl100"`
}

// itunesSearch 搜索 iTunes 曲库
func itunesSearch(title, artist string, limit int) (itunesResp, error) {
	var out itunesResp
	if limit <= 0 || limit > 20 {
		limit = 5
	}
	params := url.Values{}
	params.Set("term", strings.TrimSpace(title+" "+artist))
	params.Set("media", "music")
	params.Set("entity", "song")
	params.Set("limit", strconv.Itoa(limit))
	req, err := http.NewRequest("GET", "https://itunes.apple.com/search?"+params.Encode(), nil)
	if err != nil {
		return out, err
	}
	req.Header.Set("User-Agent", mediaUserAgent)
	resp, err := mediaHTTP.Do(req)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return out, fmt.Errorf("iTunes HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return out, err
	}
	// iTunes 返回的 Content-Type 有时是 text/javascript，严格 JSON 解析器会拒
	err = json.Unmarshal(b, &out)
	return out, err
}

// itunesMetaFromResult 转成 MediaMeta
func itunesMetaFromResult(r itunesTrack) MediaMeta {
	var m MediaMeta
	m.Title = r.TrackName
	m.Artist = r.ArtistName
	m.Album = r.CollectionName
	m.Year = parseYear(r.ReleaseDate)
	m.Track = r.TrackNumber
	m.TrackTotal = r.TrackCount
	m.Genre = r.PrimaryGenreName
	m.Duration = float64(r.TrackTimeMillis) / 1000.0
	return m
}

// itunesCoverURL 取大尺寸封面 URL（替换 100x100 为 600x600）
func itunesCoverURL(u string) string {
	if u == "" {
		return ""
	}
	return strings.Replace(u, "100x100", "600x600", 1)
}

// ---------- 歌词 ----------

// fetchLyrics 从 lyrics.ovh 取歌词（免密钥）
func fetchLyrics(artist, title string) string {
	artist = strings.TrimSpace(artist)
	title = strings.TrimSpace(title)
	if artist == "" || title == "" {
		return ""
	}
	u := "https://api.lyrics.ovh/v1/" + url.PathEscape(artist) + "/" + url.PathEscape(title)
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", mediaUserAgent)
	resp, err := mediaHTTP.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return ""
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if err != nil {
		return ""
	}
	text := strings.TrimSpace(string(b))
	if text == "" {
		return ""
	}
	// lyrics.ovh 偶尔返回 JSON（{"lyrics":"..."}）
	if strings.HasPrefix(text, "{") {
		var obj struct {
			Lyrics string `json:"lyrics"`
		}
		if json.Unmarshal([]byte(text), &obj) == nil {
			return strings.TrimSpace(obj.Lyrics)
		}
	}
	// 去掉 "Paroles de ..." 之类的头部
	if i := strings.Index(text, "\n"); i > 0 && i < 200 {
		head := text[:i]
		if strings.Contains(strings.ToLower(head), "paroles de") ||
			strings.Contains(strings.ToLower(head), "lyrics of") {
			text = strings.TrimSpace(text[i+1:])
		}
	}
	return text
}

// ---------- 综合匹配 ----------

// onlineMatchResult 在线匹配结果
type onlineMatchResult struct {
	Meta   MediaMeta
	Cover  []byte
	Lyrics string
	Source string // musicbrainz / itunes
	OK     bool
	Err    string
}

// matchMusicOnline 在线匹配歌曲元数据
// 顺序：MusicBrainz（权威）→ iTunes（兜底 + 封面）
func matchMusicOnline(title, artist, album string) onlineMatchResult {
	return matchMusicOnlineDur(title, artist, album, 0)
}

// matchMusicOnlineDur 带本地时长（秒）的版本，用于排除同名不同曲。
//
// v1.3.141 修复：原实现 iTunes 分支直接取 Results[0]，既不校验歌名也不校验歌手。
// iTunes 搜索「歌名 歌手」会返回一堆相关但不相同的曲目（翻唱、同名、歌手精选集），
// 取第一条常把别的歌的专辑/年份/时长写进标签，甚至触发后续错误改名。
// 现在必须过「歌名像 + 歌手像 +（有时长时）时长吻合」三道关，全不满足则视为未匹配。
func matchMusicOnlineDur(title, artist, album string, localDur float64) onlineMatchResult {
	var res onlineMatchResult
	if title == "" {
		res.Err = "缺少歌名，无法在线匹配"
		return res
	}

	// 1) MusicBrainz
	if cands, err := mbSearchRecording(title, artist, 5); err == nil && len(cands) > 0 {
		best := pickBestRecording(cands, title, artist)
		m := mbMetaFromRecording(best)
		// 歌手/歌名不匹配的结果不采用（pickBestRecording 只按分数排序，可能选到别的歌）
		if m.Title != "" && onlineMetaTrustworthy(m.Title, m.Artist, title, artist, m.Duration, localDur) {
			res.Meta = m
			res.Source = "musicbrainz"
			res.OK = true
			// 封面
			mbid, _ := mbLookupRelease(m.Album, m.Artist)
			if mbid != "" {
				if c := mbFetchCover(mbid); c != nil {
					res.Cover = c
				}
			}
		}
	}

	// 2) iTunes 兜底（补封面/时长/专辑，或 MB 无结果时整体使用）
	if it, err := itunesSearch(title, artist, 5); err == nil && it.ResultCount > 0 {
		// 逐条挑第一个通过校验的，而不是盲目取 Results[0]
		var r *itunesTrack
		for i := range it.Results {
			cand := it.Results[i]
			if !onlineMetaTrustworthy(cand.TrackName, cand.ArtistName, title, artist,
				float64(cand.TrackTimeMillis)/1000.0, localDur) {
				continue
			}
			r = &it.Results[i]
			break
		}
		if r != nil {
			m := itunesMetaFromResult(*r)
			if !res.OK {
				res.Meta = m
				res.Source = "itunes"
				res.OK = true
			} else {
				// 补充缺失项
				if res.Meta.Album == "" {
					res.Meta.Album = m.Album
				}
				if res.Meta.Year == 0 {
					res.Meta.Year = m.Year
				}
				if res.Meta.Duration <= 0 {
					res.Meta.Duration = m.Duration
				}
				if res.Meta.Track == 0 {
					res.Meta.Track = m.Track
				}
				if res.Meta.TrackTotal == 0 {
					res.Meta.TrackTotal = m.TrackTotal
				}
				if res.Meta.Genre == "" {
					res.Meta.Genre = m.Genre
				}
			}
			if res.Cover == nil && r.ArtworkUrl100 != "" {
				res.Cover = downloadImage(itunesCoverURL(r.ArtworkUrl100))
			}
		}
	}

	if !res.OK {
		res.Err = "在线元数据库未找到匹配"
	}
	return res
}

// onlineMetaTrustworthy 在线候选是否可信到可以写进本地标签。
// 三道关（任一不过即拒绝）：
//  1. 歌名相似度 ≥0.7（在线歌名与本地歌名必须基本一致）；
//  2. 本地有歌手信息时，歌手相似度 ≥0.5（防止同名不同人的翻唱）；
//  3. 双方时长都已知时，必须落在 durationClose 容差内（同名不同曲的最终防线）。
//
// 全部满足才算「同一首」，避免把别的歌的专辑/年份/时长/封面写进来。
func onlineMetaTrustworthy(candTitle, candArtist, wantTitle, wantArtist string, candDur, localDur float64) bool {
	if strings.TrimSpace(candTitle) == "" {
		return false
	}
	if similarity(strings.ToLower(candTitle), strings.ToLower(wantTitle)) < 0.7 {
		return false
	}
	if strings.TrimSpace(wantArtist) != "" && strings.TrimSpace(candArtist) != "" {
		if similarity(strings.ToLower(candArtist), strings.ToLower(wantArtist)) < 0.5 {
			return false
		}
	}
	if localDur > 0 && candDur > 0 && !durationClose(localDur, candDur) {
		return false
	}
	return true
}

// pickBestRecording 从候选中挑最匹配的
func pickBestRecording(cands []mbRecording, title, artist string) mbRecording {
	best := cands[0]
	bestScore := -1.0
	for _, c := range cands {
		score := similarity(c.Title, title)
		if artist != "" && len(c.ArtistCredit) > 0 {
			score = 0.7*score + 0.3*similarity(c.ArtistCredit[0].Artist.Name, artist)
		}
		if score > bestScore {
			bestScore = score
			best = c
		}
	}
	return best
}

// fetchLyricsNetease 网易云公开歌词接口（免密钥），中文歌覆盖率高。
// 先搜索 song id，再取 lrc 歌词；只取文本，不写任何状态。
//
// v1.3.141 修复：原实现只按「歌名相似度 + 歌手相似度」选最佳，歌手权重仅 0.3，
// 同名不同曲（如 BEYOND《无助》vs 黄雨勋《无助》、各种《晴天》翻唱）会配上错误歌词。
// 现在：歌手必须基本一致（硬门槛），且若拿到本地时长则**时长也要吻合**。
func fetchLyricsNetease(artist, title string) string {
	return fetchLyricsNeteaseDur(artist, title, 0)
}

// fetchLyricsNeteaseDur 带本地时长（秒）的版本，dur<=0 表示未知（跳过时长校验）。
func fetchLyricsNeteaseDur(artist, title string, dur float64) string {
	q := strings.TrimSpace(title)
	if artist != "" {
		q = artist + " " + q
	}
	if q == "" {
		return ""
	}
	v := url.Values{}
	v.Set("s", q)
	v.Set("type", "1")
	v.Set("offset", "0")
	v.Set("limit", "8")
	req, err := http.NewRequest("POST", "https://music.163.com/api/search/get/web", strings.NewReader(v.Encode()))
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", mediaUserAgent)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", "https://music.163.com/")
	resp, err := mediaHTTP.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return ""
	}
	var sr struct {
		Result struct {
			Songs []struct {
				ID   int64  `json:"id"`
				Name string `json:"name"`
				DT   int    `json:"duration"` // 毫秒
				Ar   []struct {
					Name string `json:"name"`
				} `json:"artists"`
			} `json:"songs"`
		} `json:"result"`
	}
	if json.Unmarshal(b, &sr) != nil || len(sr.Result.Songs) == 0 {
		return ""
	}
	// 选歌手/歌名最匹配的一首：歌名权重 0.6 + 歌手 0.4，且歌手必须够像
	bestID := int64(0)
	bestScore := -1.0
	for _, s := range sr.Result.Songs {
		titleSim := similarity(strings.ToLower(s.Name), strings.ToLower(title))
		if titleSim < 0.7 {
			continue // 歌名都对不上，直接跳过
		}
		sc := titleSim
		if artist != "" && len(s.Ar) > 0 {
			artSim := similarity(strings.ToLower(s.Ar[0].Name), strings.ToLower(artist))
			if artSim < 0.5 {
				continue // 歌手明显不是同一人 → 拒绝（防同名不同曲）
			}
			sc = 0.6*titleSim + 0.4*artSim
		}
		// 时长校验：本地时长已知且候选时长明显不符 → 拒绝
		if dur > 0 && s.DT > 0 && !durationClose(dur, float64(s.DT)/1000.0) {
			continue
		}
		if sc > bestScore {
			bestScore, bestID = sc, s.ID
		}
	}
	if bestID <= 0 {
		return ""
	}
	lr := "https://music.163.com/api/song/lyric?id=" + strconv.FormatInt(bestID, 10) + "&lv=1&kv=1&tv=-1"
	req2, err := http.NewRequest("GET", lr, nil)
	if err != nil {
		return ""
	}
	req2.Header.Set("User-Agent", mediaUserAgent)
	req2.Header.Set("Referer", "https://music.163.com/")
	resp2, err := mediaHTTP.Do(req2)
	if err != nil {
		return ""
	}
	defer resp2.Body.Close()
	b2, err := io.ReadAll(io.LimitReader(resp2.Body, 1<<20))
	if err != nil {
		return ""
	}
	var obj struct {
		Lrc struct {
			Lyric string `json:"lyric"`
		} `json:"lrc"`
	}
	if json.Unmarshal(b2, &obj) != nil {
		return ""
	}
	text := strings.TrimSpace(obj.Lrc.Lyric)
	// 去掉元信息行 [ar:...] [ti:...] [al:...] [by:...] [offset:...]
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		if t == "" || strings.HasPrefix(t, "[ar:") || strings.HasPrefix(t, "[ti:") ||
			strings.HasPrefix(t, "[al:") || strings.HasPrefix(t, "[by:") ||
			strings.HasPrefix(t, "[offset:") {
			continue
		}
		out = append(out, ln)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// fetchLyricsFor 匹配到歌手/歌名后取歌词（多源兜底：lyrics.ovh → 网易云）
func fetchLyricsFor(artist, title string) string {
	return fetchLyricsForDur(artist, title, 0)
}

// fetchLyricsForDur 带本地时长（秒）的版本；dur<=0 表示未知，跳过时长校验。
func fetchLyricsForDur(artist, title string, dur float64) string {
	if l := fetchLyrics(artist, title); l != "" {
		return l
	}
	// 去掉 feat. 部分再试
	if i := strings.Index(strings.ToLower(artist), "feat"); i > 0 {
		short := strings.TrimSpace(artist[:i])
		if l := fetchLyrics(short, title); l != "" {
			return l
		}
	}
	// 中文歌兜底：网易云（免密钥）
	if l := fetchLyricsNeteaseDur(artist, title, dur); l != "" {
		return l
	}
	return ""
}
