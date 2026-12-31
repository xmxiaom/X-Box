package main

// 下载板块 HTTP 接口（/api/dl/* 与 /api/dlmusic/*）。
//
// 路由：
//   GET  /api/dl/search?q=        磁力聚合搜索（多源并发）
//   GET  /api/dl/config           配置（视频/音乐目录）
//   POST /api/dl/config           保存配置
//   POST /api/dl/start            提交磁力到内置 BT 引擎（kind=video/music）
//   GET  /api/dl/tasks            统一任务列表（BT 视频/音乐 + 直链音乐）
//   POST /api/dl/remove?id=       移除一个终态任务
//   POST /api/dl/cancel?id=       停止任务（BT/音乐通用，终态）
//   POST /api/dl/pause?id=        暂停一个任务（保留断点，可续传）
//   POST /api/dl/resume?id=       继续一个暂停任务（断点续传）
//   POST /api/dl/pauseall         全部暂停
//   POST /api/dl/resumeall        全部继续
//   POST /api/dl/cancelall        全部停止
//   POST /api/dl/cleardone        清除已完成任务
//   POST /api/dl/clearall         清空全部任务（运行中先停止）
//   GET  /api/dlmusic/search      网易云+酷我+BT 并行搜索
//   POST /api/dlmusic/start       音乐直链下载入队
//   GET  /api/dlmusic/tasks       音乐任务列表（分页兼容旧前端）
//   POST /api/dlmusic/cancel      取消一个音乐任务

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	dlSearchMaxKB  = 128 // 搜索关键词上限字符
	dlSearchLimits = 60  // 聚合结果上限条数
)

// handleDlSearch GET /api/dl/search?q=
// 磁力聚合搜索，并入短剧网盘源：返回两组结果——items(磁力种) 与 srt(短剧网盘分享)。
func (s *Server) handleDlSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" || len([]rune(q)) > dlSearchMaxKB {
		fail(w, 400, "请输入搜索关键词（1-64 字）")
		return
	}
	items, stats := dlSearchVideo(q)
	if len(items) > dlSearchLimits {
		items = items[:dlSearchLimits]
	}
	// 短剧网盘源并入视频下载：磁力与短剧各自独立并发聚合（返回类型不同）。
	// 短剧源(黑豆/rejusou)只产出网盘分享链接，不做自动下载（见 dlsrt.go 生态说明）。
	srtItems, srtStats := srtSearch(q)
	if len(srtItems) > dlSearchLimits {
		srtItems = srtItems[:dlSearchLimits]
	}
	resp := map[string]any{
		"items":      items,
		"sources":    stats,
		"srt":        srtItems,
		"srtSources": srtStats,
		"q":          q,
	}
	dlSearchLastSave("video", resp) // 留存最近一次搜索（含短剧），重开应用可恢复
	ok(w, resp)
}

// handleDlSearchLast GET /api/dl/search/last?kind=video|music
// 返回最近一次搜索的完整响应（无缓存时 cache 为 null）
func (s *Server) handleDlSearchLast(w http.ResponseWriter, r *http.Request) {
	kind := r.URL.Query().Get("kind")
	if kind != "music" {
		kind = "video"
	}
	ok(w, map[string]any{"cache": dlSearchLastLoad(kind)})
}

// handleDlConfigGet GET /api/dl/config
func (s *Server) handleDlConfigGet(w http.ResponseWriter, r *http.Request) {
	cfg := loadDlConfig()
	ok(w, map[string]any{
		"videoDir":       cfg.VideoDir,
		"musicDir":       cfg.MusicDir,
		"musicFullAlbum": cfg.MusicFullAlbum,
		"maxTasks":       cfg.MaxTasks,
		"maxConns":       cfg.MaxConns,
		"pipeline":       cfg.Pipeline,
		"limits": map[string]int{
			"maxTasksHi":  btMaxTasks,
			"maxConnsHi":  btMaxConnsCap,
			"pipelineHi":  btPipeCap,
			"maxConnsDef": btDefMaxConns,
			"pipelineDef": btDefPipeline,
		},
		"suggest": map[string]string{
			"video": dlDefaultDir("video"),
			"music": dlDefaultDir("music"),
		},
	})
}

// handleDlConfigSave POST /api/dl/config
func (s *Server) handleDlConfigSave(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		fail(w, 400, "读取请求失败")
		return
	}
	var in map[string]any
	if json.Unmarshal(body, &in) != nil {
		fail(w, 400, "配置格式错误")
		return
	}
	cfg := loadDlConfig()
	if vd, has := in["videoDir"]; has {
		if vd == nil {
			vd = ""
		}
		vs := strings.TrimSpace(toStr(vd))
		if vs != "" {
			if _, safe := safeDownloadDir(vs); !safe {
				fail(w, 400, "视频下载目录不可用："+vs)
				return
			}
		}
		cfg.VideoDir = vs
	}
	if md, has := in["musicDir"]; has {
		if md == nil {
			md = ""
		}
		ms := strings.TrimSpace(toStr(md))
		if ms != "" {
			if _, safe := safeDownloadDir(ms); !safe {
				fail(w, 400, "音乐下载目录不可用："+ms)
				return
			}
		}
		cfg.MusicDir = ms
	}
	// 并发/线程（0 或越界回落默认；缺省字段不动原值）
	if v, has := in["maxTasks"]; has {
		cfg.MaxTasks = toInt(v)
	}
	if v, has := in["maxConns"]; has {
		cfg.MaxConns = toInt(v)
	}
	if v, has := in["pipeline"]; has {
		cfg.Pipeline = toInt(v)
	}
	if v, has := in["musicFullAlbum"]; has {
		if b, okb := v.(bool); okb {
			cfg.MusicFullAlbum = b
		}
	}
	if err := saveDlConfig(cfg); err != nil {
		fail(w, 500, "配置写入失败："+err.Error())
		return
	}
	cfg = loadDlConfig()
	btApplyTune(cfg) // 立即生效（下一次入队也读同一份）
	ok(w, map[string]any{
		"videoDir":       cfg.VideoDir,
		"musicDir":       cfg.MusicDir,
		"musicFullAlbum": cfg.MusicFullAlbum,
		"maxTasks":       cfg.MaxTasks,
		"maxConns":       cfg.MaxConns,
		"pipeline":       cfg.Pipeline,
		"limits": map[string]int{
			"maxTasksHi":  btMaxTasks,
			"maxConnsHi":  btMaxConnsCap,
			"pipelineHi":  btPipeCap,
			"maxConnsDef": btDefMaxConns,
			"pipelineDef": btDefPipeline,
		},
		"suggest": map[string]string{
			"video": dlDefaultDir("video"),
			"music": dlDefaultDir("music"),
		},
	})
}

// toInt json any → int（数字/字符串都认，非法返回 0）
func toInt(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(x)); err == nil {
			return n
		}
	}
	return 0
}

// toStr json any → 字符串
func toStr(v any) string {
	if s, isStr := v.(string); isStr {
		return s
	}
	return ""
}

// handleDlStart POST /api/dl/start {magnet, title, kind}
// kind=video（默认）用 videoDir；kind=music 用 musicDir（音乐 BT 兜底）。
func (s *Server) handleDlStart(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 256<<10))
	if err != nil {
		fail(w, 400, "读取请求失败")
		return
	}
	var in struct {
		Link   string `json:"link"`   // 新增：磁力或 http/https 直链（自动识别）
		Magnet string `json:"magnet"` // 兼容旧前端：磁力链接
		Title  string `json:"title"`
		Kind   string `json:"kind"`
	}
	if json.Unmarshal(body, &in) != nil {
		fail(w, 400, "请求格式错误")
		return
	}
	// 新的 link 字段优先；旧前端只传 magnet 时自动兜底
	input := strings.TrimSpace(in.Link)
	if input == "" {
		input = strings.TrimSpace(in.Magnet)
	}
	if input == "" {
		fail(w, 400, "请输入下载链接（磁力或 http/https 直链）")
		return
	}
	kindOfLink := dlURLKind(input)
	if kindOfLink == "" {
		fail(w, 400, "链接格式不正确：仅支持 magnet 磁力链接或 http/https 直链")
		return
	}
	if len(input) > 4<<20 {
		fail(w, 400, "链接过长")
		return
	}
	cfg := loadDlConfig()
	kind := in.Kind
	// 直链统一归到「下载列表/视频目录」，不受前端 kind=music 干扰
	if kindOfLink == "url" || kind != "music" {
		kind = "video"
	}
	dir := strings.TrimSpace(cfg.VideoDir)
	defMsg := ""
	if kind == "music" {
		dir = strings.TrimSpace(cfg.MusicDir)
		if dir == "" {
			dir = dlDefaultDir("music")
		}
		if dir == "" {
			fail(w, 400, "请先在「音乐下载」的设置里选择音乐目录")
			return
		}
	} else {
		if dir == "" {
			dir = dlDefaultDir("video")
			defMsg = "（未设置目录，使用缺省 " + dir + "）"
		}
		if dir == "" {
			fail(w, 400, "请先在「设置」里选择视频下载目录")
			return
		}
	}
	var taskID, msg, realDir string
	var dup bool
	if kindOfLink == "url" {
		// 直链：固定落到视频下载目录（用户从「下载列表」添加）
		if dir == "" {
			fail(w, 400, "请先在「设置」里选择视频下载目录")
			return
		}
		st, d, err := dlURLStart(cfg, input, in.Title)
		if err != nil {
			fail(w, 400, err.Error())
			return
		}
		taskID, dup, realDir = st.ID, d, st.Dir
		msg = "已加入下载列表（直链）"
		if dup {
			msg = "该链接已在下载列表中，无需重复添加"
		}
	} else {
		t, d, err := dlStartBTDedup(input, dir, in.Title)
		if err != nil {
			fail(w, 500, err.Error())
			return
		}
		taskID, dup, realDir = t.ID, d, dir
		msg = "已加入下载列表"
		if dup {
			msg = "该资源已在下载列表中，无需重复添加"
		}
		if defMsg != "" && !dup {
			msg += defMsg
		}
	}
	dlPersistTouch() // 立刻落盘：任务刚建就被杀（升级重启）也不丢
	ok(w, map[string]any{"taskId": taskID, "msg": msg, "dir": realDir, "dup": dup, "kind": kindOfLink})
}

// handleDlM3u8Start POST /api/dl/m3u8/start {title, eps:[{name,url}]}
// 短剧 m3u8 内置下载入队（v1.3.58）。整剧建独立子目录，逐集下 HLS 并拼 .ts。
func (s *Server) handleDlM3u8Start(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 512<<10))
	if err != nil {
		fail(w, 400, "读取请求失败")
		return
	}
	var in struct {
		Title string `json:"title"`
		Eps   []struct {
			Name string `json:"name"`
			URL  string `json:"url"`
		} `json:"eps"`
	}
	if json.Unmarshal(body, &in) != nil {
		fail(w, 400, "请求格式错误")
		return
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		fail(w, 400, "缺少剧名")
		return
	}
	dir := strings.TrimSpace(loadDlConfig().VideoDir)
	if dir == "" {
		dir = dlDefaultDir("video")
	}
	if dir == "" {
		fail(w, 400, "请先在「设置」里选择视频下载目录")
		return
	}
	eps := make([]DlM3u8Ep, 0, len(in.Eps))
	for i, e := range in.Eps {
		u := strings.TrimSpace(e.URL)
		if u == "" {
			continue
		}
		eps = append(eps, DlM3u8Ep{Idx: i + 1, Name: strings.TrimSpace(e.Name), URI: u})
	}
	if len(eps) == 0 {
		fail(w, 400, "没有可下载的分集")
		return
	}
	t, dup, err := dlM3u8StartDedup(title, dir, eps)
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	msg := "已加入下载列表"
	if dup {
		msg = "该短剧已在下载列表中，无需重复添加"
	}
	dlPersistTouch()
	ok(w, map[string]any{"taskId": t.ID, "msg": msg, "dir": t.Dir, "dup": dup})
}

// handleDlTasks GET /api/dl/tasks —— 统一任务列表
func (s *Server) handleDlTasks(w http.ResponseWriter, r *http.Request) {
	tasks := dlUnifiedTasks()
	running := false
	for _, t := range tasks {
		switch t.Status {
		case "running", "fetching", "downloading", "pending":
			running = true
		}
	}
	ok(w, map[string]any{"tasks": tasks, "running": running})
}

// handleDlRemove POST /api/dl/remove?id=&files=0|1
// files=1 时同时删除已下载的文件（默认 0：只移除任务记录，文件保留）
func (s *Server) handleDlRemove(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		fail(w, 400, "缺少任务 id")
		return
	}
	deleteFiles := r.URL.Query().Get("files") == "1"
	var n int
	var err error
	switch {
	case strings.HasPrefix(id, "bt"):
		n, err = btRemoveWithFiles(id, deleteFiles)
	case strings.HasPrefix(id, "m3u8"):
		n, err = dlM3u8RemoveWithFiles(id, deleteFiles)
	default:
		n, err = dlMusRemoveWithFiles(id, deleteFiles)
	}
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	dlPersistTouch()
	ok(w, map[string]any{"files": n})
}

// handleDlCancel POST /api/dl/cancel?id= —— 统一停止（BT / 音乐 / 短剧）
func (s *Server) handleDlCancel(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		fail(w, 400, "缺少任务 id")
		return
	}
	switch {
	case strings.HasPrefix(id, "bt"):
		btCancel(id)
	case strings.HasPrefix(id, "m3u8"):
		dlM3u8Cancel(id)
	default:
		dlMusCancel(id)
	}
	dlPersistTouch()
	ok(w, nil)
}

// handleDlPause POST /api/dl/pause?id= —— 暂停（保留断点）
func (s *Server) handleDlPause(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		fail(w, 400, "缺少任务 id")
		return
	}
	okP := true
	switch {
	case strings.HasPrefix(id, "bt"):
		okP = btPause(id)
	case strings.HasPrefix(id, "m3u8"):
		dlM3u8Pause(id)
	default:
		okP = dlMusPause(id)
	}
	if !okP {
		fail(w, 400, "该任务当前不可暂停")
		return
	}
	dlPersistTouch()
	ok(w, nil)
}

// handleDlResume POST /api/dl/resume?id= —— 继续（断点续传）
func (s *Server) handleDlResume(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		fail(w, 400, "缺少任务 id")
		return
	}
	switch {
	case strings.HasPrefix(id, "bt"):
		if !btResume(id) {
			fail(w, 400, "该任务当前不可继续")
			return
		}
	case strings.HasPrefix(id, "m3u8"):
		dlM3u8Resume(id)
	default:
		if !dlMusResume(id) {
			fail(w, 400, "该任务当前不可继续")
			return
		}
	}
	dlPersistTouch()
	ok(w, nil)
}

// handleDlPauseAll POST /api/dl/pauseall
func (s *Server) handleDlPauseAll(w http.ResponseWriter, r *http.Request) {
	n := btPauseAll()
	for _, t := range dlUnifiedTasks() {
		if t.Status != "running" {
			continue
		}
		if t.Type == "music" {
			if dlMusPause(t.ID) {
				n++
			}
		} else if t.Type == "m3u8" {
			dlM3u8Pause(t.ID)
			n++
		}
	}
	dlPersistTouch()
	ok(w, map[string]any{"count": n})
}

// handleDlResumeAll POST /api/dl/resumeall
func (s *Server) handleDlResumeAll(w http.ResponseWriter, r *http.Request) {
	n := btResumeAll()
	for _, t := range dlUnifiedTasks() {
		if t.Status != "paused" {
			continue
		}
		if t.Type == "music" {
			if dlMusResume(t.ID) {
				n++
			}
		} else if t.Type == "m3u8" {
			dlM3u8Resume(t.ID)
			n++
		}
	}
	dlPersistTouch()
	ok(w, map[string]any{"count": n})
}

// handleDlCancelAll POST /api/dl/cancelall —— 全部停止
func (s *Server) handleDlCancelAll(w http.ResponseWriter, r *http.Request) {
	n := btCancelAllTasks()
	for _, t := range dlUnifiedTasks() {
		switch t.Type {
		case "music":
			if t.Status == "running" || t.Status == "paused" {
				dlMusCancel(t.ID)
				n++
			}
		case "m3u8":
			if t.Status == "running" || t.Status == "paused" {
				dlM3u8Cancel(t.ID)
				n++
			}
		}
	}
	dlPersistTouch()
	ok(w, map[string]any{"count": n})
}

// handleDlClearDone POST /api/dl/cleardone —— 清除已完成
func (s *Server) handleDlClearDone(w http.ResponseWriter, r *http.Request) {
	n := btClearDone()
	n += dlMusClearDone()
	n += dlM3u8ClearDone()
	dlPersistTouch()
	ok(w, map[string]any{"count": n})
}

// handleDlClearAll POST /api/dl/clearall —— 清空全部（运行中先停）
func (s *Server) handleDlClearAll(w http.ResponseWriter, r *http.Request) {
	n := btClearAll()
	n += dlMusClearAll()
	n += dlM3u8ClearAll()
	dlPendingClear() // 待重试（目录未就绪）的记录也一并丢弃，否则下次快照又写回去
	dlPersistTouch() // 清空必须立刻落盘，否则重启后任务又冒回来
	ok(w, map[string]any{"count": n})
}

// ---------- 音乐 ----------

// handleDlMusicSearch GET /api/dlmusic/search?q=&page=
func (s *Server) handleDlMusicSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" || len([]rune(q)) > dlSearchMaxKB {
		fail(w, 400, "请输入搜索关键词（1-64 字）")
		return
	}
	page, _ := parseUint(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	// 全量下载模式：按歌手名搜索该歌手的专辑列表
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("mode")), "album") {
		ctxA, cancelA := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancelA()
		resp, err := dlMusAlbumSearch(ctxA, q, page)
		if err != nil {
			fail(w, 502, "搜索失败："+err.Error())
			return
		}
		resp["dir"] = dlMusMusicDir(loadDlConfig())
		dlSearchLastSave("music", resp)
		ok(w, resp)
		return
	}
	items, count, err := dlMusSearch(r.Context(), q, page)
	if err != nil {
		fail(w, 502, "搜索失败："+err.Error())
		return
	}
	// 酷我有声源（免登录直链库）、免费源聚合（Mitu/Audius/Jamendo）、BT 兜底
	// 并行不阻塞。任一源失败只影响自己那一块，绝不让整个搜索报错。
	var kwItems []DlKwItem
	var btItems []DlItem
	var freeItems []dlMusicFreeItem
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		defer func() { recover() }()
		ctx2, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		list, err := dlKwSearch(ctx2, q, page)
		if err == nil {
			kwItems = list
		}
	}()
	go func() {
		defer wg.Done()
		defer func() { recover() }()
		// Mitu 需逐条解析直链，预算放宽到 15s；单源失败由其自身兜住
		ctx2, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		freeItems = dlAllFreeSearch(ctx2, q, page)
	}()
	go func() {
		defer wg.Done()
		defer func() { recover() }()
		if page == 1 {
			btItems = dlMusicBTSearch(r.Context(), q)
		}
	}()
	wg.Wait()
	cfg := loadDlConfig()
	resp := map[string]any{
		"items": items,
		"count": count,
		"page":  page,
		"dir":   dlMusMusicDir(cfg),
		"kw":    kwItems,
		"free":  freeItems,
		"bt":    btItems,
		"q":     q,
	}
	dlSearchLastSave("music", resp) // 留存最近一次搜索，重开应用可恢复
	ok(w, resp)
}

// dlMusicBTSearch 音乐 BT 兜底搜索：TPB 音频区 + Nyaa 音频类目
func dlMusicBTSearch(ctx context.Context, kw string) []DlItem {
	var out []DlItem
	var mu sync.Mutex
	var wg sync.WaitGroup
	run := func(f func(context.Context, string) ([]DlItem, error)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { recover() }()
			ctx2, cancel := context.WithTimeout(ctx, 8*time.Second)
			defer cancel()
			items, err := f(ctx2, kw)
			if err != nil || len(items) == 0 {
				return
			}
			mu.Lock()
			out = append(out, items...)
			mu.Unlock()
		}()
	}
	run(dlSrcTpbAudio)
	run(dlSrcNyaaAudio)
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(9 * time.Second):
	}
	out = dlDedup(out)
	sort.Slice(out, func(a, b int) bool { return out[a].Seeds > out[b].Seeds })
	if len(out) > 20 {
		out = out[:20]
	}
	return out
}

// parseUint 正整数
func parseUint(s string) (int, error) {
	s = strings.TrimSpace(s)
	v, err := strconv.Atoi(s)
	if err != nil || v < 0 {
		return 0, err
	}
	return v, nil
}

// handleDlMusicStart POST /api/dlmusic/start
func (s *Server) handleDlMusicStart(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		fail(w, 400, "读取请求失败")
		return
	}
	var in struct {
		Source string `json:"source"` // 空默认 netease；kuwo 走酷我协议；mitu/audius/jamendo/direct 走直链
		ID     int64  `json:"id"`
		Rid    string `json:"rid"` // 酷我 MUSIC_xxx
		URL    string `json:"url"` // 免费源的完整音频直链
		Name   string `json:"name"`
		Artist string `json:"artist"`
	}
	if json.Unmarshal(body, &in) != nil || strings.TrimSpace(in.Name) == "" {
		fail(w, 400, "缺少歌曲信息")
		return
	}
	var req dlMusReq
	switch in.Source {
	case "kuwo":
		rid := strings.TrimSpace(in.Rid)
		if !strings.HasPrefix(rid, "MUSIC_") || strings.TrimPrefix(rid, "MUSIC_") == "" {
			fail(w, 400, "缺少酷我曲目标识")
			return
		}
		req = dlMusReq{Source: "kuwo", Kw: DlKwItem{Rid: rid, Name: in.Name, Artist: in.Artist}, Name: in.Name, Artist: in.Artist}
	case "mitu", "audius", "jamendo", "direct":
		// 免费源在前端已拿到可用直链，直接按直链建任务（复用断点续传/暂停/取消）
		u := strings.TrimSpace(in.URL)
		if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			fail(w, 400, "缺少有效的音频直链")
			return
		}
		req = dlMusReq{
			Source: "direct", URL: u,
			Kw:   DlKwItem{Name: in.Name, Artist: in.Artist},
			Name: in.Name, Artist: in.Artist,
		}
	default:
		if in.ID <= 0 {
			fail(w, 400, "缺少歌曲信息")
			return
		}
		req = dlMusReq{Source: "netease", SongID: in.ID, Name: in.Name, Artist: in.Artist}
	}
	cfg := loadDlConfig()
	st, dup, err := dlMusStartDedup(cfg, req)
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	msg := "已加入下载列表"
	if dup {
		msg = "该歌曲已在下载列表中，无需重复添加"
	}
	dlPersistTouch()
	ok(w, map[string]any{"task": st, "msg": msg, "dup": dup})
}

// handleDlMusicAlbum POST /api/dlmusic/album
// 全量下载：albumId → 后台逐首选最佳源并加入音乐任务队列
func (s *Server) handleDlMusicAlbum(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 16<<10))
	if err != nil {
		fail(w, 400, "读取请求失败")
		return
	}
	var in struct {
		AlbumID   int64  `json:"albumId"`
		AlbumName string `json:"albumName"`
		Artist    string `json:"artist"`
	}
	if json.Unmarshal(body, &in) != nil || in.AlbumID <= 0 {
		fail(w, 400, "缺少专辑信息")
		return
	}
	cfg := loadDlConfig()
	// 整张专辑要逐首选源+探测（专辑曲目多时远超 90s，v1.3.141 起放宽到 5 分钟）
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	res, err := dlMusAlbumDownload(ctx, cfg, in.AlbumID, strings.TrimSpace(in.AlbumName), strings.TrimSpace(in.Artist))
	if err != nil {
		fail(w, 502, "专辑下载失败："+err.Error())
		return
	}
	dlPersistTouch()
	ok(w, res)
}

// handleDlMusicTasks GET /api/dlmusic/tasks（数据源同一视图，music 过滤）
func (s *Server) handleDlMusicTasks(w http.ResponseWriter, r *http.Request) {
	var tasks []DlTaskView
	running := false
	for _, t := range dlUnifiedTasks() {
		if t.Type != "music" {
			continue
		}
		switch t.Status {
		case "running", "downloading":
			running = true
		}
		tasks = append(tasks, t)
	}
	ok(w, map[string]any{"tasks": tasks, "running": running})
}

// handleDlMusicCancel POST /api/dlmusic/cancel?id=
func (s *Server) handleDlMusicCancel(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		fail(w, 400, "缺少任务 id")
		return
	}
	dlMusCancel(id)
	dlPersistTouch()
	ok(w, nil)
}

// dlMusRemove 移除音乐终态任务（与 DlTaskView 状态对齐）
// dlMusRemoveWithFiles 移除音乐任务，deleteFiles=true 时同时删除已下载的 mp3 与 .part。
// 返回被删除的文件数量。
func dlMusRemoveWithFiles(id string, deleteFiles bool) (int, error) {
	dlMusInit()
	dlMusStore.mu.Lock()
	t, ok0 := dlMusStore.tasks[id]
	if ok0 && (t.Status == "running" || t.Status == "paused") {
		dlMusStore.mu.Unlock()
		return 0, fmt.Errorf("任务仍在运行，请先停止")
	}
	var paths []string
	if ok0 && deleteFiles && t.Path != "" {
		paths = append(paths, t.Path, t.Path+".part")
	}
	if ok0 {
		delete(dlMusStore.tasks, id)
	}
	dlMusStore.mu.Unlock()
	n := 0
	for _, p := range paths {
		fi, err := os.Lstat(p)
		if err != nil || fi.IsDir() || !fi.Mode().IsRegular() {
			continue
		}
		if os.Remove(p) == nil {
			n++
		}
	}
	return n, nil
}

// dlMusClearDone 清除音乐已完成任务
func dlMusClearDone() int {
	dlMusInit()
	dlMusStore.mu.Lock()
	defer dlMusStore.mu.Unlock()
	n := 0
	for id, t := range dlMusStore.tasks {
		if t.Status == "ok" {
			delete(dlMusStore.tasks, id)
			delete(dlMusStore.canc, id)
			n++
		}
	}
	return n
}

// dlMusClearAll 清空音乐任务（运行中/暂停中先取消）
func dlMusClearAll() int {
	dlMusInit()
	for _, t := range dlMusTaskList() {
		if t.Status == "running" || t.Status == "paused" {
			dlMusCancel(t.ID)
		}
	}
	dlMusStore.mu.Lock()
	defer dlMusStore.mu.Unlock()
	n := len(dlMusStore.tasks)
	dlMusStore.tasks = map[string]*DlMusicTask{}
	dlMusStore.canc = map[string]context.CancelFunc{}
	dlMusStore.order = nil
	return n
}
