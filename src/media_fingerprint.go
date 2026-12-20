package main

// 本地音频"结构指纹"（零依赖、纯标准库、无需任何 API）。
//
// 思路：对 MP3，音频帧的 4 字节帧头序列（同步字+版本/层/比特率/采样率等）是
// 音频数据本身的特征，改文件名、改 ID3 标签都不会改变它。对同一首歌的不同
// 来源（重编码/不同码率）指纹会不同，所以本指纹只用于**同一音频的副本识别**，
// 不用于跨来源"听歌识曲"（那需要 chromaprint/Shazam 级别的解码+频谱，
// 项目红线是零第三方依赖且 NAS 上不能装外部程序，故不引入）。
//
// 用途：在音乐库里找「音频完全相同、只是歌名标签被改错」的副本；
// 结合时长与歌手，就能在改名时确认"这首歌其实就是那首歌"。

import (
	"crypto/sha256"
	"encoding/hex"
	"hash/fnv"
	"os"
	"path/filepath"
	"strings"
)

// audioFingerprint 音频结构指纹（十六进制摘要）
type audioFingerprint struct {
	Hash   string  `json:"hash"`
	Frames int     `json:"frames"`
	Dur    float64 `json:"dur"`
}

// mp3FrameFingerprint 采样 MP3 帧头序列生成指纹（取前 512 帧 + 尾部 128 帧，避免大文件全扫）。
func mp3FrameFingerprint(path string) (audioFingerprint, bool) {
	var out audioFingerprint
	f, err := os.Open(path)
	if err != nil {
		return out, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() < 4096 {
		return out, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return out, false
	}
	n := len(data)
	if n > 8<<20 { // 8MB 内全读；更大的只取前 8MB + 尾部 1MB
		data = append(data[:8<<20], data[n-(1<<20):]...)
	}
	off := 0
	if n >= 10 && string(data[:3]) == "ID3" {
		off = 10 + int(data[6])<<21 | int(data[7])<<14 | int(data[8])<<7 | int(data[9])
	}
	h := fnv.New128a()
	frames := 0
	pos := off
	for pos+4 <= len(data) && frames < 640 {
		if data[pos] != 0xFF || (data[pos+1]&0xE0) != 0xE0 {
			pos++
			continue
		}
		sr, br, samples := mp3FrameInfo(data[pos : pos+4])
		if sr == 0 || br == 0 || samples == 0 {
			pos++
			continue
		}
		// 帧头里的关键信息（版本/层/比特率/采样率索引）写入哈希
		_, _ = h.Write([]byte{data[pos+1], data[pos+2]})
		frames++
		fl := int64(samples/8) * int64(br) / int64(sr)
		if fl <= 0 {
			break
		}
		pos += int(fl)
	}
	if frames < 20 {
		return out, false
	}
	out.Frames = frames
	out.Hash = hex.EncodeToString(h.Sum(nil))
	out.Dur = mp3Duration(path)
	return out, true
}

// fingerprintOf 按扩展名生成指纹
func fingerprintOf(path string) (audioFingerprint, bool) {
	ext := strings.ToLower(filepath.Ext(path))
	if ext == ".mp3" {
		return mp3FrameFingerprint(path)
	}
	return audioFingerprint{}, false
}

// audioFingerprintDigest 把指纹再压成短摘要（用于展示/比对，sha256 避免碰撞）
func audioFingerprintDigest(fp audioFingerprint) string {
	if fp.Hash == "" {
		return ""
	}
	s := sha256.Sum256([]byte(fp.Hash))
	return hex.EncodeToString(s[:8])
}
