package main

// 音频时长探测（用于在线匹配消歧）：MP3 帧头 / FLAC STREAMINFO / Ogg 首包。
// 只读取文件头部少量字节，不解码整首歌，开销可忽略。

import (
	"io"
	"os"
	"strings"
)

// mp3Bitrates MPEG1 Layer3 比特率表（kbps），索引 [version][layer][bitrateIndex]
var mp3Bitrates = [2][3][16]int{
	{ // MPEG1
		{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0}, // Layer1
		{0, 32, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 384, 0}, // Layer2
		{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0}, // Layer3
	},
	{ // MPEG2/2.5
		{0, 32, 48, 56, 64, 80, 96, 112, 128, 144, 160, 176, 192, 224, 256, 0},
		{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 0},
		{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 0},
	},
}

var mp3SampleRates = [3][3]int{
	{44100, 48000, 32000}, // MPEG1
	{22050, 24000, 16000}, // MPEG2
	{11025, 12000, 8000},  // MPEG2.5
}

// mp3FrameInfo 从 4 字节帧头解析采样率、比特率、每帧样本数
func mp3FrameInfo(b []byte) (sampleRate, bitrate, samples int) {
	if len(b) < 4 || b[0] != 0xFF || (b[1]&0xE0) != 0xE0 {
		return 0, 0, 0
	}
	verBits := (b[1] >> 3) & 0x03 // 3=MPEG1, 2=MPEG2, 0=MPEG2.5
	layerBits := (b[1] >> 1) & 0x03
	if verBits == 1 || layerBits == 0 { // reserved
		return 0, 0, 0
	}
	vi := 0 // MPEG1
	if verBits == 2 {
		vi = 1
	} else if verBits == 0 {
		vi = 1 // MPEG2.5 表同 MPEG2（采样率另取）
	}
	li := 3 - int(layerBits) // 01=Layer3 → li=2, 10=Layer2 → 1, 11=Layer1 → 0
	if li < 0 || li > 2 {
		return 0, 0, 0
	}
	srIdx := int((b[2] >> 2) & 0x03)
	if srIdx == 3 {
		return 0, 0, 0
	}
	sri := 0
	if verBits == 2 {
		sri = 1
	} else if verBits == 0 {
		sri = 2
	}
	sampleRate = mp3SampleRates[sri][srIdx]
	brIdx := int((b[2] >> 4) & 0x0F)
	bitrate = mp3Bitrates[vi][li][brIdx] * 1000
	if li == 2 { // Layer3
		if vi == 0 {
			samples = 1152
		} else {
			samples = 576
		}
	} else {
		samples = 1152
	}
	if sampleRate == 0 || bitrate == 0 {
		return 0, 0, 0
	}
	return
}

// mp3Duration 估算 MP3 时长。CBR：文件大小/比特率；VBR：统计前若干帧的平均帧长。
func mp3Duration(path string) float64 {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() < 1024 {
		return 0
	}
	buf := make([]byte, 256<<10)
	n, _ := f.Read(buf)
	if n < 4 {
		return 0
	}
	// 跳过 ID3v2 标签
	off := 0
	if n >= 10 && string(buf[:3]) == "ID3" {
		size := int(buf[6])<<21 | int(buf[7])<<14 | int(buf[8])<<7 | int(buf[9])
		off = 10 + size
	}
	// 找第一个同步字
	for off+4 <= n && off < 64<<10 {
		if buf[off] == 0xFF && (buf[off+1]&0xE0) == 0xE0 {
			break
		}
		off++
	}
	if off+4 > n {
		return 0
	}
	var totalBytes int64
	var totalSamples int64
	count := 0
	pos := off
	for pos+4 <= n && count < 400 {
		sr, br, samples := mp3FrameInfo(buf[pos : pos+4])
		if sr == 0 || br == 0 {
			break
		}
		frameLen := int64(samples/8) * int64(br) / int64(sr)
		if frameLen <= 0 || int(pos)+int(frameLen) > n {
			break
		}
		totalBytes += frameLen
		totalSamples += int64(samples)
		pos += int(frameLen)
		count++
	}
	if count == 0 {
		return 0
	}
	avgFrame := float64(totalBytes) / float64(count)
	frames := float64(st.Size()-int64(off)) / avgFrame
	dur := frames * float64(totalSamples) / float64(count) / float64(sampleRateOfFirst(buf[off:]))
	if dur <= 0 || dur > 24*3600 {
		return 0
	}
	return dur
}

// sampleRateOfFirst 取首个帧的采样率（mp3Duration 内部用）
func sampleRateOfFirst(b []byte) int {
	sr, _, _ := mp3FrameInfo(b)
	if sr == 0 {
		return 44100
	}
	return sr
}

// flacDuration 从 FLAC STREAMINFO 读总样本数与采样率（块头 4 字节 + 34 字节 STREAMINFO）
func flacDuration(path string) float64 {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	buf := make([]byte, 42)
	n, _ := io.ReadFull(f, buf)
	if n < 42 || string(buf[:4]) != "fLaC" {
		return 0
	}
	// 首个 metadata block header：1 字节 (last/type) + 3 字节长度
	if buf[4]&0x7F != 0 { // type 0 = STREAMINFO
		return 0
	}
	si := buf[8:42]
	// STREAMINFO: minBlock(2) maxBlock(2) minFrame(3) maxFrame(3)
	// 8 bytes: sampleRate(20bit) channels(3) bitsPerSample(5) totalSamples(36)
	b8 := si[10:18]
	bits := uint64(b8[0])<<56 | uint64(b8[1])<<48 | uint64(b8[2])<<40 | uint64(b8[3])<<32 |
		uint64(b8[4])<<24 | uint64(b8[5])<<16 | uint64(b8[6])<<8 | uint64(b8[7])
	sr := int((bits >> 44) & 0xFFFFF)
	total := bits & 0xFFFFFFFFF
	if sr == 0 || total == 0 {
		return 0
	}
	dur := float64(total) / float64(sr)
	if dur > 24*3600 {
		return 0
	}
	return dur
}

// oggDuration 从 Ogg 页读取granule position（最后一页才有总样本数，这里用首包估算不准，返回 0）
func oggDuration(path string) float64 { return 0 }

// detectAudioDuration 按扩展名探测时长（秒）
func detectAudioDuration(path string) float64 {
	ext := strings.ToLower(filepathExt(path))
	switch ext {
	case ".mp3":
		return mp3Duration(path)
	case ".flac":
		return flacDuration(path)
	case ".ogg", ".opus":
		return oggDuration(path)
	}
	return 0
}

// filepathExt 避免额外 import path/filepath 的小包装（复用标准库语义）
func filepathExt(p string) string {
	i := strings.LastIndexByte(p, '.')
	if i < 0 {
		return ""
	}
	return p[i:]
}
