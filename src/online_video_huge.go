package main

// 在线视频：海量四库（v1.3.150）
//
// 借鉴 fnmedia-ext / fnmedia-ext-turbo 的「海量四库」模型：在原有「📡 在线影视」分类库
// 基础上，再增加四个海量媒体库（🎞 海量电影 / 📺 海量剧集 / 🌸 海量动漫 / 🎤 海量综艺）。
// 每个海量库内列出由各资源站真实叶子分类聚合而来的细分类目录（动作片 / 喜剧片 /
// 国产剧 / 国产动漫 …）；点开细分类后按页向资源站深翻（前端无限滚动），
// 单分类片量可达数千部，而不只是一页 20 条。
//
// 稳定性要点：
//   - 翻页结果用「窗口」缓存（跨源去重，记录 nextPage 逐页深翻）；
//   - 单源失败/超时不拖垮整次请求：并发收集，预算到点用已到达的结果；
//   - 细分类索引、分类表均缓存；空结果只短缓存，避免一次网络抖动锁死五分钟；
//   - 后台抓取使用独立 context（shield），客户端断开不产生半截缓存。

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	ovHugePrefix = "ovhuge_"
	ovFinePrefix = "ovfine_"

	ovHugeBudget      = 11 * time.Second // 单次窗口抓取总预算
	ovHugeRouteTO     = 7 * time.Second  // 单个资源站请求超时
	ovHugeRouteConc   = 12               // 并发请求上限
	ovHugeWinTTL      = 15 * time.Minute // 窗口缓存有效期
	ovHugeWinMax      = 1400             // 单个窗口最多缓存影片数
	ovHugeWinMaxCount = 40               // 最多同时保留的窗口数
	ovHugeFineTTL     = 30 * time.Minute // 细分类索引有效期
	ovHugeFillMaxPage = 8                // 单次请求最多连续翻几页
)

// ovHugeLib 一个海量媒体库
type ovHugeLib struct {
	Key   string // movie / tv / anime / variety
	Title string
	MDB   string
	GUID  string
}

var ovHugeLibs = []ovHugeLib{
	{Key: "movie", Title: "🎞 海量电影", MDB: "Movie", GUID: ovHugePrefix + "movie"},
	{Key: "tv", Title: "📺 海量剧集", MDB: "TV", GUID: ovHugePrefix + "tv"},
	{Key: "anime", Title: "🌸 海量动漫", MDB: "Mix", GUID: ovHugePrefix + "anime"},
	{Key: "variety", Title: "🎤 海量综艺", MDB: "Mix", GUID: ovHugePrefix + "variety"},
}

// ovHugeLibByGUID 按 guid 查海量库
func ovHugeLibByGUID(guid string) (ovHugeLib, bool) {
	for _, l := range ovHugeLibs {
		if l.GUID == guid {
			return l, true
		}
	}
	return ovHugeLib{}, false
}

// ovHugeLibByKey 按 key 查海量库
func ovHugeLibByKey(key string) (ovHugeLib, bool) {
	for _, l := range ovHugeLibs {
		if l.Key == key {
			return l, true
		}
	}
	return ovHugeLib{}, false
}

func ovIsHugeGUID(v string) bool { return strings.HasPrefix(strings.TrimSpace(v), ovHugePrefix) }
func ovIsFineGUID(v string) bool { return strings.HasPrefix(strings.TrimSpace(v), ovFinePrefix) }

// ovIsLibGUIDValue 是否虚拟库/分类目录 guid（不含在线影片 guid）
func ovIsLibGUIDValue(v string) bool {
	v = strings.TrimSpace(v)
	return v == ovLibGUID || strings.HasPrefix(v, ovCatPrefix) || ovIsHugeGUID(v) || ovIsFineGUID(v)
}

// ovFineGUID 细分类 guid：ovfine_<b64url(cat|分类名)>
func ovFineGUID(cat, name string) string { return ovFinePrefix + ovB64(cat+"|"+name) }

// ovParseFineGUID 解析细分类 guid
func ovParseFineGUID(guid string) (cat, name string, ok bool) {
	if !strings.HasPrefix(guid, ovFinePrefix) {
		return "", "", false
	}
	raw, ok0 := ovUnb64(strings.TrimPrefix(guid, ovFinePrefix))
	if !ok0 {
		return "", "", false
	}
	parts := strings.SplitN(raw, "|", 2)
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// ---------- 分类名判定（对齐 fnmedia-ext 的 classify） ----------

// 排除的脏类/成人/噪音关键词
var ovHugeExcludeKW = []string{
	"理论", "福利", "写真", "午夜", "解说", "预告", "花絮", "资讯", "新闻",
	"体育", "赛事", "短剧", "漫剧", "AI", "演员", "音乐", "MV", "公告", "头条",
	"篮球", "足球", "台球", "演唱会", "儿歌", "两性", "广告", "直播",
	"伦理", "倫理", "情色", "情慾", "色情", "成人", "三级", "限制级", "风月",
	"性爱", "性交", "女优", "乱伦", "熟女", "少妇", "人妻", "强奸", "迷奸",
	"偷拍", "淫", "巨乳", "探花", "调教", "车震", "近亲", "里番", "无修正",
	"無修正", "無碼", "无码", "工口", "触手", "觸手", "痴汉", "痴漢", "轮奸",
	"輪姦", "兽交", "獸交", "成人向", "三级片",
	// 短剧/擦边类标签：不是影视分类，且「擦边」等内容不适合进聚合库
	"爽剧", "擦边", "逆袭", "战神", "女频",
}

// 部分站把短剧的子类型（喜剧/动作/悬疑…）当独立分类返回，且不带父级关系；
// 这些名字与真正的影视类型（喜剧片等）重名但不是影视分类，直接排除。
var ovHugeGenreNoise = map[string]bool{
	"喜剧": true, "动作": true, "悬疑": true, "恐怖": true, "武侠": true, "爱情": true,
	"奇幻": true, "科幻": true, "剧情": true, "冒险": true, "玄幻": true, "仙侠": true,
	"权谋": true, "豪门": true, "宫斗": true, "脑洞": true, "刑侦": true, "求生": true,
	"商战": true, "女性成长": true, "穿越": true, "重生": true, "都市": true, "古装": true,
}

var ovHugeAnimeKW = []string{"动漫", "动画", "番剧", "卡通"}
var ovHugeVarietyKW = []string{"综艺", "真人秀", "脱口秀", "娱乐"}
var ovHugeTVKW = []string{
	"电视", "连续剧", "剧集", "陆剧", "港剧", "台剧", "美剧", "英剧", "韩剧",
	"日剧", "泰剧", "国产剧", "港台剧", "海外剧", "韩国剧", "日本剧", "台湾剧",
	"泰国剧", "香港剧", "欧美剧", "大陆剧", "港澳剧", "其他剧", "马泰剧",
	"马来剧", "欧美电视剧", "国产电视剧",
}
var ovHugeMovieKW = []string{"电影", "影片", "纪录片", "纪录", "记录"}

// 资源站把「电影/电视剧/动漫/综艺」这类父级也当叶子返回时的占位名：
// 它们没有自己的条目，做成细分类只会得到空目录/极少内容。
var ovHugeGeneric = map[string]bool{
	"电影": true, "电影片": true, "电视剧": true, "电视": true, "连续剧": true,
	"综艺": true, "综艺片": true, "动漫": true, "动漫片": true, "动画": true,
	"全部": true, "其它": true, "其他": true, "剧集": true, "连续剧片": true,
}

// 跨源细分类归一（保守同义词表）：不同站叫法不同，不归一会碎成上百张卡
var ovFineSynonyms = map[string]string{
	"微短剧": "短剧", "网剧": "短剧",
	"国产电视剧": "国产剧", "内地剧": "国产剧", "大陆剧": "国产剧", "內地劇": "国产剧",
	"美剧": "欧美剧", "美国剧": "欧美剧", "美劇": "欧美剧", "歐美劇": "欧美剧",
	"韩剧": "韩国剧", "韩国电视剧": "韩国剧", "韓劇": "韩国剧",
	"日剧": "日本剧", "日本电视剧": "日本剧", "日劇": "日本剧",
	"港剧": "香港剧", "港劇": "香港剧",
	"台剧": "台湾剧", "台劇": "台湾剧",
	"泰剧": "泰国剧", "泰劇": "泰国剧",
	"记录片": "纪录片", "紀錄片": "纪录片", "記錄片": "纪录片",
	"倫理片": "伦理片", "伦理": "伦理片",
	"动画电影": "动画片", "动漫电影": "动画片",
}

func ovHugeContainsAny(s string, kws []string) bool {
	for _, k := range kws {
		if strings.Contains(s, k) {
			return true
		}
	}
	return false
}

// ovHugeClassifyName 资源站分类名 → (海量库 key, 归一化细分类名, 是否可用)。
// fine 为空表示这是聚合父类（如「电影」「动漫」），只用于粗分类不建细分类卡。
func ovHugeClassifyName(name string) (cat, fine string, ok bool) {
	n := strings.TrimSpace(name)
	if n == "" || ovHugeContainsAny(n, ovHugeExcludeKW) || ovHugeGenreNoise[n] {
		return "", "", false
	}
	switch {
	case ovHugeContainsAny(n, ovHugeAnimeKW):
		cat = "anime"
	case ovHugeContainsAny(n, ovHugeVarietyKW):
		cat = "variety"
	case ovHugeContainsAny(n, ovHugeTVKW), strings.HasSuffix(n, "剧") && utf8.RuneCountInString(n) <= 4:
		cat = "tv"
	case ovHugeContainsAny(n, ovHugeMovieKW):
		cat = "movie"
	case (strings.HasSuffix(n, "片") || strings.HasSuffix(n, "篇")) && utf8.RuneCountInString(n) <= 5:
		cat = "movie"
	default:
		return "", "", false
	}
	if v, has := ovFineSynonyms[n]; has {
		n = v
	}
	if ovHugeGeneric[n] || ovHugeGeneric[strings.TrimSpace(name)] {
		return cat, "", true
	}
	return cat, n, true
}

// ovCoarseKey 分类名 → 原有「在线影视」6 个分类目录 key（latest 由调用方处理）。
// 纪录片单独归 doc；其余按海量分类的 movie/tv/anime/variety。
func ovCoarseKey(name string) string {
	n := strings.TrimSpace(name)
	if n == "" {
		return ""
	}
	if strings.Contains(n, "纪录") || strings.Contains(n, "记录") {
		return "doc"
	}
	if ovHugeGeneric[n] {
		return "" // 聚合父类不单独建分类路由（否则父类查询会返回全站内容）
	}
	cat, _, ok := ovHugeClassifyName(n)
	if !ok {
		return ""
	}
	return cat
}

// ---------- 细分类索引 ----------

type ovFineRoute struct {
	Src    ovSource
	TypeID int
}

type ovFineInfo struct {
	Key    string // cat|name
	Cat    string // 所属海量库
	Name   string // 归一化细分类名
	Title  string // 展示名
	GUID   string
	Routes []ovFineRoute
}

// ovRoute 翻页路由：某资源站的某分类（TypeID=0 表示「最新更新」不带 t）
type ovRoute struct {
	Src    ovSource
	TypeID int
}

type ovFineIndex struct {
	Fines  []ovFineInfo
	ByKey  map[string]*ovFineInfo
	Coarse map[string][]ovRoute // 原有 6 分类目录（movie/tv/anime/variety/doc）路由
	At     time.Time
	Finger string
}

var (
	ovHugeMu       sync.Mutex
	ovFineIdxCache *ovFineIndex
	ovFineBuildMu  sync.Mutex
	ovWinMap       = map[string]*ovWindow{}
	ovClassWarmOn  bool
	ovClassWarmAt  time.Time
)

// ovClearHugeCaches 清空海量库索引与翻页窗口（配置变更/测试复位时调用）
func ovClearHugeCaches() {
	ovHugeMu.Lock()
	ovFineIdxCache = nil
	ovWinMap = map[string]*ovWindow{}
	ovClassWarmOn = false
	ovClassWarmAt = time.Time{}
	ovHugeMu.Unlock()
}

// ovFineIndexPeek 只读已缓存索引（不联网），无缓存返回 nil
func ovFineIndexPeek() *ovFineIndex {
	ovHugeMu.Lock()
	defer ovHugeMu.Unlock()
	return ovFineIdxCache
}

// ovFineIndexCached 取细分类索引（30 分钟缓存；空结果只短缓存 90 秒）
func (o *onlineVideo) ovFineIndexCached(ctx context.Context) *ovFineIndex {
	cfg := o.snapshotConfig()
	fp := o.libSourceFingerprint()
	fresh := func(idx *ovFineIndex) bool {
		if idx == nil || idx.Finger != fp || time.Since(idx.At) >= ovHugeFineTTL {
			return false
		}
		if len(idx.Fines) > 0 || len(idx.Coarse) > 0 {
			return true
		}
		return time.Since(idx.At) < 90*time.Second
	}
	ovHugeMu.Lock()
	if fresh(ovFineIdxCache) {
		idx := ovFineIdxCache
		ovHugeMu.Unlock()
		return idx
	}
	ovHugeMu.Unlock()

	ovFineBuildMu.Lock()
	defer ovFineBuildMu.Unlock()
	// 单飞：等锁期间别人可能已建好
	ovHugeMu.Lock()
	if fresh(ovFineIdxCache) {
		idx := ovFineIdxCache
		ovHugeMu.Unlock()
		return idx
	}
	ovHugeMu.Unlock()

	idx := o.buildFineIndex(cfg)
	ovHugeMu.Lock()
	ovFineIdxCache = idx
	ovHugeMu.Unlock()
	return idx
}

// buildFineIndex 并发取各启用资源站分类表，聚合出细分类索引与原有 6 分类路由
func (o *onlineVideo) buildFineIndex(cfg ovConfig) *ovFineIndex {
	idx := &ovFineIndex{ByKey: map[string]*ovFineInfo{}, Coarse: map[string][]ovRoute{}, At: time.Now()}
	idx.Finger = o.libSourceFingerprint()
	var srcs []ovSource
	for _, s := range cfg.Sources {
		if s.Enabled && strings.TrimSpace(s.API) != "" {
			srcs = append(srcs, s)
		}
	}
	if len(srcs) == 0 {
		return idx
	}
	classesBySrc := make([][]ovCmsClass, len(srcs))
	var wg sync.WaitGroup
	for i, src := range srcs {
		wg.Add(1)
		go func(i int, src ovSource) {
			defer func() { _ = recover(); wg.Done() }()
			sctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			classesBySrc[i] = ovSourceClasses(sctx, src)
		}(i, src)
	}
	wg.Wait()
	// 慢源（6 秒内没取到分类表）后台用更长超时补抓并缓存，补全后下次访问自动使用更完整的分类
	var missing []ovSource
	for i, src := range srcs {
		if len(classesBySrc[i]) == 0 {
			missing = append(missing, src)
		}
	}
	if len(missing) > 0 {
		o.ovWarmSourceClasses(missing, idx.Finger)
	}

	for i, src := range srcs {
		classes := classesBySrc[i]
		if len(classes) == 0 {
			continue
		}
		coarseIDs := map[string][]int{}
		seenFine := map[string]bool{}
		for _, c := range classes {
			name := strings.TrimSpace(c.TypeName)
			if name == "" || int(c.TypeID) <= 0 {
				continue
			}
			// 原有 6 分类目录（粗分类）路由
			if ck := ovCoarseKey(name); ck != "" {
				coarseIDs[ck] = append(coarseIDs[ck], int(c.TypeID))
			}
			// 海量细分类
			cat, fine, ok := ovHugeClassifyName(name)
			if !ok || fine == "" {
				continue
			}
			key := cat + "|" + fine
			if seenFine[key] {
				continue // 同源同名分类只取一次
			}
			seenFine[key] = true
			inf := idx.ByKey[key]
			if inf == nil {
				inf = &ovFineInfo{Key: key, Cat: cat, Name: fine, Title: fine, GUID: ovFineGUID(cat, fine)}
				idx.ByKey[key] = inf
			}
			inf.Routes = append(inf.Routes, ovFineRoute{Src: src, TypeID: int(c.TypeID)})
		}
		for ck, ids := range coarseIDs {
			sort.Ints(ids)
			ids = ovUniqInts(ids)
			if len(ids) > 3 {
				ids = ids[:3] // 控制每类每源请求数，保证首屏能及时返回
			}
			for _, tid := range ids {
				idx.Coarse[ck] = append(idx.Coarse[ck], ovRoute{Src: src, TypeID: tid})
			}
		}
	}
	order := map[string]int{"movie": 0, "tv": 1, "anime": 2, "variety": 3}
	fines := make([]ovFineInfo, 0, len(idx.ByKey))
	for _, inf := range idx.ByKey {
		fines = append(fines, *inf)
	}
	sort.SliceStable(fines, func(i, j int) bool {
		if order[fines[i].Cat] != order[fines[j].Cat] {
			return order[fines[i].Cat] < order[fines[j].Cat]
		}
		if len(fines[i].Routes) != len(fines[j].Routes) {
			return len(fines[i].Routes) > len(fines[j].Routes)
		}
		return fines[i].Name < fines[j].Name
	})
	idx.Fines = fines
	return idx
}

// ovWarmSourceClasses 后台补抓慢源分类表（18s 超时）；补到任意一个源后清空细分类索引与
// 翻页窗口，下次访问用完整分类表重建（此时全部命中缓存，毫秒级）。
// 同一时间只跑一轮，且 3 分钟内不重复尝试，避免对不可用源反复发请求。
func (o *onlineVideo) ovWarmSourceClasses(srcs []ovSource, fp string) {
	if len(srcs) == 0 {
		return
	}
	ovHugeMu.Lock()
	if ovClassWarmOn || (!ovClassWarmAt.IsZero() && time.Since(ovClassWarmAt) < 3*time.Minute) {
		ovHugeMu.Unlock()
		return
	}
	ovClassWarmOn = true
	ovClassWarmAt = time.Now()
	ovHugeMu.Unlock()
	go func() {
		defer func() { _ = recover() }()
		defer func() {
			ovHugeMu.Lock()
			ovClassWarmOn = false
			ovHugeMu.Unlock()
		}()
		var wg sync.WaitGroup
		var got atomic.Bool
		for _, src := range srcs {
			wg.Add(1)
			go func(src ovSource) {
				defer func() { _ = recover(); wg.Done() }()
				ctx, cancel := context.WithTimeout(context.Background(), 18*time.Second)
				defer cancel()
				if cls := ovSourceClasses(ctx, src); len(cls) > 0 {
					got.Store(true)
				}
			}(src)
		}
		wg.Wait()
		if got.Load() {
			ovHugeMu.Lock()
			if ovFineIdxCache != nil && ovFineIdxCache.Finger == fp {
				ovFineIdxCache = nil
			}
			ovWinMap = map[string]*ovWindow{}
			ovHugeMu.Unlock()
		}
	}()
}

func ovUniqInts(ids []int) []int {
	out := ids[:0]
	prev := -1
	for _, x := range ids {
		if x != prev {
			out = append(out, x)
			prev = x
		}
	}
	return out
}

// ovFineInfosForLib 某海量库下的细分类列表（按索引顺序）
func ovFineInfosForLib(idx *ovFineIndex, libKey string) []ovFineInfo {
	if idx == nil {
		return nil
	}
	var out []ovFineInfo
	for _, f := range idx.Fines {
		if f.Cat == libKey {
			out = append(out, f)
		}
	}
	return out
}

// ---------- 翻页窗口引擎 ----------

// ovWindow 某分类/细分类的深翻窗口
type ovWindow struct {
	key      string
	titles   []*ovTitle
	seen     map[string]bool
	nextPage int
	hasMore  bool
	maxTotal int
	at       time.Time
	building bool
	done     chan struct{}
}

// ovWinTitleKey 跨源去重键：归一化片名 + 年份
func ovWinTitleKey(t *ovTitle) string {
	n := ovNormName(t.Name)
	y := strings.TrimSpace(t.Year)
	if y == "" {
		return n
	}
	return n + "|" + y
}

// ovTrimWinsLocked 控制窗口数量（调用方持 ovHugeMu）
func ovTrimWinsLocked() {
	if len(ovWinMap) <= ovHugeWinMaxCount {
		return
	}
	type kv struct {
		k  string
		at time.Time
	}
	all := make([]kv, 0, len(ovWinMap))
	for k, w := range ovWinMap {
		all = append(all, kv{k, w.at})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].at.Before(all[j].at) })
	for i := 0; i < len(all)-ovHugeWinMaxCount; i++ {
		delete(ovWinMap, all[i].k)
	}
}

// ovWinSlice 取窗口内一页（调用方持 ovHugeMu）
// ovWinPeekRange 无抓取地窥视窗口当前已有内容（窗口不存在/正在构建/过期时 ok=false）。
// 手机端首屏：窗口里已有足够多条目时直接返回，不必每次都等一轮抓取。
func ovWinPeekRange(key string, offset, size int) ([]*ovTitle, int, bool) {
	if size <= 0 {
		size = 22
	}
	if offset < 0 {
		offset = 0
	}
	ovHugeMu.Lock()
	defer ovHugeMu.Unlock()
	w := ovWinMap[key]
	if w == nil || w.building || time.Since(w.at) > ovHugeWinTTL {
		return nil, 0, false
	}
	rows, total := ovWinSlice(w, offset, size)
	return rows, total, true
}

func ovWinSlice(w *ovWindow, offset, size int) ([]*ovTitle, int) {
	total := len(w.titles)
	if w.hasMore {
		est := w.maxTotal
		if est < offset+size+size {
			est = offset + size + size
		}
		if est > total {
			total = est
		}
	}
	if offset >= len(w.titles) {
		return nil, total
	}
	end := offset + size
	if end > len(w.titles) {
		end = len(w.titles)
	}
	rows := make([]*ovTitle, end-offset)
	copy(rows, w.titles[offset:end])
	return rows, total
}

// ovWinGet 取某分类窗口的一页；必要时向资源站深翻到足够条数。
// filter 可为 nil（按分类类型查询时无需再过滤）。
func (o *onlineVideo) ovWinGet(ctx context.Context, key string, routes []ovRoute, filter func(*ovTitle) bool, offset, size int) ([]*ovTitle, int) {
	return o.ovWinGetBudget(ctx, key, routes, filter, offset, size, ovHugeBudget)
}

// ovWinGetBudget 与 ovWinGet 相同，但本次抓取预算可指定（手机端首屏不能久等：
// 给较短预算，超时先返回已到达的结果，窗口里的内容保留供下次请求继续补齐）。
func (o *onlineVideo) ovWinGetBudget(ctx context.Context, key string, routes []ovRoute, filter func(*ovTitle) bool, offset, size int, budget time.Duration) ([]*ovTitle, int) {
	if budget <= 0 {
		budget = ovHugeBudget
	}
	if size <= 0 {
		size = 22
	}
	if offset < 0 {
		offset = 0
	}
	for {
		ovHugeMu.Lock()
		w := ovWinMap[key]
		if w == nil || time.Since(w.at) > ovHugeWinTTL {
			w = &ovWindow{key: key, seen: map[string]bool{}, nextPage: 1, hasMore: true, at: time.Now()}
			ovWinMap[key] = w
			ovTrimWinsLocked()
		}
		if w.building {
			done := w.done
			ovHugeMu.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return nil, 0
			}
		}
		if len(w.titles) >= offset+size || !w.hasMore || len(routes) == 0 {
			rows, total := ovWinSlice(w, offset, size)
			ovHugeMu.Unlock()
			return rows, total
		}
		w.building = true
		w.done = make(chan struct{})
		done := w.done
		ovHugeMu.Unlock()

		// 用独立 ctx（shield）抓取：客户端断开不产生半截窗口
		fctx, cancel := context.WithTimeout(context.Background(), budget)
		o.ovWinFill(fctx, w, routes, filter, offset+size)
		cancel()

		ovHugeMu.Lock()
		w.building = false
		w.at = time.Now()
		close(done)
		rows, total := ovWinSlice(w, offset, size)
		ovHugeMu.Unlock()
		return rows, total
	}
}

// ovWinFill 向各路由逐页拉取并合并进窗口（调用期间 w.building=true，无并发读）
func (o *onlineVideo) ovWinFill(ctx context.Context, w *ovWindow, routes []ovRoute, filter func(*ovTitle) bool, need int) {
	filterJunk := o.snapshotConfig().FilterJunk
	dupStreak := 0
	var added []*ovTitle
	defer func() {
		if len(added) > 0 {
			for _, t := range added {
				o.putTitle(t)
			}
			o.saveTitles()
		}
	}()
	for round := 0; round < ovHugeFillMaxPage && len(w.titles) < need && w.hasMore; round++ {
		if ctx.Err() != nil || len(routes) == 0 {
			return
		}
		page := w.nextPage
		type rres struct {
			idx   int
			list  []*ovTitle
			total int
			ok    bool
		}
		ch := make(chan rres, len(routes))
		sem := make(chan struct{}, ovHugeRouteConc)
		for i, rt := range routes {
			go func(i int, rt ovRoute) {
				sent := false
				defer func() {
					if r := recover(); r != nil && !sent {
						ch <- rres{idx: i}
					}
				}()
				sem <- struct{}{}
				defer func() { <-sem }()
				params := url.Values{}
				params.Set("ac", "videolist")
				params.Set("pg", fmt.Sprint(page))
				if rt.TypeID > 0 {
					params.Set("t", fmt.Sprint(rt.TypeID))
				}
				rctx, cancel := context.WithTimeout(ctx, ovHugeRouteTO)
				defer cancel()
				doc, err := ovCMSGet(rctx, rt.Src.API, ovSiteRoot(rt.Src.API), params)
				if err != nil || doc == nil {
					ch <- rres{idx: i}
					sent = true
					return
				}
				list := make([]*ovTitle, 0, len(doc.List))
				for _, v := range doc.List {
					t := ovParseCMSVod(rt.Src, v)
					if t == nil {
						continue
					}
					if filterJunk && ovIsJunk(t) {
						continue
					}
					if filter != nil && !filter(t) {
						continue
					}
					list = append(list, t)
				}
				ch <- rres{idx: i, list: list, total: int(doc.Total), ok: true}
				sent = true
			}(i, rt)
		}
		results := make([][]*ovTitle, len(routes))
		totals := make([]int, len(routes))
		anyRaw := false
		okAny := false
		got := 0
		allDone := true
		lastAt := time.Now()
		roundStart := time.Now()
		tk := time.NewTicker(80 * time.Millisecond)
	collectRound:
		for got < len(routes) {
			select {
			case r := <-ch:
				got++
				if r.ok {
					okAny = true
					results[r.idx] = r.list
					totals[r.idx] = r.total
					if len(r.list) > 0 {
						anyRaw = true
					}
					lastAt = time.Now()
				}
			case <-tk.C:
				// 软收口：已有源给出结果且一小段时间没有新结果 → 不再等慢/死源
				if anyRaw && time.Since(lastAt) > 700*time.Millisecond {
					allDone = false
					break collectRound
				}
				// 全部回空时给首批源 1.5s 缓冲，仍无结果则先用空结果继续下一轮
				if got > 0 && !anyRaw && time.Since(lastAt) > 1500*time.Millisecond {
					allDone = false
					break collectRound
				}
				// 一个源都没返回时最多等 3s（之后保持 hasMore，下次请求再试）
				if got == 0 && time.Since(roundStart) > 3*time.Second {
					allDone = false
					break collectRound
				}
			case <-ctx.Done():
				allDone = false
				break collectRound
			}
		}
		tk.Stop()
		// 一个有效响应都没有（全超时/全失败）：不推进页码，保持 hasMore 下次重试
		if !anyRaw && !okAny {
			return
		}
		newCount := 0
		for i, list := range results {
			if totals[i] > w.maxTotal {
				w.maxTotal = totals[i]
			}
			for _, t := range list {
				k := ovWinTitleKey(t)
				if w.seen[k] {
					continue
				}
				w.seen[k] = true
				w.titles = append(w.titles, t)
				added = append(added, t)
				newCount++
				if len(w.titles) >= ovHugeWinMax {
					w.hasMore = false
					break
				}
			}
		}
		w.nextPage = page + 1
		if !anyRaw {
			// 本轮所有返回都是空页：只有在「所有路由都已答复」时才能断定到底了
			if allDone {
				w.hasMore = false
			}
		} else if newCount == 0 {
			dupStreak++
			if dupStreak >= 2 {
				w.hasMore = false
			}
		} else {
			dupStreak = 0
		}
		// 本轮有源还没答完就收口了：先返回已到达的结果，下一页请求再继续深翻
		if !allDone {
			return
		}
	}
}

// ---------- 路由构造 ----------

// ovRoutesCoarse 原有 6 分类目录的路由。
// latest → 各源最新（不带 t）；movie/tv/anime/variety/doc → 各源对应叶子分类。
// 返回 nil 表示该分类当前没有可用路由（调用方兜底）。
func (o *onlineVideo) ovRoutesCoarse(idx *ovFineIndex, catKey string) []ovRoute {
	if catKey == "latest" {
		cfg := o.snapshotConfig()
		var out []ovRoute
		for _, s := range cfg.Sources {
			if s.Enabled && strings.TrimSpace(s.API) != "" {
				out = append(out, ovRoute{Src: s})
			}
		}
		return out
	}
	if idx == nil {
		return nil
	}
	out := make([]ovRoute, 0, len(idx.Coarse[catKey]))
	out = append(out, idx.Coarse[catKey]...)
	return out
}

// ovRoutesFine 某细分类的路由
func (o *onlineVideo) ovRoutesFine(idx *ovFineIndex, fk string) []ovRoute {
	if idx == nil {
		return nil
	}
	inf := idx.ByKey[fk]
	if inf == nil || len(inf.Routes) == 0 {
		return nil
	}
	out := make([]ovRoute, 0, len(inf.Routes))
	for _, r := range inf.Routes {
		out = append(out, ovRoute{Src: r.Src, TypeID: r.TypeID})
	}
	return out
}

// ovWinFirstPoster 从已缓存窗口找一张海报（不联网），用于虚拟库/分类卡封面
func ovWinFirstPoster(keyPrefix string) string {
	ovHugeMu.Lock()
	defer ovHugeMu.Unlock()
	for k, w := range ovWinMap {
		// 正在构建中的窗口字段由抓取协程无锁写入，这里跳过避免数据竞争
		if w.building || !strings.HasPrefix(k, keyPrefix) || len(w.titles) == 0 {
			continue
		}
		for _, t := range w.titles {
			if t != nil && strings.TrimSpace(t.Poster) != "" {
				return t.Poster
			}
		}
	}
	return ""
}
