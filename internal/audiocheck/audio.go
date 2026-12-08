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
	return reader, format(bytes), nil
}

func format(bytes []byte) string {
	switch {
	case len(bytes) >= 10 && string(bytes[:3]) == "ID3" && bytes[3] >= 2 && bytes[3] <= 4:
		return "mp3"
	case len(bytes) >= 8 && string(bytes[:4]) == "fLaC":
		return "flac"
	case len(bytes) >= 12 && string(bytes[4:8]) == "ftyp":
		return "m4a"
	case len(bytes) >= 4 && bytes[0] == 0xff && bytes[1]&0xe0 == 0xe0 &&
		bytes[1]&0x18 != 0x08 && bytes[1]&0x06 != 0 && bytes[2]>>4 != 15 && bytes[2]&0x0c != 0x0c:
		return "mp3"
	default:
		return ""
	}
}
