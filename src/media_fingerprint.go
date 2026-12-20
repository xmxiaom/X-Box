package main

// 本地音频指纹（零依赖、纯标准库、无需任何 API）。
//
// 用途：**仅识别同一份音频数据的副本**（复制/改名/改标签，音频字节完全一致），
// 用于给标签丢失或明显损坏的副本提供完整可信的元数据。
// 不做跨来源听歌识曲（重编码/不同码率后音频字节不同，指纹不同；那需要解码+频谱，
// 项目红线是零第三方依赖且 NAS 上不能装外部程序，故不引入）。
//
// 关键教训（v1.3.137 修复）：早先版本只把帧头的 2 个字节（版本/层/码率/采样率位）
// 写进哈希。同码率 CBR 的 MP3 每帧帧头完全相同 → 所有歌指纹相同 → 误判为"同一首"，
// 导致整目录歌曲都被改成同一首歌名。现在哈希的是**音频载荷字节**（头/中/尾采样），
// 不同歌曲必然不同，同一音频的不同标签副本才相同。

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
)

// audioFingerprint 音频指纹
type audioFingerprint struct {
	Hash   string  `json:"hash"`
	Frames int     `json:"frames"` // 扫描到的帧数（用于确认是 MP3）
	Dur    float64 `json:"dur"`
}

// mp3FrameFingerprint 生成 MP3 音频内容指纹：
// 跳过 ID3v2 标签后，采样音频数据 头/中/尾 各 256KB 的原始字节做 SHA-256。
// 同一音频的不同标签/文件名副本：音频字节相同 → 指纹相同；
// 不同歌曲：即使码率/帧头完全相同，载荷字节不同 → 指纹不同。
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

	// 定位音频数据起点（跳过 ID3v2；长度是 synchsafe 整数，须先组合再 +10）
	audioStart := int64(0)
	head := make([]byte, 10)
	if n, _ := f.ReadAt(head, 0); n == 10 && string(head[:3]) == "ID3" {
		sz := int64(head[6])<<21 | int64(head[7])<<14 | int64(head[8])<<7 | int64(head[9])
		if sz > 0 && 10+sz < st.Size() {
			audioStart = 10 + sz
		}
	}
	end := st.Size()
	// 末尾可能带 ID3v1（128 字节 TAG），不计入音频数据
	if end-audioStart > 1024 {
		tail := make([]byte, 3)
		if n, _ := f.ReadAt(tail, end-128); n == 3 && string(tail) == "TAG" {
			end -= 128
		}
	}
	audioLen := end - audioStart
	if audioLen < 1024 {
		return out, false
	}

	// 确认是有效 MP3：扫描前 256KB 统计帧数（至少 20 帧）
	scanLen := int64(256 << 10)
	if scanLen > audioLen {
		scanLen = audioLen
	}
	scan := make([]byte, scanLen)
	nScan, _ := f.ReadAt(scan, audioStart)
	pos := 0
	for pos+4 <= nScan && pos < 64<<10 {
		if scan[pos] == 0xFF && scan[pos+1]&0xE0 == 0xE0 {
			if sr, br, samples := mp3FrameInfo(scan[pos : pos+4]); sr > 0 && br > 0 && samples > 0 {
				break
			}
		}
		pos++
	}
	frames := 0
	p := pos
	for p+4 <= nScan && frames < 640 {
		sr, br, samples := mp3FrameInfo(scan[p : p+4])
		if sr == 0 || br == 0 || samples == 0 {
			break
		}
		fl := int64(samples/8) * int64(br) / int64(sr)
		if fl <= 0 || p+int(fl) > nScan {
			break
		}
		frames++
		p += int(fl)
	}
	if frames < 20 {
		return out, false
	}

	// 内容哈希：音频总长 + 音频数据头/中/尾三段原始字节
	h := sha256.New()
	var lb [8]byte
	binary.BigEndian.PutUint64(lb[:], uint64(audioLen))
	h.Write(lb[:])
	const seg = 256 << 10
	var offs []int64
	if audioLen <= 2*seg {
		offs = []int64{audioStart}
	} else {
		offs = []int64{audioStart, audioStart + (audioLen-seg)/2, audioStart + audioLen - seg}
	}
	buf := make([]byte, seg)
	for _, off := range offs {
		if off < audioStart {
			off = audioStart
		}
		want := int64(seg)
		if off+want > end {
			want = end - off
		}
		if want <= 0 {
			continue
		}
		nr, _ := f.ReadAt(buf[:want], off)
		if nr > 0 {
			h.Write(buf[:nr])
		}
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
