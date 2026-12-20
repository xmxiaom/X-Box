package main

// 时长消歧（严谨版）：用音频时长在「同歌手曲目」里反查正确歌名。
//
// 红线：宁可不改，也不能改错。只有在多重证据一致指向同一首歌时才改歌名：
//   1) 在线候选歌名与本地时长明显不符（说明在线歌名可能错了）
//   2) 同歌手曲目里存在**唯一**一首时长高度吻合的曲目（差 ≤1.5 秒）
//   3) 第二接近的曲目明显更远（差 > 最佳差 + 3 秒）——确保不是一堆撞车
//   4) 歌手严格一致（规范化后相等）
//   5) 若本地有专辑名/年份，候选需与之不冲突
// 任一条件不满足 → 保留原歌名，绝不猜。

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// 严格阈值：1.5 秒内且相对误差 ≤1% 才算同一首
const (
	durStrictAbs   = 1.5
	durStrictRatio = 0.01
	durSecondGap   = 3.0 // 第二候选必须比最佳差 3 秒以上
)

// itunesArtistTracks 按歌手查曲目（最多 200 首）
func itunesArtistTracks(artist string, limit int) ([]itunesTrack, error) {
	artist = strings.TrimSpace(artist)
	if artist == "" {
		return nil, fmt.Errorf("缺少歌手名")
	}
	if limit <= 0 || limit > 200 {
		limit = 200
	}
	v := url.Values{}
	v.Set("term", artist)
	v.Set("media", "music")
	v.Set("entity", "song")
	v.Set("limit", strconv.Itoa(limit))
	req, err := http.NewRequest("GET", "https://itunes.apple.com/search?"+v.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", mediaUserAgent)
	resp, err := mediaHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("iTunes HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	var out itunesResp
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return out.Results, nil
}

// durationClose 宽松比较（用于判断在线结果是否"明显不符"）
func durationClose(a, b float64) bool {
	if a <= 0 || b <= 0 {
		return false
	}
	diff := math.Abs(a - b)
	tol := 3.0
	if pct := math.Max(a, b) * 0.05; pct > tol {
		tol = pct
	}
	return diff <= tol
}

// durationStrictClose 严格比较：≤1.5 秒且 ≤1%
func durationStrictClose(a, b float64) bool {
	if a <= 0 || b <= 0 {
		return false
	}
	diff := math.Abs(a - b)
	if diff > durStrictAbs {
		return false
	}
	if diff/math.Max(a, b) > durStrictRatio {
		return false
	}
	return true
}

// strictArtistMatch 歌手严格一致（规范化后相等，或别名互含）
func strictArtistMatch(a, b string) bool {
	na, nb := lyricNormalize(a), lyricNormalize(b)
	if na == "" || nb == "" {
		return false
	}
	return na == nb
}

// findTrackByDurationStrict 严格反查：只有唯一且高度吻合的曲目才返回。
func findTrackByDurationStrict(artist string, localDur float64, localAlbum string, localYear int) *itunesTrack {
	if localDur <= 0 || strings.TrimSpace(artist) == "" {
		return nil
	}
	tracks, err := itunesArtistTracks(artist, 200)
	if err != nil || len(tracks) == 0 {
		return nil
	}
	type hit struct {
		idx  int
		diff float64
	}
	var hits []hit
	for i := range tracks {
		t := tracks[i]
		if !strictArtistMatch(artist, t.ArtistName) {
			continue
		}
		d := float64(t.TrackTimeMillis) / 1000.0
		if !durationStrictClose(localDur, d) {
			continue
		}
		// 专辑名冲突：本地有专辑名且候选专辑名明显不同 → 排除
		if strings.TrimSpace(localAlbum) != "" && strings.TrimSpace(t.CollectionName) != "" &&
			lyricSimilarity(localAlbum, t.CollectionName) < 0.3 {
			continue
		}
		// 年份冲突：差 3 年以上排除
		y := parseYear(t.ReleaseDate)
		if localYear > 0 && y > 0 && math.Abs(float64(y-localYear)) > 3 {
			continue
		}
		hits = append(hits, hit{i, math.Abs(localDur - d)})
	}
	if len(hits) == 0 {
		return nil
	}
	// 按时长差排序
	for i := 0; i < len(hits); i++ {
		for j := i + 1; j < len(hits); j++ {
			if hits[j].diff < hits[i].diff {
				hits[i], hits[j] = hits[j], hits[i]
			}
		}
	}
	// 唯一性：第二候选必须明显更远（或无第二候选）
	if len(hits) > 1 && hits[1].diff <= hits[0].diff+durSecondGap {
		return nil // 多首时长相近，无法确定，不改
	}
	return &tracks[hits[0].idx]
}

// durationCorrectMetaStrict 严格纠正：只有完全确定时才改歌名，返回是否修改。
func durationCorrectMetaStrict(m *MediaMeta, localDur float64, localAlbum string, localYear int) bool {
	if m == nil || m.Artist == "" || localDur <= 0 {
		return false
	}
	t := findTrackByDurationStrict(m.Artist, localDur, localAlbum, localYear)
	if t == nil {
		return false // 不确定 → 绝不改
	}
	title := strings.TrimSpace(t.TrackName)
	if title == "" {
		return false
	}
	m.Title = title
	if m.Album == "" {
		m.Album = strings.TrimSpace(t.CollectionName)
	}
	if m.Year <= 0 {
		m.Year = parseYear(t.ReleaseDate)
	}
	m.Duration = float64(t.TrackTimeMillis) / 1000.0
	return true
}
