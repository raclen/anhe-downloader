package audiocheck

import "testing"

func TestDetectFormatByMagicNumber(t *testing.T) {
	for _, tc := range []struct {
		name string
		head []byte
		want string
	}{
		{"MP3 带 ID3v2.3", []byte("ID3\x03\x00\x00\x00\x00\x00\x00"), "mp3"},
		{"MP3 帧同步", []byte{0xFF, 0xFB, 0x90, 0x64, 0x00, 0x00}, "mp3"},
		{"FLAC", []byte("fLaC\x00\x00\x00\x22"), "flac"},
		{"M4A", []byte("\x00\x00\x00\x20ftypM4A "), "m4a"},
		{"OGG", []byte("OggS\x00\x02\x00\x00"), "ogg"},
		{"WAV", []byte("RIFF\x24\x08\x00\x00WAVEfmt "), "wav"},
		{"WebM", []byte{0x1a, 0x45, 0xdf, 0xa3, 0x01, 0x00}, "webm"},
		{"AAC ADTS", []byte{0xFF, 0xF1, 0x50, 0x80, 0x00, 0x1F, 0xFC}, "aac"},
		{"HTML 错误页", []byte("<html>error</html>"), ""},
		{"JSON 错误", []byte(`{"code":403}`), ""},
		{"空响应", nil, ""},
		// 魔数优先：文件头合法即按该容器处理，加密后缀由下载层在发请求前拦截
		{"后缀可疑但文件头合法", []byte("fLaC\x00\x00\x00\x22audio"), "flac"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := DetectFormat(tc.head); got != tc.want {
				t.Fatalf("DetectFormat(%q) = %q, want %q", tc.head, got, tc.want)
			}
		})
	}
}

func TestLooksLikeAudioRejectsNonAudio(t *testing.T) {
	if LooksLikeAudio([]byte("<html>403 Forbidden</html>")) {
		t.Fatal("错误页不应被判定为音频")
	}
	if !LooksLikeAudio([]byte("fLaC\x00\x00\x00\x22")) {
		t.Fatal("合法 FLAC 文件头应通过")
	}
}
