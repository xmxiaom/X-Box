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
// 直接删除（用户明确要求每首歌只保留一个歌词；只删 .lrc/.txt，不碰歌曲）。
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
	Song       string  `json:"song"`
	Path       string  `json:"path"`
	Title      string  `json:"title,omitempty"`
	Artist     string  `json:"artist,omitempty"`
	Chosen     string  `json:"chosen"`              // 选中的来源（tag/file/lrclib/netease/kuwo/ovh），空串=未找到
	ChosenLRC  string  `json:"chosenLrc,omitempty"` // 最终歌词文件路径
	Candidates int     `json:"candidates"`
	Score      float64 `json:"score"`
	Synced     bool    `json:"synced"`    // 选中的歌词是否带时间戳（播放器可逐行滚动）
	NeedWrite  bool    `json:"needWrite"` // 是否需要写入歌词文件（已存在同名歌词且内容一致时为 false）
	Removed    int     `json:"removed"`   // 将删除的多余歌词数
	Err        string  `json:"err,omitempty"`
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

// lyricStripVersionNoise 去掉文件名里的版本/来源标注：
// (Live at ...)/(Cover-...)/(抖音版)/(1)/【...】等，保留核心歌名与歌手。
func lyricStripVersionNoise(s string) string {
	s = stripCollisionSuffix(strings.TrimSpace(s))
	// 括号/方括号标注：只要内容是版本/来源类，就去掉整个括号
	pat := regexp.MustCompile(`[\(\[（【][^\)\]）】]{0,80}[\)\]）】]`)
	s = pat.ReplaceAllStringFunc(s, func(seg string) string {
		low := strings.ToLower(seg)
		for _, kw := range []string{
			"live", "cover", "翻唱", "现场", "演唱会", "抖音", "版", "inst", "伴奏",
			"remix", "mix", "acoustic", "官方", "official", "mv", "hd", "1080p", "720p",
			"中字", "字幕", "无损", "纯音乐", "ktv", "dj", "电音",
		} {
			if strings.Contains(low, strings.ToLower(kw)) {
				return " "
			}
		}
		return seg
	})
	// 末尾的序号 (1)/(2) 已由 stripCollisionSuffix 处理；再清理多余分隔符与空白
	s = regexp.MustCompile(`\s{2,}`).ReplaceAllString(s, " ")
	s = regexp.MustCompile(`^\s*[-_–—]+\s*|\s*[-_–—]+\s*$`).ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

// splitArtistTitle 从文件名拆出歌名与歌手。
// 优先用音频整理里成熟的 parseAudioCandidates（能识别内置歌手库、反序、专辑），
// 再剥掉版本噪音；失败时退回简单分隔拆分。
func splitArtistTitle(base string) (title, artist string) {
	clean := lyricStripVersionNoise(base)
	if clean == "" {
		clean = base
	}
	// 先按「歌名 - 歌手」做简单拆分（与本项目的命名模板一致）：
	// 若右侧命中内置歌手库，就确定是歌手；否则用 parseAudioCandidates 的结果兜底。
	simpleL, simpleR := "", ""
	for _, sep := range []string{" - ", " – ", " — ", "_", "-"} {
		if i := strings.Index(clean, sep); i > 0 {
			l, r := strings.TrimSpace(clean[:i]), strings.TrimSpace(clean[i+len(sep):])
			if l != "" && r != "" {
				simpleL, simpleR = l, r
				break
			}
		}
	}
	if simpleL != "" && (isKnownArtist(simpleR) || !isKnownArtist(simpleL)) {
		return lyricStripVersionNoise(simpleL), lyricStripVersionNoise(simpleR)
	}

	c := parseAudioCandidates(clean, false)
	if c.HasTitle {
		title = strings.TrimSpace(lyricStripVersionNoise(c.Title))
		if title == "" {
			title = c.Title
		}
	}
	if c.HasArtist {
		artist = strings.TrimSpace(lyricStripVersionNoise(c.Artist))
		if artist == "" {
			artist = c.Artist
		}
	}
	if title != "" {
		return title, artist
	}
	if simpleL != "" {
		return lyricStripVersionNoise(simpleL), lyricStripVersionNoise(simpleR)
	}
	return clean, ""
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

// scoreCandidate 综合评分。
//
// 权重设计（v1.3.142 重构）：同步歌词优先 > 质量 > 来源可信度 > 匹配度。
// 之前的版本把「匹配度」权重压到 0.5，导致联网来源（match 恒为 1）稳赢本地文件，
// 而联网结果可能是同名不同曲；现在改为：
//   - 本地文件：匹配度是核心（匹配不上直接判废）
//   - 联网结果：匹配度已由 lyricPickBestMeta 的歌名+歌手+时长三重校验保证，
//     这里主要比「是否有时间戳」和「歌词质量」
func scoreCandidate(c *lyricCandidate, title, artist string) {
	var match float64
	if c.Source == "tag" {
		// 内嵌歌词就在这首歌的文件里，天然属于本曲
		match = 1
	} else if c.Source != "file" {
		// 联网来源：已在取词阶段过「歌名+歌手+时长」校验，视为匹配
		match = 1
	} else {
		base := lyricNormalize(lyricStripVersionNoise(lyricBaseName(c.Path)))
		t, a := lyricNormalize(lyricStripVersionNoise(title)), lyricNormalize(lyricStripVersionNoise(artist))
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
	// 来源权重：内嵌最可信（就是文件自带的），本地同名歌词次之；
	// 联网源按「实测可靠度 + 是否给同步歌词」区分。
	// 排序依据是 v1.3.142 的真实覆盖率测试（酷狗 9/9、网易云中文全、酷我补充）。
	var srcWeight float64
	switch c.Source {
	case "tag":
		srcWeight = 1
	case "file":
		srcWeight = 0.9
	case "kugou":
		srcWeight = 0.85
	case "lrclib":
		srcWeight = 0.8
	case "netease":
		srcWeight = 0.75
	case "kuwo":
		srcWeight = 0.65
	case "migu":
		srcWeight = 0.6
	case "ovh":
		srcWeight = 0.4
	default:
		srcWeight = 0.5
	}
	// 本地歌词文件若与歌名毫无关系，直接判为不可用（避免把 random.lrc
	// 安到任意歌曲上）。内嵌/联网来源本来就属于这首歌，不受此限。
	if c.Source == "file" && match < 0.25 {
		c.Text = ""
		c.Score = 0
		return
	}
	// 同步歌词加成：带时间轴才能在播放器里逐行滚动，用户明确要「最适合的歌词」，
	// 因此同等质量下必须优先选带时间轴的版本。
	syncBonus := 0.0
	if lyricCountTimestamps(c.Text) >= 3 {
		syncBonus = 0.06
	}
	c.Score = match*0.32 + quality*0.37 + srcWeight*0.25 + syncBonus
	if c.Score > 1 {
		c.Score = 1
	}
	c.Reasons = []string{
		fmt.Sprintf("匹配 %.0f%%", match*100),
		fmt.Sprintf("质量 %.0f%%", quality*100),
		lyricSourceLabel(c.Source),
	}
	if syncBonus > 0 {
		c.Reasons = append(c.Reasons, "带时间轴")
	}
}

// lyricSourceLabel 来源中文名（前端展示用）
func lyricSourceLabel(src string) string {
	switch src {
	case "tag":
		return "内嵌"
	case "file":
		return "本地文件"
	case "kugou":
		return "酷狗"
	case "lrclib":
		return "lrclib"
	case "netease":
		return "网易云"
	case "kuwo":
		return "酷我"
	case "migu":
		return "咪咕"
	case "ovh":
		return "lyrics.ovh"
	}
	return src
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

// removeExcessLyrics 删除除 keep 之外的多余歌词文件（每首歌只保留一个歌词）。
// 只删除歌词文件（.lrc/.txt），不碰歌曲与任何其它文件。
func removeExcessLyrics(files []string, keep, songBase string) int {
	n := 0
	for _, p := range files {
		if keep != "" && strings.EqualFold(p, keep) {
			continue
		}
		ext := strings.ToLower(filepath.Ext(p))
		if ext != ".lrc" && ext != ".txt" {
			continue // 安全：只删歌词扩展名
		}
		if err := os.Remove(p); err == nil {
			n++
		}
	}
	return n
}

// formatLyricsToLRC 规范化歌词文本后写入 .lrc。
//
// 重要（v1.3.142）：**不要给纯文本歌词伪造时间戳**。逐行补 [00:00.00] 会让播放器
// 把所有歌词挤在 0 秒处，显示效果比纯文本更差。因此：
//   - 原本带时间轴的（lrclib/网易云/酷我同步歌词）→ 原样保留时间轴；
//   - 纯文本（内嵌非同步歌词 / lyrics.ovh）→ 保持纯文本，播放器会当静态歌词显示。
func formatLyricsToLRC(text string) string {
	t := strings.TrimSpace(text)
	if t == "" {
		return ""
	}
	// 统一换行符，去掉行尾空白（Windows 换行在部分播放器里会多出空行）
	t = strings.ReplaceAll(t, "\r\n", "\n")
	t = strings.ReplaceAll(t, "\r", "\n")
	lines := strings.Split(t, "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \t")
	}
	return strings.TrimSpace(strings.Join(lines, "\n")) + "\n"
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
