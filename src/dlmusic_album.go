package main

// 全量下载（专辑模式，v1.3.138）：
//   - 设置里勾选「全量下载」后，歌曲搜索框改为按歌手名搜索；
//   - 结果展示该歌手的专辑列表（网易云歌手搜索 → 歌手专辑列表）；
//   - 点「下载整张专辑」由后台逐首找最佳来源并加入音乐下载队列：
//     多源兜底 = 煎饼搜聚合（QQ/酷我/网易/酷狗，含 320k 高码率）+ 酷我直链
//     + 网易云（免费直链与搜索免费版本）+ 咪咕（免费 PQ）+ BT 磁力；
//     每首先探测可达性与首字节速度，按实测码率选最高、同码率选最快；
//     某个源拿不到就自动换下一个源 / 下一组关键词，尽量保证整张专辑能下全。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DlMusicArtist 歌手（歌手搜索/专辑搜索用）
type DlMusicArtist struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	AlbumSize int    `json:"albumSize,omitempty"`
	Pic       string `json:"pic,omitempty"`
}

// DlMusicAlbum 专辑（全量下载搜索结果）
type DlMusicAlbum struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Artist      string `json:"artist,omitempty"`
	Size        int    `json:"size,omitempty"`        // 曲目数
	PublishTime int64  `json:"publishTime,omitempty"` // 毫秒时间戳
	Pic         string `json:"pic,omitempty"`
}

// DlAlbumSong 专辑内一首歌
type DlAlbumSong struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Artist string `json:"artist,omitempty"`
	DurMS  int    `json:"durMs,omitempty"`
	Fee    int    `json:"fee,omitempty"`
	CanDL  bool   `json:"canDL"`
}

// dlMusNeteaseJSON 请求网易云网页接口并读 JSON（限 4MB）
func dlMusNeteaseJSON(ctx context.Context, api string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", api, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", dlDefaultUA)
	req.Header.Set("Referer", "https://music.163.com/")
	resp, err := dlHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	return b, nil
}

// dlMusSearchArtists 歌手搜索（type=100）
func dlMusSearchArtists(ctx context.Context, q string) ([]DlMusicArtist, error) {
	api := "https://music.163.com/api/search/get/web?csrf_token=&s=" + url.QueryEscape(q) +
		"&type=100&offset=0&total=true&limit=8"
	b, err := dlMusNeteaseJSON(ctx, api)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Result struct {
			Artists []struct {
				ID        int64  `json:"id"`
				Name      string `json:"name"`
				AlbumSize int    `json:"albumSize"`
				PicURL    string `json:"picUrl"`
			} `json:"artists"`
		} `json:"result"`
	}
	if json.Unmarshal(b, &doc) != nil {
		return nil, fmt.Errorf("响应解析失败")
	}
	out := make([]DlMusicArtist, 0, len(doc.Result.Artists))
	for _, a := range doc.Result.Artists {
		if a.ID <= 0 || strings.TrimSpace(a.Name) == "" {
			continue
		}
		out = append(out, DlMusicArtist{ID: a.ID, Name: a.Name, AlbumSize: a.AlbumSize, Pic: a.PicURL})
	}
	return out, nil
}

// dlMusPickArtist 从候选里选最匹配的歌手（按名称相似度，过低的判无匹配）
func dlMusPickArtist(list []DlMusicArtist, q string) (DlMusicArtist, bool) {
	best := -1
	bestScore := 0.0
	for i, a := range list {
		s := similarity(q, a.Name)
		if s > bestScore {
			bestScore = s
			best = i
		}
	}
	if best < 0 || bestScore < 0.5 {
		return DlMusicArtist{}, false
	}
	return list[best], true
}

// dlMusArtistAlbums 歌手专辑列表（每页 30 张）
func dlMusArtistAlbums(ctx context.Context, artistID int64, page int) ([]DlMusicAlbum, error) {
	if page < 1 {
		page = 1
	}
	offset := (page - 1) * 30
	api := fmt.Sprintf("https://music.163.com/api/artist/albums/%d?offset=%d&limit=30", artistID, offset)
	b, err := dlMusNeteaseJSON(ctx, api)
	if err != nil {
		return nil, err
	}
	var doc struct {
		HotAlbums []struct {
			ID          int64  `json:"id"`
			Name        string `json:"name"`
			PicURL      string `json:"picUrl"`
			PublishTime int64  `json:"publishTime"`
			Size        int    `json:"size"`
		} `json:"hotAlbums"`
	}
	if json.Unmarshal(b, &doc) != nil {
		return nil, fmt.Errorf("响应解析失败")
	}
	out := make([]DlMusicAlbum, 0, len(doc.HotAlbums))
	for _, a := range doc.HotAlbums {
		if a.ID <= 0 || strings.TrimSpace(a.Name) == "" {
			continue
		}
		out = append(out, DlMusicAlbum{
			ID: a.ID, Name: a.Name, Size: a.Size,
			PublishTime: a.PublishTime, Pic: a.PicURL,
		})
	}
	return out, nil
}

// dlMusAlbumSearch 全量下载模式的搜索：歌手名 → 该歌手的专辑列表
func dlMusAlbumSearch(ctx context.Context, q string, page int) (map[string]any, error) {
	if page < 1 {
		page = 1
	}
	artists, err := dlMusSearchArtists(ctx, q)
	if err != nil {
		return nil, err
	}
	artist, found := dlMusPickArtist(artists, q)
	if !found {
		return map[string]any{
			"mode": "album", "q": q, "page": page,
			"albums": []DlMusicAlbum{}, "count": 0,
			"msg": "没有找到该歌手，请检查歌手名",
		}, nil
	}
	albums, err := dlMusArtistAlbums(ctx, artist.ID, page)
	if err != nil {
		return nil, err
	}
	for i := range albums {
		if albums[i].Artist == "" {
			albums[i].Artist = artist.Name
		}
	}
	total := artist.AlbumSize
	if total <= 0 {
		total = len(albums)
	}
	return map[string]any{
		"mode": "album", "q": q, "page": page,
		"artist": artist, "albums": albums,
		"count": total,
	}, nil
}

// dlMusAlbumDetail 专辑详情（含全部曲目）
func dlMusAlbumDetail(ctx context.Context, albumID int64) (name, artist, pic string, songs []DlAlbumSong, err error) {
	api := fmt.Sprintf("https://music.163.com/api/v1/album/%d", albumID)
	b, err := dlMusNeteaseJSON(ctx, api)
	if err != nil {
		return "", "", "", nil, err
	}
	var doc struct {
		Album struct {
			Name    string `json:"name"`
			PicURL  string `json:"picUrl"`
			Artists []struct {
				Name string `json:"name"`
			} `json:"artists"`
		} `json:"album"`
		Songs []struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
			Fee  int    `json:"fee"`
			DT   int    `json:"dt"`
			Ar   []struct {
				Name string `json:"name"`
			} `json:"ar"`
		} `json:"songs"`
	}
	if json.Unmarshal(b, &doc) != nil {
		return "", "", "", nil, fmt.Errorf("响应解析失败")
	}
	name, pic = doc.Album.Name, doc.Album.PicURL
	var ars []string
	for _, a := range doc.Album.Artists {
		if n := strings.TrimSpace(a.Name); n != "" {
			ars = append(ars, n)
		}
	}
	artist = strings.Join(ars, "、")
	for _, s := range doc.Songs {
		if s.ID <= 0 || strings.TrimSpace(s.Name) == "" {
			continue
		}
		var sn []string
		for _, a := range s.Ar {
			if n := strings.TrimSpace(a.Name); n != "" {
				sn = append(sn, n)
			}
		}
		sa := strings.Join(sn, "、")
		if sa == "" {
			sa = artist
		}
		can, _ := dlMusFeeText(s.Fee)
		songs = append(songs, DlAlbumSong{
			ID: s.ID, Name: s.Name, Artist: sa, DurMS: s.DT, Fee: s.Fee, CanDL: can,
		})
	}
	if len(songs) == 0 {
		return name, artist, pic, nil, fmt.Errorf("专辑没有可下载曲目")
	}
	return name, artist, pic, songs, nil
}

// dlKwBestMP3Bitrate 从酷我 MINFO 解析最高 mp3 码率（kbps）；无则 0。
// MINFO 形如：level:p,bitrate:320,format:mp3,size:10.3Mb;level:s,bitrate:48,format:aac,...
func dlKwBestMP3Bitrate(minfo string) int {
	best := 0
	for _, seg := range strings.Split(minfo, ";") {
		br := 0
		format := ""
		for _, kv := range strings.Split(seg, ",") {
			i := strings.IndexByte(kv, ':')
			if i <= 0 {
				continue
			}
			k := strings.ToLower(strings.TrimSpace(kv[:i]))
			v := strings.TrimSpace(kv[i+1:])
			switch k {
			case "bitrate":
				br, _ = strconv.Atoi(v)
			case "format":
				format = strings.ToLower(v)
			}
		}
		if br > best && (format == "mp3" || format == "") {
			best = br
		}
	}
	return best
}

// dlMusProbeTimeout 速度探测单源超时
const dlMusProbeTimeout = 4 * time.Second

// dlMusProbeURL 探测直链响应速度（GET Range 前 2KB，校验拿到的是音频字节）。
// 返回首字节耗时、音频总大小（取 Content-Range 总长或 Content-Length，未知 0）、是否可用。
func dlMusProbeURL(ctx context.Context, link, source string) (time.Duration, int64, bool) {
	cctx, cancel := context.WithTimeout(ctx, dlMusProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, "GET", link, nil)
	if err != nil {
		return 0, 0, false
	}
	req.Header.Set("User-Agent", dlDefaultUA)
	if source == "kuwo" {
		req.Header.Set("Referer", "https://kuwo.cn/")
	} else if strings.Contains(link, "migu.cn") {
		req.Header.Set("Referer", "https://music.migu.cn/")
	} else if ref := dlMusDirectReferer(link); ref != "" {
		req.Header.Set("Referer", ref)
	}
	if source == "netease" {
		req.Header.Set("Referer", "https://music.163.com/")
	}
	req.Header.Set("Range", "bytes=0-2047")
	t0 := time.Now()
	resp, err := dlHTTP.Do(req)
	if err != nil {
		return 0, 0, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 && resp.StatusCode != 206 {
		return 0, 0, false
	}
	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/html") {
		return 0, 0, false
	}
	var total int64
	if cr := resp.Header.Get("Content-Range"); cr != "" {
		if i := strings.LastIndexByte(cr, '/'); i >= 0 && i+1 < len(cr) {
			total, _ = strconv.ParseInt(strings.TrimSpace(cr[i+1:]), 10, 64)
		}
	}
	if total <= 0 && resp.StatusCode == 200 {
		total = resp.ContentLength
	}
	buf := make([]byte, 4)
	n, _ := io.ReadFull(resp.Body, buf)
	if n < 4 {
		return 0, 0, false
	}
	// mp3 起始：ID3 头或帧同步字
	isMP3 := (buf[0] == 'I' && buf[1] == 'D' && buf[2] == '3') || buf[0] == 0xFF || buf[0] == 0xFE
	if !isMP3 {
		return 0, 0, false
	}
	return time.Since(t0), total, true
}

// dlAlbumPick 一首歌选定的下载来源
type dlAlbumPick struct {
	req     dlMusReq
	source  string // 展示用：jbsou/kuwo/netease/migu
	quality int    // 实测或估算 kbps
	latency time.Duration
}

// dlAlbumCand 候选源
type dlAlbumCand struct {
	source  string // jbsou / kuwo / netease / migu
	quality int    // 预估码率（探测后用文件大小/时长修正）
	sim     float64
	url     string // jbsou/migu 的完整直链
	kw      DlKwItem
	songID  int64
}

var dlAlbumBracketRe = regexp.MustCompile(`[（(\[【][^）)\]】]*[）)\]】]`)

// dlAlbumBaseTitle 去括号/版本后缀的基名，用于兜底搜索（如「稻香 (Remix摇滚版)」→「稻香」）
func dlAlbumBaseTitle(name string) string {
	b := strings.TrimSpace(dlAlbumBracketRe.ReplaceAllString(name, ""))
	if b == "" {
		return strings.TrimSpace(name)
	}
	return b
}

// dlAlbumQueries 构造搜索关键词序列：全名+歌手 → 全名 → 基名+歌手 → 基名
func dlAlbumQueries(name, artist string) []string {
	name = strings.TrimSpace(name)
	base := dlAlbumBaseTitle(name)
	artist = strings.TrimSpace(artist)
	var qs []string
	seen := map[string]bool{}
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || seen[strings.ToLower(s)] {
			return
		}
		seen[strings.ToLower(s)] = true
		qs = append(qs, s)
	}
	add(name + " " + artist)
	add(name)
	if !strings.EqualFold(base, name) {
		add(base + " " + artist)
		add(base)
	}
	return qs
}

// dlAlbumNameSim 候选歌名与目标歌名/基名的相似度
func dlAlbumNameSim(cand, name, base string) float64 {
	s := similarity(cand, name)
	if !strings.EqualFold(base, name) {
		if s2 := similarity(cand, base); s2 > s {
			s = s2
		}
	}
	return s
}

// dlAlbumArtistOK 歌手匹配（空歌手放行；宽松阈值，允许"周杰伦、五月天"这类合唱）
func dlAlbumArtistOK(candArtist, artist string) bool {
	candArtist, artist = strings.TrimSpace(candArtist), strings.TrimSpace(artist)
	if candArtist == "" || artist == "" {
		return true
	}
	return similarity(candArtist, artist) >= 0.3
}

// dlAlbumQualityFromURL 从直链路径猜码率（M800=320k / M500=128k / 128K 等）
func dlAlbumQualityFromURL(u string) int {
	low := strings.ToUpper(u)
	switch {
	case strings.Contains(low, "M800"), strings.Contains(low, "320K"), strings.Contains(low, "-320/"):
		return 320
	case strings.Contains(low, "M500"), strings.Contains(low, "128K"):
		return 128
	}
	return 128
}

// dlAlbumEstQuality 按文件大小 + 时长估算实际码率（kbps）；无法估算返回 0
func dlAlbumEstQuality(totalBytes int64, durMS int) int {
	if totalBytes <= 0 || durMS <= 0 {
		return 0
	}
	kb := int(float64(totalBytes) * 8 / float64(durMS))
	if kb < 48 || kb > 1411 {
		return 0
	}
	return kb
}

// dlAlbumCandsFromKuwo 酷我自有源（多关键词）：按 MINFO 取最高 mp3 码率
func dlAlbumCandsFromKuwo(ctx context.Context, queries []string, s DlAlbumSong, base, artist string) []dlAlbumCand {
	var out []dlAlbumCand
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, q := range queries {
		q := q
		wg.Add(1)
		go func() {
			defer func() { _ = recover(); wg.Done() }()
			list, err := dlKwSearch(ctx, q, 1)
			if err != nil {
				return
			}
			n := 0
			for _, k := range list {
				ns := dlAlbumNameSim(k.Name, s.Name, base)
				if ns < 0.6 || !dlAlbumArtistOK(k.Artist, artist) {
					continue
				}
				bit := dlKwBestMP3Bitrate(k.Format)
				if bit <= 0 {
					bit = 128
				}
				mu.Lock()
				out = append(out, dlAlbumCand{source: "kuwo", quality: bit, sim: ns, kw: k})
				mu.Unlock()
				n++
				if n >= 3 {
					break
				}
			}
		}()
	}
	wg.Wait()
	return out
}

// dlAlbumCandsFromJbsou 煎饼搜聚合源：qq/kuwo 优先（多 320k），没有再试 netease/kugou
func dlAlbumCandsFromJbsou(ctx context.Context, s DlAlbumSong, base, artist string) []dlAlbumCand {
	q := strings.TrimSpace(s.Name + " " + artist)
	cands := dlAlbumCandsJbsouTypes(ctx, []string{"qq", "kuwo"}, q, s, base, artist)
	if len(cands) == 0 && !strings.EqualFold(base, s.Name) {
		cands = dlAlbumCandsJbsouTypes(ctx, []string{"qq", "kuwo"}, strings.TrimSpace(base+" "+artist), s, base, artist)
	}
	if len(cands) == 0 {
		cands = dlAlbumCandsJbsouTypes(ctx, []string{"netease", "kugou"}, q, s, base, artist)
	}
	return cands
}

func dlAlbumCandsJbsouTypes(ctx context.Context, types []string, q string, s DlAlbumSong, base, artist string) []dlAlbumCand {
	var out []dlAlbumCand
	for _, typ := range types {
		list, err := dlJbsouSearch(ctx, typ, q)
		if err != nil {
			continue
		}
		taken := 0
		for _, it := range list {
			ns := dlAlbumNameSim(it.Name, s.Name, base)
			if ns < 0.7 || !dlAlbumArtistOK(it.Artist, artist) || strings.TrimSpace(it.URL) == "" {
				continue
			}
			link, err := dlJbsouResolve(ctx, it.URL)
			if err != nil {
				continue
			}
			out = append(out, dlAlbumCand{
				source: "jbsou", quality: dlAlbumQualityFromURL(link), sim: ns, url: link,
			})
			taken++
			if taken >= 2 {
				break
			}
		}
	}
	return out
}

// dlAlbumCandsFromNetease 网易云免费直链（专辑曲目本身 + 搜索同名的免费版本/翻唱）
func dlAlbumCandsFromNetease(ctx context.Context, s DlAlbumSong, base, artist string) []dlAlbumCand {
	var out []dlAlbumCand
	if s.CanDL {
		out = append(out, dlAlbumCand{source: "netease", quality: 128, sim: 1, songID: s.ID})
	}
	list, _, err := dlMusSearch(ctx, strings.TrimSpace(s.Name+" "+artist), 1)
	if err != nil {
		return out
	}
	taken := 0
	for _, it := range list {
		if !it.CanDL || it.ID <= 0 || it.ID == s.ID {
			continue
		}
		ns := dlAlbumNameSim(it.Name, s.Name, base)
		if ns < 0.72 || !dlAlbumArtistOK(it.Artist, artist) {
			continue
		}
		out = append(out, dlAlbumCand{source: "netease", quality: 128, sim: ns, songID: it.ID})
		taken++
		if taken >= 2 {
			break
		}
	}
	return out
}

// dlAlbumCandsFromMigu 咪咕免费源（PQ 128k）
func dlAlbumCandsFromMigu(ctx context.Context, s DlAlbumSong, base, artist string) []dlAlbumCand {
	var out []dlAlbumCand
	queries := []string{strings.TrimSpace(s.Name + " " + artist)}
	if !strings.EqualFold(base, s.Name) {
		queries = append(queries, strings.TrimSpace(base+" "+artist))
	}
	for _, q := range queries {
		list, err := dlMigSearch(ctx, q)
		if err != nil {
			continue
		}
		taken := 0
		for _, it := range list {
			ns := dlAlbumNameSim(it.Name, s.Name, base)
			if ns < 0.72 || !dlAlbumArtistOK(it.Artist, artist) {
				continue
			}
			link, err := dlMigListenURL(ctx, it)
			if err != nil {
				continue
			}
			out = append(out, dlAlbumCand{source: "migu", quality: 128, sim: ns, url: link})
			taken++
			if taken >= 1 {
				break
			}
		}
		if len(out) > 0 {
			break
		}
	}
	return out
}

// dlMusPickAlbumTrack 为一首专辑曲目选最佳来源：
// 并发收集多源候选 → 探测可达性与速度 → 实测码率最高优先，同码率取最快。
func dlMusPickAlbumTrack(ctx context.Context, s DlAlbumSong, albumArtist string) (dlAlbumPick, bool) {
	artist := strings.TrimSpace(s.Artist)
	if artist == "" {
		artist = strings.TrimSpace(albumArtist)
	}
	base := dlAlbumBaseTitle(s.Name)
	queries := dlAlbumQueries(s.Name, artist)

	var mu sync.Mutex
	var all []dlAlbumCand
	addAll := func(list []dlAlbumCand) {
		if len(list) == 0 {
			return
		}
		mu.Lock()
		all = append(all, list...)
		mu.Unlock()
	}
	var wg sync.WaitGroup
	run := func(f func() []dlAlbumCand) {
		wg.Add(1)
		go func() {
			defer func() { _ = recover(); wg.Done() }()
			addAll(f())
		}()
	}
	run(func() []dlAlbumCand { return dlAlbumCandsFromKuwo(ctx, queries, s, base, artist) })
	run(func() []dlAlbumCand { return dlAlbumCandsFromJbsou(ctx, s, base, artist) })
	run(func() []dlAlbumCand { return dlAlbumCandsFromNetease(ctx, s, base, artist) })
	run(func() []dlAlbumCand { return dlAlbumCandsFromMigu(ctx, s, base, artist) })
	// v1.3.143 新增免费源（均实测能取到真实音频字节，非占位片段）：
	//   mitu    —— 聚合酷我曲库 320k，中文覆盖好（实测 3/3 命中）
	//   audius / jamendo —— 英文/电子/独立音乐补源
	run(func() []dlAlbumCand { return dlAlbumCandsFromMitu(ctx, s, base, artist) })
	run(func() []dlAlbumCand { return dlAlbumCandsFromAudius(ctx, s, base, artist) })
	run(func() []dlAlbumCand { return dlAlbumCandsFromJamendo(ctx, s, base, artist) })
	wg.Wait()
	if len(all) == 0 {
		return dlAlbumPick{}, false
	}

	// 去重：同源同标识只留一条（取相似度高/码率高者）
	seen := map[string]bool{}
	uniq := make([]dlAlbumCand, 0, len(all))
	for _, c := range all {
		var key string
		switch c.source {
		case "kuwo":
			key = "kuwo:" + c.kw.Rid
		case "netease":
			key = "netease:" + strconv.FormatInt(c.songID, 10)
		default:
			key = c.source + ":" + c.url
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		uniq = append(uniq, c)
	}
	sort.SliceStable(uniq, func(i, j int) bool {
		if uniq[i].quality != uniq[j].quality {
			return uniq[i].quality > uniq[j].quality
		}
		return uniq[i].sim > uniq[j].sim
	})
	const maxProbe = 12
	if len(uniq) > maxProbe {
		uniq = uniq[:maxProbe]
	}

	// 并发探测每个候选的可达性与速度
	type probeRes struct {
		d       time.Duration
		total   int64
		ok      bool
		quality int
	}
	results := make([]probeRes, len(uniq))
	var pwg sync.WaitGroup
	for i := range uniq {
		pwg.Add(1)
		go func(i int) {
			defer func() { _ = recover(); pwg.Done() }()
			c := uniq[i]
			var link, probeSource string
			switch c.source {
			case "kuwo":
				l, err := dlKwResolveLink(ctx, c.kw.Rid)
				if err != nil {
					return
				}
				link, probeSource = l, "kuwo"
			case "netease":
				link = "https://music.163.com/song/media/outer/url?id=" + strconv.FormatInt(c.songID, 10) + ".mp3"
				probeSource = "netease"
			default:
				link, probeSource = c.url, c.source
			}
			d, total, ok := dlMusProbeURL(ctx, link, probeSource)
			if !ok {
				return
			}
			// 实测码率必须像正常音频，否则是占位/试听片段（酷我对付费曲返回固定假文件）
			good, q := dlAlbumAudioOK(total, s.DurMS)
			if !good {
				return
			}
			results[i] = probeRes{d: d, total: total, ok: true, quality: q}
		}(i)
	}
	pwg.Wait()

	bestIdx := -1
	for i := range uniq {
		if !results[i].ok {
			continue
		}
		if bestIdx < 0 ||
			results[i].quality > results[bestIdx].quality ||
			(results[i].quality == results[bestIdx].quality && results[i].d < results[bestIdx].d) {
			bestIdx = i
		}
	}
	if bestIdx < 0 {
		return dlAlbumPick{}, false
	}
	c := uniq[bestIdx]
	var req dlMusReq
	switch c.source {
	case "kuwo":
		req = dlMusReq{Source: "kuwo", Kw: c.kw, Name: s.Name, Artist: artist}
	case "netease":
		req = dlMusReq{Source: "netease", SongID: c.songID, Name: s.Name, Artist: artist}
	default:
		req = dlMusReq{Source: "direct", URL: c.url, Kw: DlKwItem{Name: s.Name, Artist: artist}, Name: s.Name, Artist: artist}
	}
	return dlAlbumPick{req: req, source: c.source, quality: results[bestIdx].quality, latency: results[bestIdx].d}, true
}

// dlAlbumBTFallback 直链源全部失败时用 BT 磁力兜底（TPB 音频 / Nyaa）。
//
// 重要（v1.3.141）：BT 种子常是整张专辑/合集，下下来会往音乐目录灌进几十上百个
// 文件（实测一个 35 首原声带的兜底任务落盘 283 个文件，含 0 字节残留），
// 严重污染用户的音乐库。因此专辑整盘下载**不再自动转 BT**，
// 找不到可用直链就如实记为「未找到来源」，让用户在列表里自己决定。
// 返回值恒为 false（保留函数便于单测与将来按需恢复）。
func dlAlbumBTFallback(ctx context.Context, cfg DlConfig, s DlAlbumSong, artist string) bool {
	return false
}

// dlAlbumWorkers 专辑批量建任务的并发数（搜索+探测）
const dlAlbumWorkers = 4

// dlMusAlbumDownload 为整张专辑逐首选源并创建下载任务（后台队列执行）。
//
// v1.3.141：先走「专辑维度」主路径——按专辑名在酷我找到同一张专辑，取其权威曲目表
// （rid + 时长），逐首取直链。这样专辑同名曲、冷门曲、带符号曲名都能拿到，
// 不再受「按歌名搜索搜不到」影响；专辑维度对不上的曲目再回退到多源逐首搜索。
func dlMusAlbumDownload(ctx context.Context, cfg DlConfig, albumID int64, albumName, artist string) (map[string]any, error) {
	detailName, detailArtist, _, songs, err := dlMusAlbumDetail(ctx, albumID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(albumName) == "" {
		albumName = detailName
	}
	if strings.TrimSpace(artist) == "" {
		artist = detailArtist
	}
	const maxTracks = 200
	if len(songs) > maxTracks {
		songs = songs[:maxTracks]
	}
	// 主路径：专辑维度取源（对齐到 songs 下标，缺失为 Rid==""）
	albumTracks := dlAlbumKwTracks(ctx, albumName, artist, songs)
	albumHits := 0
	for _, t := range albumTracks {
		if t.Rid != "" {
			albumHits++
		}
	}

	var mu sync.Mutex
	added, dup, skipped, failed, btAdded, albumAdded := 0, 0, 0, 0, 0, 0
	var errs []string
	jobs := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < dlAlbumWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				s := songs[i]
				pick, ok := dlAlbumTrackPick(ctx, s, artist, albumTracks, i, albumName)
				if !ok {
					// 直链源都不可用 → 自动找 BT 磁力兜底
					if dlAlbumBTFallback(ctx, cfg, s, artist) {
						mu.Lock()
						btAdded++
						mu.Unlock()
					} else {
						mu.Lock()
						skipped++
						if len(errs) < 8 {
							errs = append(errs, s.Name+"：未找到可用来源")
						}
						mu.Unlock()
					}
					continue
				}
				_, isDup, serr := dlMusStartDedup(cfg, pick.req)
				mu.Lock()
				switch {
				case serr != nil:
					failed++
					if len(errs) < 8 {
						errs = append(errs, s.Name+"："+serr.Error())
					}
				case isDup:
					dup++
				default:
					added++
					if pick.source == "kuwo-album" {
						albumAdded++
					}
				}
				mu.Unlock()
			}
		}()
	}
	for i := range songs {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	msg := fmt.Sprintf("专辑《%s》共 %d 首：新建 %d 首，已存在 %d 首", albumName, len(songs), added, dup)
	if albumHits > 0 {
		msg += fmt.Sprintf("（其中 %d 首按专辑曲目直取）", albumHits)
	}
	if btAdded > 0 {
		msg += fmt.Sprintf("，%d 首转 BT 磁力下载", btAdded)
	}
	if skipped > 0 {
		msg += fmt.Sprintf("，%d 首未找到可用来源已跳过", skipped)
	}
	if failed > 0 {
		msg += fmt.Sprintf("，%d 首加入失败", failed)
	}
	res := map[string]any{
		"album": map[string]any{"id": albumID, "name": albumName, "artist": artist},
		"total": len(songs), "added": added, "dup": dup, "bt": btAdded,
		"skipped": skipped, "failed": failed, "msg": msg,
		"albumTracks": albumHits, "albumAdded": albumAdded,
	}
	if len(errs) > 0 {
		res["errors"] = errs
	}
	return res, nil
}

// dlAlbumTrackPick 为一首专辑曲目选源。
// 顺序（v1.3.141）：
//  1. 专辑维度已对齐到酷我曲目 → 先用该曲目的**歌名+时长**去煎饼搜聚合源取真实直链
//     （QQ/酷我/酷狗 CDN，实测 320k 真文件），避免酷我对付费专辑返回占位假文件；
//  2. 酷我 antiserver 直链（仅在实测码率合理时才用）；
//  3. 多源逐首搜索兜底。
func dlAlbumTrackPick(ctx context.Context, s DlAlbumSong, artist string, albumTracks []dlKwAlbumTrack, i int, albumName string) (dlAlbumPick, bool) {
	ar := strings.TrimSpace(s.Artist)
	if ar == "" {
		ar = strings.TrimSpace(artist)
	}
	base := dlAlbumBaseTitle(s.Name)
	// 专辑维度对齐到了曲目：先按该曲目（歌名/时长更权威）走聚合源
	if i < len(albumTracks) && albumTracks[i].Rid != "" {
		aligned := s
		if n := strings.TrimSpace(albumTracks[i].Name); n != "" {
			aligned.Name = n
		}
		if d := albumTracks[i].DurMS; d > 0 {
			aligned.DurMS = d
		}
		aal := strings.TrimSpace(albumTracks[i].Artist)
		if aal == "" {
			aal = ar
		}
		if ok, link, q, _ := dlAlbumJbsouProbeAlbum(ctx, aligned, dlAlbumBaseTitle(aligned.Name), aal, albumName); ok {
			return dlAlbumPick{
				req: dlMusReq{
					Source: "direct", URL: link,
					Kw:   DlKwItem{Rid: albumTracks[i].Rid, Name: s.Name, Artist: aal},
					Name: s.Name, Artist: aal,
				},
				source: "album-jbsou", quality: q,
			}, true
		}
		// 聚合源没有 → 该曲目的酷我直链（码率校验拦占位文件）
		if ok, link, q := dlAlbumKwProbe(ctx, albumTracks[i], s.DurMS); ok {
			return dlAlbumPick{
				req: dlMusReq{
					Source: "direct", URL: link,
					Kw:   DlKwItem{Rid: albumTracks[i].Rid, Name: s.Name, Artist: aal},
					Name: s.Name, Artist: aal,
				},
				source: "kuwo-album", quality: q,
			}, true
		}
	}
	// 聚合源（不依赖酷我曲目表，带专辑名提高同名曲命中率）
	if ok, link, q, _ := dlAlbumJbsouProbeAlbum(ctx, s, base, ar, albumName); ok {
		return dlAlbumPick{
			req: dlMusReq{
				Source: "direct", URL: link,
				Kw:   DlKwItem{Name: s.Name, Artist: ar},
				Name: s.Name, Artist: ar,
			},
			source: "album-jbsou", quality: q,
		}, true
	}
	return dlMusPickAlbumTrack(ctx, s, artist)
}
