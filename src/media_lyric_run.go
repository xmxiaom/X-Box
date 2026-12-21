package main

// 歌词整理执行器：扫描文件夹里的歌曲，为每首挑选最合适的歌词并落盘。

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// lyricCollectForSong 为一首歌收集所有歌词候选（内嵌标签 / 同目录歌词文件 / 联网多源）。
//
// v1.3.142 重构：联网部分从「单源串行兜底」改为「多源并发聚合」。
// 原来只调 fetchLyricsFor（lyrics.ovh 优先），而 lyrics.ovh 对中文歌几乎全部 404
// （实测晴天/生如夏花/十年/崇拜全取不到）→ 表现就是「歌词整理 0 匹配」。
// 现在并发向 lrclib / 网易云 / 酷我 / lyrics.ovh 取词，各源结果都过
// 「歌名+歌手+时长」校验后作为独立候选参与评分，由质量决定最终采用哪一个。
func lyricCollectForSong(songPath string, allLyricFiles []string, online bool) []lyricCandidate {
	var cands []lyricCandidate
	songDir := filepath.Dir(songPath)
	base := lyricBaseName(songPath)
	title, artist := splitArtistTitle(base)

	// 读一次元数据（内嵌歌词 + 标签 + 时长都要用）
	meta, _ := ReadMediaMeta(songPath)
	// 标签比文件名更权威（整理过的库文件名可能被改过），优先用标签
	if t := strings.TrimSpace(meta.Title); t != "" {
		title = t
	}
	if a := strings.TrimSpace(meta.Artist); a != "" {
		artist = a
	}

	// 1) 内嵌歌词标签
	if text := strings.TrimSpace(meta.Lyrics); text != "" {
		text = lyricStripMetaLines(text)
		if strings.TrimSpace(text) != "" {
			c := lyricCandidate{Text: text, Source: "tag"}
			scoreCandidate(&c, title, artist)
			cands = append(cands, c)
		}
	}

	// 2) 歌词文件：优先同目录（避免跨子目录误配），按匹配度由评分函数判定
	for _, p := range allLyricFiles {
		if !strings.EqualFold(filepath.Dir(p), songDir) {
			// 递归任务里允许子目录歌词，但大幅降权（评分里靠路径距离体现）
			rel, err := filepath.Rel(songDir, p)
			if err != nil || strings.HasPrefix(rel, "..") {
				continue
			}
		}
		b, err := os.ReadFile(p)
		if err != nil || len(b) > 1<<20 { // 1MB 上限，防异常文件
			continue
		}
		text := strings.TrimSpace(string(b))
		if text == "" {
			continue
		}
		text = lyricStripMetaLines(text)
		if strings.TrimSpace(text) == "" {
			continue
		}
		c := lyricCandidate{Text: text, Path: p, Source: "file"}
		scoreCandidate(&c, title, artist)
		// 跨目录的额外降权（同名歌词在别的子文件夹里可能是另一首歌）
		if !strings.EqualFold(filepath.Dir(p), songDir) {
			c.Score *= 0.8
		}
		cands = append(cands, c)
	}

	// 3) 联网多源聚合：用歌曲标签（或文件名推断）的歌手/歌名 + 本地时长去校验
	if online && strings.TrimSpace(title) != "" {
		for _, r := range lyricFetchAll(artist, title, meta.Duration) {
			c := lyricCandidate{Text: r.Text, Source: r.Source}
			scoreCandidate(&c, title, artist)
			cands = append(cands, c)
		}
	}

	return cands
}

// countNeedWrite 统计预览里需要写入歌词的歌曲数
func countNeedWrite(items []lyricPlanItem) int {
	n := 0
	for _, it := range items {
		if it.NeedWrite {
			n++
		}
	}
	return n
}

// previewLyricTask 生成歌词整理预览（dry run，不动文件）
func previewLyricTask(t MediaTask, limit int) (map[string]any, error) {
	files, err := collectMediaFiles(t.Dir, "audio", t.Recursive, parseMediaExcludes(t.Exclude), nil)
	if err != nil {
		return nil, err
	}
	lyricFiles, err := collectLyricFiles(t.Dir, t.Recursive)
	if err != nil {
		return nil, err
	}
	items := make([]lyricPlanItem, 0, len(files))
	changed := 0
	// 预览也按任务配置联网（否则用户开了联网却看到 0，误以为功能坏了）；
	// 但限制联网首数，避免大目录预览等太久。
	onlinePreviewLeft := 30
	for i, p := range files {
		if limit > 0 && i >= limit {
			break
		}
		base := lyricBaseName(p)
		title, artist := splitArtistTitle(base)
		useOnline := t.Online && onlinePreviewLeft > 0
		if useOnline {
			onlinePreviewLeft--
		}
		cands := lyricCollectForSong(p, lyricFiles, useOnline)
		best := pickBestLyric(cands)
		it := lyricPlanItem{Song: filepath.Base(p), Path: p, Title: title, Artist: artist, Candidates: len(cands)}
		if best != nil {
			it.Chosen = best.Source
			it.Score = best.Score
			it.ChosenLRC = lyricFinalName(p)
			it.Synced = lyricCountTimestamps(best.Text) >= 3
			// 目标歌词已存在时也算「已就绪」，预览里应如实展示选中结果而不是报 0
			it.NeedWrite = true
			if b, err := os.ReadFile(it.ChosenLRC); err == nil &&
				strings.TrimSpace(string(b)) == strings.TrimSpace(formatLyricsToLRC(best.Text)) {
				it.NeedWrite = false // 内容已一致，无需重写
			}
			changed++
			// 计算将删除的多余歌词数
			for _, lf := range lyricFiles {
				if !strings.EqualFold(filepath.Dir(lf), filepath.Dir(p)) {
					continue
				}
				if strings.EqualFold(lf, it.ChosenLRC) {
					continue
				}
				lb, nb := lyricNormalize(lyricBaseName(lf)), lyricNormalize(lyricBaseName(p))
				if lb == nb || strings.Contains(lb, nb) || strings.Contains(nb, lb) {
					it.Removed++
				}
			}
		}
		items = append(items, it)
	}
	return map[string]any{
		"items":   items,
		"total":   len(files),
		"changed": changed, // 找到合适歌词的歌曲数（前端按歌词语义展示）
		"write":   countNeedWrite(items),
		"note":    "歌词整理：并发向酷狗、网易云、酷我、咪咕、lrclib、lyrics.ovh 六个源取词，每首歌按「歌名+歌手+时长」三重校验挑选最匹配的歌词，优先带时间轴的版本；歌词文件名与歌曲文件名一致（仅后缀为 .lrc），多余歌词文件会被删除。",
	}, nil
}

// runLyricTask 执行歌词整理（异步），复用 mediaStore 的状态/取消/日志机制。
func runLyricTask(t MediaTask) {
	id := t.ID
	start := time.Now()
	setMediaState(id, func(st *MediaState) {
		*st = MediaState{Running: true, Phase: "scan", LastAt: start, Logs: []string{}}
	})
	mediaLog(id, "开始扫描歌词：\""+t.Dir+"\"")

	cancel := make(chan struct{})
	mediaStore.mu.Lock()
	if mediaStore.cancel == nil {
		mediaStore.cancel = map[string]chan struct{}{}
	}
	mediaStore.cancel[id] = cancel
	mediaStore.mu.Unlock()

	files, err := collectMediaFiles(t.Dir, "audio", t.Recursive, parseMediaExcludes(t.Exclude), func(n int) {
		setMediaState(id, func(st *MediaState) { st.Scanned = n })
	})
	if err != nil {
		finishMediaTask(id, start, false, "扫描歌曲失败："+err.Error())
		return
	}
	setMediaState(id, func(st *MediaState) {
		st.Phase = "apply"
		st.Scanned = len(files)
		st.Total = len(files)
	})
	lyricFiles, _ := collectLyricFiles(t.Dir, t.Recursive)
	mediaLog(id, fmt.Sprintf("发现 %d 首歌、%d 个歌词文件", len(files), len(lyricFiles)))

	var done, written, backed, failed, skipped int
	for i, p := range files {
		select {
		case <-cancel:
			mediaLog(id, "已手动停止（已写歌词的不回滚）")
			finishMediaStopped(id, start)
			return
		default:
		}
		setMediaState(id, func(st *MediaState) { st.Current = filepath.Base(p) })

		base := lyricBaseName(p)
		cands := lyricCollectForSong(p, lyricFiles, t.Online)
		best := pickBestLyric(cands)
		if best == nil {
			skipped++
			mediaLog(id, "· "+filepath.Base(p)+"：未找到合适歌词，跳过")
			setMediaState(id, func(st *MediaState) { st.Done = i + 1; st.Skipped++ })
			continue
		}
		// 写最终歌词文件：与歌曲同目录、同主名、.lrc 后缀
		final := lyricFinalName(p)
		// 已有内容完全一致则不重复写（避免无意义 IO 与时间戳变化）
		newText := formatLyricsToLRC(best.Text)
		if old, err := os.ReadFile(final); err == nil && string(old) == newText {
			mediaLog(id, fmt.Sprintf("· %s：歌词已就绪（%s），跳过写入", filepath.Base(p), lyricSourceLabel(best.Source)))
			setMediaState(id, func(st *MediaState) { st.Done = i + 1; st.Tagged++ })
			done++
			continue
		}
		if err := os.WriteFile(final, []byte(newText), 0o644); err != nil {
			failed++
			mediaLog(id, "· "+filepath.Base(p)+"：写歌词失败 "+err.Error())
			setMediaState(id, func(st *MediaState) { st.Done = i + 1; st.Failed++ })
			continue
		}
		written++
		// 把「这首歌对应的旧歌词文件」里除最终文件外的都删除（只删歌词扩展名）
		songDir := filepath.Dir(p)
		var related []string
		for _, lf := range lyricFiles {
			if !strings.EqualFold(filepath.Dir(lf), songDir) {
				continue
			}
			lb := lyricNormalize(lyricBaseName(lf))
			nb := lyricNormalize(base)
			if lb == nb || strings.Contains(lb, nb) || strings.Contains(nb, lb) {
				related = append(related, lf)
			}
		}
		// 最终文件本身若不是 .lrc，也要把旧歌词文件删除
		keep := ""
		for _, lf := range related {
			if strings.EqualFold(lf, final) {
				keep = lf
			}
		}
		backed += removeExcessLyrics(related, keep, base)
		syncedTag := ""
		if lyricCountTimestamps(best.Text) >= 3 {
			syncedTag = "，带时间轴"
		}
		mediaLog(id, fmt.Sprintf("· %s：选用%s歌词（评分 %.0f%%%s）→ %s",
			filepath.Base(p), lyricSourceLabel(best.Source),
			best.Score*100, syncedTag, filepath.Base(final)))
		setMediaState(id, func(st *MediaState) { st.Done = i + 1; st.Tagged++ })
		done++
	}

	summary := fmt.Sprintf("歌词整理完成：%d 首，写入 %d 个歌词，删除多余歌词 %d 个，跳过 %d，失败 %d，耗时 %s",
		done, written, backed, skipped, failed, lyricDuration(start))
	mediaLog(id, summary)
	finishMediaTask(id, start, failed == 0, summary)
}
