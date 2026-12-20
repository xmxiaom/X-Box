package main

// 歌词整理执行器：扫描文件夹里的歌曲，为每首挑选最合适的歌词并落盘。

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// lyricCollectForSong 为一首歌收集所有歌词候选（内嵌标签 / 同目录歌词文件 / 联网）。
func lyricCollectForSong(songPath string, allLyricFiles []string, online bool) []lyricCandidate {
	var cands []lyricCandidate
	songDir := filepath.Dir(songPath)
	base := lyricBaseName(songPath)
	title, artist := splitArtistTitle(base)

	// 1) 内嵌歌词标签
	if meta, err := ReadMediaMeta(songPath); err == nil && strings.TrimSpace(meta.Lyrics) != "" {
		c := lyricCandidate{Text: strings.TrimSpace(meta.Lyrics), Source: "tag"}
		// 内嵌歌词本身就来自这首歌，给满分匹配；仍需打分以参与排序
		scoreCandidate(&c, title, artist)
		cands = append(cands, c)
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
		c := lyricCandidate{Text: text, Path: p, Source: "file"}
		scoreCandidate(&c, title, artist)
		// 跨目录的额外降权（同名歌词在别的子文件夹里可能是另一首歌）
		if !strings.EqualFold(filepath.Dir(p), songDir) {
			c.Score *= 0.8
		}
		cands = append(cands, c)
	}

	// 3) 联网匹配：用歌曲标签或文件名推断歌手/歌名
	if online {
		meta, _ := ReadMediaMeta(songPath)
		at, ti := meta.Artist, meta.Title
		if strings.TrimSpace(ti) == "" {
			ti = title
		}
		if strings.TrimSpace(at) == "" {
			at = artist
		}
		if strings.TrimSpace(ti) != "" && strings.TrimSpace(at) != "" {
			// 带上本地时长：同名不同曲（翻唱/同名歌）靠时长把关，避免配错歌词
			if text := fetchLyricsForDur(at, ti, meta.Duration); strings.TrimSpace(text) != "" {
				c := lyricCandidate{Text: strings.TrimSpace(text), Source: "online"}
				scoreCandidate(&c, ti, at)
				cands = append(cands, c)
			}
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
			// 目标歌词已存在时也算「已就绪」，预览里应如实展示选中结果而不是报 0
			it.NeedWrite = true
			if b, err := os.ReadFile(it.ChosenLRC); err == nil && strings.TrimSpace(string(b)) == strings.TrimSpace(best.Text) {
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
		"note":    "歌词整理：从内嵌标签 / 已有歌词文件 / 联网匹配中，按歌名歌手匹配度与歌词质量为每首歌挑一个最合适的歌词；每首歌只保留一个歌词，多余歌词文件将被删除。",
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
		// 写最终歌词文件（同名 .lrc）
		final := lyricFinalName(p)
		if err := os.WriteFile(final, []byte(formatLyricsToLRC(best.Text)), 0o644); err != nil {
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
		mediaLog(id, fmt.Sprintf("· %s：选用%s歌词（评分 %.0f%%）→ %s",
			filepath.Base(p), map[string]string{"tag": "内嵌", "file": "文件", "online": "联网"}[best.Source],
			best.Score*100, filepath.Base(final)))
		setMediaState(id, func(st *MediaState) { st.Done = i + 1; st.Tagged++ })
		done++
	}

	summary := fmt.Sprintf("歌词整理完成：%d 首，写入 %d 个歌词，删除多余歌词 %d 个，跳过 %d，失败 %d，耗时 %s",
		done, written, backed, skipped, failed, lyricDuration(start))
	mediaLog(id, summary)
	finishMediaTask(id, start, failed == 0, summary)
}
