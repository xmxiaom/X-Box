package main

// 构建本地指纹索引：扫描任务目录，把「标签可信」的歌曲指纹记下来，
// 用于给同音频但歌名被改坏的副本提供可靠元数据。

import (
	"path/filepath"
	"strings"
)

// buildFingerprintHints 从目录内扫描音频，建立 指纹→可信元数据 索引。
// 只收录标签完整的歌曲（歌名+歌手都有，且歌名不是整条文件名），
// 避免把错误标签传播到其它副本。
func buildFingerprintHints(files []string, excludes []string, onScan func(int)) map[string]MediaMeta {
	out := map[string]MediaMeta{}
	exSet := map[string]bool{}
	for _, e := range excludes {
		exSet[strings.ToLower(strings.TrimSpace(e))] = true
	}
	for i, p := range files {
		if onScan != nil && i%50 == 0 {
			onScan(i)
		}
		base := strings.ToLower(filepath.Base(p))
		skip := false
		for e := range exSet {
			if e != "" && strings.Contains(base, e) {
				skip = true
				break
			}
		}
		if skip {
			continue
		}
		meta, err := ReadMediaMeta(p)
		if err != nil || strings.TrimSpace(meta.Title) == "" || strings.TrimSpace(meta.Artist) == "" {
			continue
		}
		// 歌名不能是整条文件名（那说明标签未填，不可信）
		nameNoExt := strings.TrimSuffix(filepath.Base(p), filepath.Ext(p))
		if similarity(meta.Title, nameNoExt) > 0.92 {
			continue
		}
		fp, ok := fingerprintOf(p)
		if !ok {
			continue
		}
		key := audioFingerprintDigest(fp)
		if key == "" {
			continue
		}
		if _, exists := out[key]; !exists {
			out[key] = meta // 第一首可信的为准
		}
	}
	return out
}

// hintByAudio 用当前文件的指纹查可信元数据
func hintByAudio(hints map[string]MediaMeta, path string) (MediaMeta, bool) {
	if len(hints) == 0 {
		return MediaMeta{}, false
	}
	fp, ok := fingerprintOf(path)
	if !ok {
		return MediaMeta{}, false
	}
	m, found := hints[audioFingerprintDigest(fp)]
	return m, found
}
