package audiocheck

import (
	"bufio"
	"io"
)

// ReadPrefix 只缓冲一小段并保留字节给后续写盘，不能把错误页或空响应当成音频。
func ReadPrefix(body io.Reader) (*bufio.Reader, string, error) {
	reader := bufio.NewReaderSize(body, 512)
	bytes, err := reader.Peek(12)
	if err != nil && err != io.EOF {
		return reader, "", err
	}
	return reader, DetectFormat(bytes), nil
}

// DetectFormat 用文件头魔数识别音频容器，识别不了就返回空字符串。
// 扩展名、Content-Type 和 URL 后缀都不能证明响应是音频。
func DetectFormat(head []byte) string {
	switch {
	case len(head) >= 10 && string(head[:3]) == "ID3" && head[3] >= 2 && head[3] <= 4:
		return "mp3"
	case len(head) >= 4 && string(head[:4]) == "fLaC":
		return "flac"
	case len(head) >= 12 && string(head[4:8]) == "ftyp":
		return "m4a"
	case len(head) >= 4 && string(head[:4]) == "OggS":
		return "ogg"
	case len(head) >= 12 && string(head[:4]) == "RIFF" && string(head[8:12]) == "WAVE":
		return "wav"
	case len(head) >= 4 && head[0] == 0x1a && head[1] == 0x45 && head[2] == 0xdf && head[3] == 0xa3:
		return "webm"
	case len(head) >= 3 && head[0] == 0xff && head[1]&0xe0 == 0xe0 && head[1]&0x06 != 0 &&
		head[1]&0x18 != 0x08 && head[2]>>4 != 15 && head[2]&0x0c != 0x0c:
		return "mp3"
	case len(head) >= 7 && head[0] == 0xff && head[1]&0xf6 == 0xf0:
		// ADTS：sync 0xFFF + layer 固定为 0，用于识别裸 AAC 流
		return "aac"
	default:
		return ""
	}
}

// LooksLikeAudio 判断响应是否像可播放音频；加密容器与错误页都会返回 false。
func LooksLikeAudio(head []byte) bool {
	return DetectFormat(head) != ""
}
