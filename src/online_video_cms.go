package main

// 在线视频（v1.3.146）：苹果 CMS 资源站采集与影片模型
//
// 借鉴开源项目 yujian0815/fnmedia-ext 的「可逆接管 + 在线条目注入」思路，
// 用纯 Go 实现核心链路：搜索资源站 → 注入飞牛影视搜索结果（在线在前/本地在后）
// → 详情 / 季 / 集 / 播放入口 → HLS/直链代理。
//
// 资源站采用通用苹果 CMS V10 JSON 采集接口：
//   GET {api}?ac=videolist&wd=<关键词>&pg=1     搜索（多数站列表已带播放地址）
//   GET {api}?ac=detail&ids=<vod_id>            详情（列表未带播放地址时补齐）
// 返回 {"code":1,"list":[{"vod_id":..,"vod_name":..,"vod_play_from":"..","vod_play_url":".."}]}
// vod_play_from 多线路以 $$$ 分隔；vod_play_url 同样按 $$$ 分组，组内每集以 # 分隔、
// 形如「第1集$https://xxx/index.m3u8」。

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ovLine 一条播放线路（资源站的一个播放组）
type ovLine struct {
	Name     string `json:"name"`
	Episodes []ovEp `json:"episodes"`
}

// ovEp 一集（电影则只有一集）
type ovEp struct {
	Title string `json:"title"`
	URL   string `json:"url"`
}

// ovTitle 一部在线影片（缓存于内存与 state 文件）
type ovTitle struct {
	SourceID   string    `json:"sourceId"`
	SourceName string    `json:"sourceName"`
	SiteRoot   string    `json:"siteRoot,omitempty"` // 资源站根地址（播放页 Referer/解析用）
	VodID      string    `json:"vodId"`
	Name       string    `json:"name"`
	TypeName   string    `json:"typeName,omitempty"`
	Type       string    `json:"type"` // Movie / TV（飞牛影视条目类型）
	Year       string    `json:"year,omitempty"`
	Area       string    `json:"area,omitempty"`
	Remarks    string    `json:"remarks,omitempty"`
	Poster     string    `json:"poster,omitempty"`
	Score      float64   `json:"score,omitempty"`
	Actor      string    `json:"actor,omitempty"`
	Director   string    `json:"director,omitempty"`
	Overview   string    `json:"overview,omitempty"`
	Lines      []ovLine  `json:"lines,omitempty"`
	At         time.Time `json:"at,omitempty"`
}

// cmsVod 苹果 CMS 单条影片
type cmsVod struct {
	VodID       any    `json:"vod_id"`
	VodName     string `json:"vod_name"`
	TypeName    string `json:"type_name"`
	VodYear     string `json:"vod_year"`
	VodArea     string `json:"vod_area"`
	VodRemarks  string `json:"vod_remarks"`
	VodPic      string `json:"vod_pic"`
	VodScore    any    `json:"vod_score"`
	VodActor    string `json:"vod_actor"`
	VodDirector string `json:"vod_director"`
	VodContent  string `json:"vod_content"`
	VodPlayFrom string `json:"vod_play_from"`
	VodPlayURL  string `json:"vod_play_url"`
}

// cmsInt 兼容苹果 CMS 把数字字段返回成字符串/空串/null 的情况。
// 实测 360 / 电影天堂 / 百度 / 非凡 等站会返回 "page":"1"、"total":"78311"，
// 严格 int 反序列化会整包失败（以前表现为这些源「有时候加载不出来」）。
type cmsInt int

func (c *cmsInt) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	s = strings.Trim(s, `"`)
	if s == "" || strings.EqualFold(s, "null") {
		*c = 0
		return nil
	}
	if n, err := strconv.Atoi(s); err == nil {
		*c = cmsInt(n)
		return nil
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		*c = cmsInt(int(f))
		return nil
	}
	*c = 0
	return nil
}

// ovCmsClass 苹果 CMS 分类项（ac=list 返回的 class 数组）
type ovCmsClass struct {
	TypeID   cmsInt `json:"type_id"`
	TypePID  cmsInt `json:"type_pid"`
	TypeName string `json:"type_name"`
}

// cmsResp 苹果 CMS 列表响应
type cmsResp struct {
	Code      cmsInt       `json:"code"`
	Msg       string       `json:"msg"`
	Page      cmsInt       `json:"page"`
	PageCount cmsInt       `json:"pagecount"`
	Total     cmsInt       `json:"total"`
	List      []cmsVod     `json:"list"`
	Class     []ovCmsClass `json:"class"`
}

// ovJunkKeywords 搜索注入时过滤的噪音关键词（预告/解说/花絮等），可配置关闭
var ovJunkKeywords = []string{
	"预告", "花絮", "解说", "影评", "抢先", "枪版", "片段", "彩蛋", "特辑",
	"幕后", "混剪", "解析", "速看", "切片", "精选合集", "动态漫画", "漫剧",
}

// ovHTTP 在线视频专用 HTTP 客户端（资源站/分享页/播放列表/分片共用）
// TLS 不校验证书：部分资源站/媒体域证书链不完整（如红牛 hn.bfvvs.com），
// 开启校验会整源无法播放；这里仅抓公开资源，不发送任何凭据。
var ovHTTP = &http.Client{
	Timeout: 18 * time.Second,
	Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          32,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 12 * time.Second,
		ForceAttemptHTTP2:     false,
		TLSClientConfig:       &tls.Config{InsecureSkipVerify: true},
	},
}

// ovStreamHTTP 流媒体代理客户端：无整体超时（HLS 分片/大文件流式转发）
var ovStreamHTTP = &http.Client{Transport: &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	DialContext:           (&net.Dialer{Timeout: 8 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	TLSHandshakeTimeout:   12 * time.Second,
	ResponseHeaderTimeout: 20 * time.Second,
	MaxIdleConns:          32,
	IdleConnTimeout:       60 * time.Second,
	ForceAttemptHTTP2:     false,
	TLSClientConfig:       &tls.Config{InsecureSkipVerify: true},
}}

// ovUA 资源站请求 UA（部分站校验 UA）
const ovUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36"

// ---------- GUID 编解码（自描述，避免重启后丢失映射） ----------
//
// 影片:  ovt_<b64(sourceId|vodId)>
// 季:    ovs_<b64(sourceId|vodId|season)>
// 集:    ove_<b64(sourceId|vodId|lineIdx|epIdx)>
// 媒体:  ovm_<b64("e|sourceId|vodId|lineIdx|epIdx" 或 "t|sourceId|vodId")>
// 视频:  ovv_<同上>
// 前缀 ov* 不会与官方 guid 冲突；所有接口见到非 ov 前缀一律透传官方后端。

func ovB64(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
func ovUnb64(s string) (string, bool) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return "", false
	}
	return string(b), true
}

func ovTitleGUID(sourceID, vodID string) string {
	return "ovt_" + ovB64(sourceID+"|"+vodID)
}
func ovSeasonGUID(sourceID, vodID string, season int) string {
	return "ovs_" + ovB64(sourceID+"|"+vodID+"|"+strconv.Itoa(season))
}
func ovEpisodeGUID(sourceID, vodID string, line, ep int) string {
	return "ove_" + ovB64(sourceID+"|"+vodID+"|"+strconv.Itoa(line)+"|"+strconv.Itoa(ep))
}
func ovMediaGUID(kind, sourceID, vodID string, line, ep int) string {
	if kind == "e" {
		return "ovm_" + ovB64("e|"+sourceID+"|"+vodID+"|"+strconv.Itoa(line)+"|"+strconv.Itoa(ep))
	}
	return "ovm_" + ovB64("t|"+sourceID+"|"+vodID)
}
func ovVideoGUID(kind, sourceID, vodID string, line, ep int) string {
	if kind == "e" {
		return "ovv_" + ovB64("e|"+sourceID+"|"+vodID+"|"+strconv.Itoa(line)+"|"+strconv.Itoa(ep))
	}
	return "ovv_" + ovB64("t|"+sourceID+"|"+vodID)
}

// ovIsOnlineGUID 是否在线视频 guid（含季/集/媒体/视频）
func ovIsOnlineGUID(guid string) bool {
	for _, p := range []string{"ovt_", "ovs_", "ove_", "ovm_", "ovv_"} {
		if strings.HasPrefix(guid, p) {
			return true
		}
	}
	return false
}

// ovIsTitleGUID 是否影片级 guid
func ovIsTitleGUID(guid string) bool { return strings.HasPrefix(guid, "ovt_") }

// ovParseTitleGUID 解析 ovt_<b64(src|vod)>
func ovParseTitleGUID(guid string) (src, vod string, ok bool) {
	if !strings.HasPrefix(guid, "ovt_") {
		return "", "", false
	}
	raw, ok0 := ovUnb64(strings.TrimPrefix(guid, "ovt_"))
	if !ok0 {
		return "", "", false
	}
	parts := strings.SplitN(raw, "|", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// ovParseSeasonGUID 解析 ovs_<b64(src|vod|season)>
func ovParseSeasonGUID(guid string) (src, vod string, season int, ok bool) {
	if !strings.HasPrefix(guid, "ovs_") {
		return "", "", 0, false
	}
	raw, ok0 := ovUnb64(strings.TrimPrefix(guid, "ovs_"))
	if !ok0 {
		return "", "", 0, false
	}
	parts := strings.Split(raw, "|")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" {
		return "", "", 0, false
	}
	n, err := strconv.Atoi(parts[2])
	if err != nil {
		n = 1
	}
	return parts[0], parts[1], n, true
}

// ovParseEpisodeGUID 解析 ove_<b64(src|vod|line|ep)>
func ovParseEpisodeGUID(guid string) (src, vod string, line, ep int, ok bool) {
	if !strings.HasPrefix(guid, "ove_") {
		return "", "", 0, 0, false
	}
	raw, ok0 := ovUnb64(strings.TrimPrefix(guid, "ove_"))
	if !ok0 {
		return "", "", 0, 0, false
	}
	parts := strings.Split(raw, "|")
	if len(parts) != 4 || parts[0] == "" || parts[1] == "" {
		return "", "", 0, 0, false
	}
	l, e1 := strconv.Atoi(parts[2])
	e, e2 := strconv.Atoi(parts[3])
	if e1 != nil || e2 != nil {
		return "", "", 0, 0, false
	}
	return parts[0], parts[1], l, e, true
}

// ovParseMediaGUID 解析 ovm_/ovv_：返回 (kind, src, vod, line, ep, ok)，kind = "e" 或 "t"
func ovParseMediaGUID(guid string) (kind, src, vod string, line, ep int, ok bool) {
	var raw string
	var ok0 bool
	switch {
	case strings.HasPrefix(guid, "ovm_"):
		raw, ok0 = ovUnb64(strings.TrimPrefix(guid, "ovm_"))
	case strings.HasPrefix(guid, "ovv_"):
		raw, ok0 = ovUnb64(strings.TrimPrefix(guid, "ovv_"))
	default:
		return "", "", "", 0, 0, false
	}
	if !ok0 {
		return "", "", "", 0, 0, false
	}
	parts := strings.Split(raw, "|")
	if len(parts) == 3 && parts[0] == "t" && parts[1] != "" && parts[2] != "" {
		return "t", parts[1], parts[2], 0, 0, true
	}
	if len(parts) == 5 && parts[0] == "e" && parts[1] != "" && parts[2] != "" {
		l, e1 := strconv.Atoi(parts[3])
		e, e2 := strconv.Atoi(parts[4])
		if e1 == nil && e2 == nil {
			return "e", parts[1], parts[2], l, e, true
		}
	}
	return "", "", "", 0, 0, false
}

// ---------- 资源站解析 ----------

// ovParseCMSVod 把 CMS 单条影片转成 ovTitle（含线路/集解析、类型判定）
func ovParseCMSVod(src ovSource, v cmsVod) *ovTitle {
	vodID := strings.TrimSpace(fmt.Sprint(v.VodID))
	if vodID == "" || vodID == "<nil>" {
		return nil
	}
	name := strings.TrimSpace(v.VodName)
	if name == "" {
		return nil
	}
	t := &ovTitle{
		SourceID: src.ID, SourceName: src.Name, SiteRoot: ovSiteRoot(src.API),
		VodID: vodID, Name: name, TypeName: strings.TrimSpace(v.TypeName),
		Year: strings.TrimSpace(v.VodYear), Area: strings.TrimSpace(v.VodArea),
		Remarks: strings.TrimSpace(v.VodRemarks), Poster: strings.TrimSpace(v.VodPic),
		Actor: strings.TrimSpace(v.VodActor), Director: strings.TrimSpace(v.VodDirector),
		Overview: ovStripHTML(v.VodContent),
		Lines:    ovParsePlayLines(v.VodPlayFrom, v.VodPlayURL), At: time.Now(),
	}
	if s, err := strconv.ParseFloat(strings.TrimSpace(fmt.Sprint(v.VodScore)), 64); err == nil {
		t.Score = s
	}
	t.Type = ovDetectType(t)
	return t
}

// ovParsePlayLines 解析 vod_play_from / vod_play_url 为多线路多集结构
func ovParsePlayLines(playFrom, playURL string) []ovLine {
	if strings.TrimSpace(playURL) == "" {
		return nil
	}
	groups := strings.Split(playURL, "$$$")
	names := strings.Split(playFrom, "$$$")
	var lines []ovLine
	for gi, g := range groups {
		g = strings.TrimSpace(g)
		if g == "" {
			continue
		}
		name := fmt.Sprintf("线路%d", gi+1)
		if gi < len(names) && strings.TrimSpace(names[gi]) != "" {
			name = strings.TrimSpace(names[gi])
		}
		var eps []ovEp
		for _, seg := range strings.Split(g, "#") {
			seg = strings.TrimSpace(seg)
			if seg == "" {
				continue
			}
			title, link := "", ""
			if i := strings.Index(seg, "$"); i >= 0 {
				title, link = strings.TrimSpace(seg[:i]), strings.TrimSpace(seg[i+1:])
			} else if strings.HasPrefix(seg, "http") {
				link = seg
			}
			if link == "" {
				continue
			}
			if title == "" {
				title = fmt.Sprintf("第%d集", len(eps)+1)
			}
			eps = append(eps, ovEp{Title: title, URL: link})
		}
		if len(eps) > 0 {
			lines = append(lines, ovLine{Name: name, Episodes: eps})
		}
	}
	// 可直接播放的 m3u8 线路排到前面（分享页需二次解析的线路排后）
	sort.SliceStable(lines, func(i, j int) bool {
		return ovLineDirectScore(lines[i]) > ovLineDirectScore(lines[j])
	})
	return lines
}

// ovLineDirectScore 线路直连得分：直接 .m3u8/.mp4 越多越优先
func ovLineDirectScore(l ovLine) int {
	score := 0
	for i, e := range l.Episodes {
		if i >= 3 {
			break
		}
		u := strings.ToLower(e.URL)
		if strings.Contains(u, ".m3u8") || strings.Contains(u, ".mp4") {
			score++
		}
	}
	return score
}

// ovDetectType 判定飞牛影视条目类型（Movie / TV）
func ovDetectType(t *ovTitle) string {
	tn := t.TypeName
	// 以「片」结尾的分类一律视为电影类（喜剧片/剧情片/动作片/动画片/纪录片/电影…）：
	// 注意「喜剧片」「剧情片」含「剧」字，必须先判「片」再判「剧」，否则会被误判成 TV，
	// 手机端按剧集流程打开单集电影会直接播放失败。集数 > 1 的（如多集动画片）仍按 TV。
	if strings.HasSuffix(tn, "片") {
		if ovMaxEpisodes(t) > 1 {
			return "TV"
		}
		return "Movie"
	}
	if strings.Contains(tn, "剧") || strings.Contains(tn, "综艺") || strings.Contains(tn, "动漫") || strings.Contains(tn, "动画") {
		return "TV"
	}
	if ovMaxEpisodes(t) > 1 {
		return "TV"
	}
	return "Movie"
}

// ovMaxEpisodes 所有线路里最多集数
func ovMaxEpisodes(t *ovTitle) int {
	if t == nil {
		return 0
	}
	m := 0
	for _, l := range t.Lines {
		if len(l.Episodes) > m {
			m = len(l.Episodes)
		}
	}
	return m
}

// ovDefaultLine 默认线路下标：优先可直接播放且集数最多的线路
func ovDefaultLine(t *ovTitle) int {
	if t == nil || len(t.Lines) == 0 {
		return 0
	}
	best, bestScore := 0, -1
	for i, l := range t.Lines {
		score := ovLineDirectScore(l)*10 + len(l.Episodes)
		if score > bestScore {
			best, bestScore = i, score
		}
	}
	return best
}

// ovStripHTML 去 HTML 标签并收敛空白（vod_content 常带 <p> 等）
func ovStripHTML(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	in := false
	for _, r := range s {
		switch {
		case r == '<':
			in = true
		case r == '>':
			in = false
			b.WriteByte(' ')
		case !in:
			b.WriteRune(r)
		}
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	return strings.TrimSpace(out)
}

// ovSiteRoot 取 API 地址的 scheme://host 作为站点根
func ovSiteRoot(api string) string {
	u, err := url.Parse(strings.TrimSpace(api))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// ovAPIURL 拼接 CMS 接口地址（保留 api 自带查询串，如 /at/json 后直接追加参数）
func ovAPIURL(api string, params url.Values) string {
	api = strings.TrimSpace(api)
	if api == "" {
		return ""
	}
	sep := "?"
	if strings.Contains(api, "?") {
		sep = "&"
	}
	return api + sep + params.Encode()
}

// ovCMSGet 请求 CMS 接口并解析（带基础 UA、Referer 与体积上限）
func ovCMSGet(ctx context.Context, api, siteRoot string, params url.Values) (*cmsResp, error) {
	u := ovAPIURL(api, params)
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", ovUA)
	req.Header.Set("Accept", "application/json,text/plain,*/*")
	if siteRoot != "" {
		req.Header.Set("Referer", siteRoot+"/")
	}
	resp, err := ovHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 6<<20))
	if err != nil {
		return nil, err
	}
	var doc cmsResp
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("返回不是有效 JSON")
	}
	return &doc, nil
}

// ovSearchSource 搜索单个资源站
func ovSearchSource(ctx context.Context, src ovSource, kw string) ([]*ovTitle, error) {
	if !src.Enabled || strings.TrimSpace(src.API) == "" {
		return nil, fmt.Errorf("源未启用")
	}
	params := url.Values{}
	params.Set("ac", "videolist")
	params.Set("wd", kw)
	params.Set("pg", "1")
	doc, err := ovCMSGet(ctx, src.API, ovSiteRoot(src.API), params)
	if err != nil {
		return nil, err
	}
	out := make([]*ovTitle, 0, len(doc.List))
	for _, v := range doc.List {
		if t := ovParseCMSVod(src, v); t != nil {
			out = append(out, t)
		}
	}
	return out, nil
}

// ovFetchDetail 按 vod_id 拉取资源站详情（搜索列表未带播放地址时补齐）
func ovFetchDetail(ctx context.Context, src ovSource, vodID string) (*ovTitle, error) {
	params := url.Values{}
	params.Set("ac", "detail")
	params.Set("ids", vodID)
	doc, err := ovCMSGet(ctx, src.API, ovSiteRoot(src.API), params)
	if err != nil || len(doc.List) == 0 {
		// 部分站只认 ac=videolist&ids=
		params.Set("ac", "videolist")
		doc, err = ovCMSGet(ctx, src.API, ovSiteRoot(src.API), params)
		if err != nil {
			return nil, err
		}
	}
	for _, v := range doc.List {
		if strings.TrimSpace(fmt.Sprint(v.VodID)) == strings.TrimSpace(vodID) {
			if t := ovParseCMSVod(src, v); t != nil {
				return t, nil
			}
		}
	}
	if len(doc.List) > 0 {
		if t := ovParseCMSVod(src, doc.List[0]); t != nil {
			return t, nil
		}
	}
	return nil, fmt.Errorf("资源站无该影片详情")
}
