package main

// 音乐整理「去重」（v1.3.139）：
// 同一首歌的多个重复文件（同一音频的不同命名副本 / 同歌名歌手的重复下载）只保留
// 音质最好的一份，其余删除。判定分外保守，宁可漏删也不误删：
//   1) 音频内容指纹相同（同一份音频数据，只是改名/改标签）；
//   2) 歌名 + 歌手都可信且归一化后相同（不同音质/格式的同一首歌），
//      标签是「未知/Unknown」这类占位值时不用它判重。

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// audioFormatRank 音质格式优先级（无损 > 高压缩 > mp3 > 其他）
func audioFormatRank(p string) int {
	switch strings.ToLower(filepath.Ext(p)) {
	case ".flac", ".wav", ".ape", ".alac", ".aiff", ".aif", ".wv", ".dsf", ".dff", ".tak":
		return 4
	case ".m4a", ".aac", ".ogg", ".opus", ".wma":
		return 3
	case ".mp3":
		return 2
	}
	return 1
}

// dedupeDurSame 两段时长是否属于同一首歌（同曲不同音质副本时长几乎一致）。
// 阈值 2 秒：同曲转码/裁掉首尾静音差异通常在 1 秒内；不同歌几乎不会撞在 2 秒内。
// 任一方时长未知（<=0）一律返回 false —— 不确定就不合并，宁可漏删也不误删。
func dedupeDurSame(a, b float64) bool {
	if a <= 0 || b <= 0 {
		return false
	}
	d := a - b
	if d < 0 {
		d = -d
	}
	return d <= 2.0
}

// audioMetaUsableForDedupe 标签是否可信到可以拿来判定「同一首歌」
func audioMetaUsableForDedupe(title, artist string) (string, bool) {
	t, a := strings.TrimSpace(title), strings.TrimSpace(artist)
	if t == "" || a == "" {
		return "", false
	}
	lt, la := strings.ToLower(t), strings.ToLower(a)
	for _, bad := range []string{"未知", "无标题", "unknown", "untitled", "various artists", "各种艺术家", "群星"} {
		if lt == bad || la == bad {
			return "", false
		}
	}
	if strings.EqualFold(t, a) {
		return "", false // 歌名=歌手通常是没填好
	}
	nt, na := normalizeForCompare(t), normalizeForCompare(a)
	if nt == "" || na == "" {
		return "", false
	}
	return nt + "|" + na, true
}

// dedupeAudioFiles 对音频文件列表去重。
// dry=true 只算不删（预览用）；否则按规则删除多余副本。
// 返回保留下来的文件（原顺序）与成功删除的重复文件。
func dedupeAudioFiles(files []string, dry bool) (kept []string, removed []string) {
	n := len(files)
	if n < 2 {
		return files, nil
	}
	// union-find
	parent := make([]int, n)
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(x int) int {
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	union := func(a, b int) {
		ra, rb := find(a), find(b)
		if ra != rb {
			parent[rb] = ra
		}
	}

	type info struct {
		size    int64
		rank    int
		trusted bool
		hasFP   bool
		dur     float64 // 音频真实时长（秒），0 表示读不到
		title   string
		artist  string
	}
	infos := make([]info, n)
	byFP := map[string]int{}
	byMeta := map[string][]int{}
	for i, p := range files {
		fi, _ := os.Stat(p)
		var sz int64
		if fi != nil {
			sz = fi.Size()
		}
		meta, _ := ReadMediaMeta(p)
		infos[i] = info{size: sz, rank: audioFormatRank(p), dur: meta.Duration}
		infos[i].title, infos[i].artist = meta.Title, meta.Artist
		if key, ok := audioMetaUsableForDedupe(meta.Title, meta.Artist); ok {
			infos[i].trusted = true
			byMeta[key] = append(byMeta[key], i)
		}
		if fp, ok := fingerprintOf(p); ok {
			if dg := audioFingerprintDigest(fp); dg != "" {
				infos[i].hasFP = true
				if prev, exists := byFP[dg]; exists {
					union(prev, i)
				} else {
					byFP[dg] = i
				}
			}
		}
	}
	// 同歌名+歌手：**必须再过一道时长校验**才并组。
	//
	// 教训（v1.3.141）：原实现只比「歌名|歌手」就直接并组删除。一旦标签错乱
	// （例如整目录被错误改写成同一首歌名，或下载了同名不同曲），会把**不同的歌**
	// 当成重复删掉，且不可恢复。音频时长是曲目身份最可靠的本地证据：
	// 同一首歌的不同音质/格式副本时长几乎一致（≤2s），不同歌极少撞车。
	// 任一方读不到时长时按「不确定」处理，不并组（宁可漏删，绝不误删）。
	for _, idxs := range byMeta {
		if len(idxs) < 2 {
			continue
		}
		for a := 0; a < len(idxs); a++ {
			for b := a + 1; b < len(idxs); b++ {
				i, j := idxs[a], idxs[b]
				if !dedupeDurSame(infos[i].dur, infos[j].dur) {
					continue // 时长不一致 → 不是同一首歌，绝不合并
				}
				union(i, j)
			}
		}
	}

	// 每组选保留者：格式音质优先 → 文件更大优先 → 有可信标签优先 → 靠前优先
	groups := map[int][]int{}
	for i := 0; i < n; i++ {
		r := find(i)
		groups[r] = append(groups[r], i)
	}
	drop := map[int]bool{}
	for _, idxs := range groups {
		if len(idxs) < 2 {
			continue
		}
		sort.Slice(idxs, func(a, b int) bool {
			ia, ib := infos[idxs[a]], infos[idxs[b]]
			if ia.rank != ib.rank {
				return ia.rank > ib.rank
			}
			if ia.size != ib.size {
				return ia.size > ib.size
			}
			if ia.trusted != ib.trusted {
				return ia.trusted
			}
			return idxs[a] < idxs[b]
		})
		for _, idx := range idxs[1:] {
			drop[idx] = true
		}
	}
	kept = make([]string, 0, n)
	for i, p := range files {
		if !drop[i] {
			kept = append(kept, p)
			continue
		}
		if dry {
			removed = append(removed, p)
			continue
		}
		if err := os.Remove(p); err == nil {
			removed = append(removed, p)
		} else {
			kept = append(kept, p) // 删除失败则保留，不能丢文件
		}
	}
	return kept, removed
}
