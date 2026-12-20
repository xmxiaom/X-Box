package main

// 歌词整理（v1.3.131）
//
// 目标：给一个文件夹，自动为里面每首歌整理出「唯一、最合适」的歌词文件。
//
// 候选来源（按优先级打分，不按先后硬取）：
//   1) 歌曲内嵌歌词标签（ID3 USLT / MP4 ©lyr / Vorbis LYRIC）
//   2) 已存在的 .lrc / .txt 歌词文件（同名、含歌手名、近似名都算）
//   3) 联网匹配（lyrics.ovh，用歌曲标签或文件名推断歌手/歌名）
//
// 选优规则：歌名/歌手与歌词文件名匹配度 + 歌词本身质量（LRC 时间戳、行数、
// 长度、是否像歌词）+ 来源权重。每个候选打分后取最高分，其余歌词文件
// 改名为 .lrc.bak 保留（红线：绝不删除用户文件）。
//
// 输出：与歌曲同目录、与歌曲同主名的 <歌名 - 歌手>.lrc（已有正确命名则保留）。

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// lyricCandidate 一个歌词候选
type lyricCandidate struct {
	Text    string  // 歌词正文
	Path    string  // 来源文件（空=内嵌/联网）
	Source  string  // tag / file / online
	Score   float64 // 综合评分
	Reasons []string
}

// lyricPlanItem 一首歌的整理计划
type lyricPlanItem struct {
	Song      string `json:"song"`
	Path      string `json:"path"`
	Title     string `json:"title,omitempty"`
	Artist    string `json:"artist,omitempty"`
	Chosen    string `json:"chosen,omitempty"`    // 选中的来源描述
	ChosenLRC string `json:"chosenLrc,omitempty"` // 最终歌词文件路径
	Candidates int   `json:"candidates,omitempty"`
	Score     float64 `json:"score,omitempty"`
	Skipped   int    `json:"skipped,omitempty"`   // 被改名保留的旧歌词数
	Changed   bool   `json:"changed,omitempty"`
	Err       string `json:"err,omitempty"`
}

// 常见噪音词：文件名里出现但不属于歌名的部分
var lyricNoiseWords = []string{
	"官方", "official", "mv", "mtv", "live", "现场版", "演唱会", "现场",
	"高清", "1080p", "720p", "4k", "hd", "完整版", "剪辑版", "纯音乐",
	"伴奏", "inst", "karaoke", "卡拉ok", "字幕", "中字", "双语", "歌词",
	"新歌", "首播", "独家", "无损", "flac", "mp3", "copy", "cue",
}

// lrcTimeRe 匹配 LRC 时间戳 [00:12.34] / [01:23]
var lrcTimeRe = regexp.MustCompile(`\[\d{1,3}:\d{2}(?:[.:]\d{1,3})?\]`)

// lyricBaseName 取文件主名（去扩展名），用于匹配
func lyricBaseName(p string) string {
	s := filepath.Base(p)
	ext := filepath.Ext(s)
	if ext != "" {
		s = strings.TrimSuffix(s, ext)
	}
	return s
}

// lyricNormalize 归一化字符串用于比较：小写、去空格标点、去噪音词
func lyricNormalize(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	// 去括号内容里的噪音（如「(官方MV)」）
	for _, w := range lyricNoiseWords {
		s = strings.ReplaceAll(s, w, "")
	}
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// lyricSimilarity 两个名字相似度（0~1）：包含关系 + 归一化后公共子串长度比
func lyricSimilarity(a, b string) float64 {
	na, nb := lyricNormalize(a), lyricNormalize(b)
	if na == "" || nb == "" {
		return 0
	}
	if na == nb {
		return 1
	}
	// 双向包含：短的完全被长的包含给高分
	if strings.Contains(na, nb) {
		long, short := len(na), len(nb)
		if long == 0 {
			return 0
		}
		return 0.75 + 0.2*float64(short)/float64(long)
	}
	if strings.Contains(nb, na) {
		long, short := len(nb), len(na)
		if long == 0 {
			return 0
		}
		return 0.75 + 0.2*float64(short)/float64(long)
	}
	// 公共前缀比例（应对「歌名 - 歌手 (Live)」这类）
	n := 0
	for i := 0; i < len(na) && i < len(nb); i++ {
		if na[i] != nb[i] {
			break
		}
		n++
	}
	if n == 0 {
		return 0
	}
	return 0.5 * float64(n) / float64(max(len(na), len(nb)))
}

// splitArtistTitle 从「歌名 - 歌手」或「歌手 - 歌名」里拆出两者。
// 用现有目录内重复度不可得时，默认「歌名 - 歌手」（与项目命名模板一致）。
func splitArtistTitle(base string) (title, artist string) {
	base = strings.TrimSpace(base)
	// 优先按常见分隔符拆
	for _, sep := range []string{" - ", " – ", " — ", "_", "-"} {
		if i := strings.Index(base, sep); i > 0 {
			l := strings.TrimSpace(base[:i])
			r := strings.TrimSpace(base[i+len(sep):])
			if l != "" && r != "" {
				// 项目模板是「歌名 - 歌手」：左标题右歌手
				return l, r
			}
		}
	}
	return base, ""
}

// lyricQuality 歌词文本质量评分（0~1）：LRC 时间戳、行数、长度、是否像歌词
func lyricQuality(text string) float64 {
	text = strings.TrimSpace(text)
	if text == "" {
		return 0
	}
	lines := 0
	nonEmpty := 0
	for _, ln := range strings.Split(text, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		lines++
		// 去掉 LRC 时间戳后仍有内容才算歌词行
		stripped := strings.TrimSpace(lrcTimeRe.ReplaceAllString(ln, ""))
		if stripped != "" {
			nonEmpty++
		}
	}
	if lines == 0 {
		return 0
	}
	ts := len(lrcTimeRe.FindAllString(text, -1))
	var score float64
	// 时间戳：有则明显加分（LRC 比纯文本更适合逐行显示）
	if ts >= 3 {
		score += 0.4
	} else if ts > 0 {
		score += 0.2
	}
	// 行数：10~200 行最合理，太少/太多都降权
	switch {
	case nonEmpty >= 10 && nonEmpty <= 200:
		score += 0.35
	case nonEmpty >= 5 && nonEmpty < 10:
		score += 0.2
	case nonEmpty > 200 && nonEmpty <= 400:
		score += 0.2
	default:
		score += 0.05
	}
	// 长度：歌词通常 100~8000 字符
	runeLen := len([]rune(text))
	switch {
	case runeLen >= 100 && runeLen <= 8000:
		score += 0.25
	case runeLen >= 40 && runeLen < 100:
		score += 0.12
	default:
		score += 0.03
	}
	// HTML/明显非歌词降权
	low := strings.ToLower(text)
	if strings.Contains(low, "<html") || strings.Contains(low, "<body") ||
		strings.Contains(low, "lyrics not found") || strings.Contains(low, "歌词未找到") {
		score -= 0.3
	}
	if score < 0 {
		score = 0
	}
	if score > 1 {
		score = 1
	}
	return score
}

// scoreCandidate 综合评分：匹配度*0.5 + 质量*0.4 + 来源*0.1
func scoreCandidate(c *lyricCandidate, title, artist string) {
	var match float64
	if c.Source == "tag" || c.Source == "online" {
		// 内嵌/联网：本来就来自这首歌，匹配度视为满分
		match = 1
	} else {
		base := lyricNormalize(lyricBaseName(c.Path))
		t, a := lyricNormalize(title), lyricNormalize(artist)
		if t == "" {
			match = 0.3
		} else if strings.Contains(base, t) {
			match = 0.9
		} else {
			match = lyricSimilarity(base, title)
		}
		// 文件名里带歌手名再加分
		if a != "" && strings.Contains(base, a) {
			match += 0.08
		}
		if match > 1 {
			match = 1
		}
	}
	quality := lyricQuality(c.Text)
	// 来源优先级：内嵌标签最可信（它就在文件里），其次同名 lrc，联网兜底
	var srcWeight float64
	switch c.Source {
	case "tag":
		srcWeight = 1
	case "file":
		srcWeight = 0.9
	case "online":
		srcWeight = 0.5
	}
	// 本地歌词文件若与歌名毫无关系，直接判为不可用（避免把 random.lrc
	// 安到任意歌曲上）。内嵌/联网来源本来就属于这首歌，不受此限。
	if c.Source == "file" && match < 0.25 {
		c.Text = ""
		c.Score = 0
		return
	}
	c.Score = match*0.5 + quality*0.4 + srcWeight*0.1
	c.Reasons = []string{
		fmt.Sprintf("匹配 %.0f%%", match*100),
		fmt.Sprintf("质量 %.0f%%", quality*100),
		map[string]string{"tag": "内嵌", "file": "文件", "online": "联网"}[c.Source],
	}
}

// collectLyricFiles 在任务目录内收集歌词文件（.lrc/.txt/.ass/.srt 只认 lrc/txt）
func collectLyricFiles(root string, recursive bool) ([]string, error) {
	var out []string
	info, err := os.Stat(root)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("不是目录：%s", root)
	}
	walk := func(dir string) filepath.WalkFunc {
		return func(path string, fi os.FileInfo, err error) error {
			if err != nil {
				return nil
			}
			if fi.IsDir() {
				return nil
			}
			ext := strings.ToLower(filepath.Ext(path))
			if ext == ".lrc" || ext == ".txt" {
				out = append(out, path)
			}
			return nil
		}
	}
	if recursive {
		err = filepath.Walk(root, walk(root))
	} else {
		entries, e := os.ReadDir(root)
		if e != nil {
			return nil, e
		}
		for _, en := range entries {
			if en.IsDir() {
				continue
			}
			ext := strings.ToLower(filepath.Ext(en.Name()))
			if ext == ".lrc" || ext == ".txt" {
				out = append(out, filepath.Join(root, en.Name()))
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// pickBestLyric 从候选里按分数选最佳
func pickBestLyric(cands []lyricCandidate) *lyricCandidate {
	var best *lyricCandidate
	for i := range cands {
		c := cands[i]
		if strings.TrimSpace(c.Text) == "" || c.Score <= 0 {
			continue // 被判为不匹配或空歌词
		}
		if best == nil || c.Score > best.Score {
			best = &cands[i]
		}
	}
	return best
}

// lyricFinalName 生成最终歌词文件名：与歌曲同主名、.lrc 后缀
func lyricFinalName(songPath string) string {
	base := strings.TrimSuffix(filepath.Base(songPath), filepath.Ext(songPath))
	return filepath.Join(filepath.Dir(songPath), base+".lrc")
}

// backupExcessLyrics 把除 keep 之外的歌词文件改名为 .lrc.bak（保留，不删除）
func backupExcessLyrics(files []string, keep, songBase string) int {
	n := 0
	for _, p := range files {
		if keep != "" && strings.EqualFold(p, keep) {
			continue
		}
		// 已是 .bak 的不重复处理
		if strings.HasSuffix(strings.ToLower(p), ".bak") {
			continue
		}
		dst := p + ".bak"
		// 避免覆盖已有 .bak
		for i := 2; ; i++ {
			if _, err := os.Stat(dst); err != nil {
				break
			}
			dst = fmt.Sprintf("%s.bak.%d", p, i)
		}
		if err := os.Rename(p, dst); err == nil {
			n++
		}
	}
	return n
}

// formatLyricsToLRC 把纯文本歌词转成最简单的 LRC（无时间戳，逐行带 [00:00.00] 前缀
// 会误导播放器，因此纯文本保持原样写入 .lrc；只有内嵌的 LRC 原文直接保留）。
func formatLyricsToLRC(text string) string {
	return strings.TrimSpace(text) + "\n"
}

// lyricDuration 记录耗时展示
func lyricDuration(start time.Time) string {
	d := time.Since(start)
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	return fmt.Sprintf("%dm%ds", int(d.Minutes()), int(d.Seconds())%60)
}

// atoiSafe 安全转整数（歌词评分里偶尔用）
func atoiSafe(s string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(s))
	return n
}
