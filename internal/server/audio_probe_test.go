package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

func TestAudioProbeReadsFileHeaderAndUsesRangeTotal(t *testing.T) {
	for _, tc := range []struct {
		name, mime, body, format string
	}{
		{"MP3 标错类型", "text/plain", "ID3\x03\x00\x00\x00\x00\x00\x00audio", "mp3"},
		{"FLAC", "application/octet-stream", "fLaC\x00\x00\x00\x22audio", "flac"},
		{"HTML 假冒音频", "audio/mpeg", "<html>error</html>", ""},
		{"JSON 错误", "application/octet-stream", `{"code":403}`, ""},
		{"空响应", "audio/mpeg", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") != "bytes=0-511" {
					t.Error("探测应请求开头一小段")
				}
				w.Header().Set("Content-Type", tc.mime)
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/1200000", max(0, len(tc.body)-1)))
				w.WriteHeader(http.StatusPartialContent)
				fmt.Fprint(w, tc.body)
			}))
			defer upstream.Close()
			result, err := probeAudio(context.Background(), upstream.Client(), upstream.URL)
			if tc.format == "" {
				if err == nil {
					t.Fatalf("非音频不应通过探测：%+v", result)
				}
				return
			}
			if err != nil || result.Format != tc.format || result.Size != 1200000 {
				t.Fatalf("音频类型或总大小不正确：%+v, %v", result, err)
			}
		})
	}
}

func TestAudioProbeRetriesWithoutRangeAndRejectsForeignOrigin(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		fmt.Fprint(w, "ID3\x03\x00\x00\x00\x00\x00\x00sample")
	}))
	defer upstream.Close()
	result, err := probeAudio(context.Background(), upstream.Client(), upstream.URL)
	if err != nil || result.Format != "mp3" {
		t.Fatalf("普通 GET 兜底失败：%+v, %v", result, err)
	}
	for _, tc := range []struct{ host, origin string }{
		{"127.0.0.1:45678", "https://example.invalid"}, {"example.invalid", ""},
	} {
		req := httptest.NewRequest(http.MethodPost, "http://"+tc.host+"/api/probe-audio", strings.NewReader(`{"url":"https://example.invalid/audio"}`))
		req.Header.Set("Origin", tc.origin)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handleProbeAudio(nil)(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("非本机同源请求应被拒绝：%d", rec.Code)
		}
	}
}

func TestMediaProbeRejectsNonPublicAddressesAndUnsafeURLs(t *testing.T) {
	for _, raw := range []string{"127.0.0.1", "10.0.0.1", "100.64.0.1", "169.254.1.1", "::1", "::ffff:127.0.0.1", "fd00::1", "2002::1"} {
		if isPublicMediaIP(netip.MustParseAddr(raw)) {
			t.Fatalf("非公网地址不应被连接：%s", raw)
		}
	}
	for _, raw := range []string{"file:///fixture.mp3", "https://user@example.invalid/audio", "http://example.invalid:1234/audio"} {
		if _, err := mediaURL(raw); err == nil {
			t.Fatalf("无效 URL 未被拒绝：%s", raw)
		}
	}
}

func TestTencentSearchPreservesFileMIDSeparately(t *testing.T) {
	const fixture = `{"data":{"song":{"totalnum":1,"list":[{"mid":"SongA","name":"示例","album":{"mid":"AlbumA"},"file":{"media_mid":"FileA","size_128mp3":1024,"size_320mp3":2048}}]}}}`
	songs, total, err := parseTencentSearch([]byte(fixture))
	if err != nil || total != 1 || len(songs) != 1 {
		t.Fatalf("解析 QQ 搜索响应失败：%d, %v", total, err)
	}
	s := songs[0]
	if s.Songmid != "SongA" || s.StrMediaMid != "FileA" || s.AlbumMid != "AlbumA" || strings.Join(s.Types, ",") != "128k,320k" {
		t.Fatalf("未保留脚本所需的 QQ 目录字段：%+v", s)
	}
}
