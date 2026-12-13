package downloader

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	flacpicture "github.com/go-flac/flacpicture"
	flac "github.com/go-flac/go-flac"
)

// writeFlacFixture 写出一个可被 go-flac 解析的最小 FLAC（STREAMINFO + 音频帧同步码）
func writeFlacFixture(t *testing.T, dir string, extra []*flac.MetaDataBlock) string {
	t.Helper()
	blocks := make([]*flac.MetaDataBlock, 0, len(extra)+1)
	blocks = append(blocks, &flac.MetaDataBlock{Type: flac.StreamInfo, Data: make([]byte, 34)})
	blocks = append(blocks, extra...)
	file := &flac.File{Meta: blocks, Frames: []byte{0xFF, 0xF8, 0x00, 0x00}}
	path := filepath.Join(dir, "fixture.flac")
	if err := os.WriteFile(path, file.Marshal(), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

func readFlacMeta(t *testing.T, path string) (*flac.File, map[flac.BlockType][]*flac.MetaDataBlock) {
	t.Helper()
	parsed, err := flac.ParseFile(path)
	if err != nil {
		t.Fatalf("解析 FLAC 失败: %v", err)
	}
	byType := map[flac.BlockType][]*flac.MetaDataBlock{}
	for _, block := range parsed.Meta {
		byType[block.Type] = append(byType[block.Type], block)
	}
	return parsed, byType
}

func TestFLACTagsWriteTextAndLyrics(t *testing.T) {
	dir := t.TempDir()
	path := writeFlacFixture(t, dir, nil)

	req := &DownloadRequest{
		Title:       "测试标题",
		Singer:      "测试歌手",
		Album:       "测试专辑",
		Lyric:       "[00:01.00]测试歌词",
		EmbedLyrics: true,
	}
	if err := writeFLACTagsSafe(req, path, nil); err != nil {
		t.Fatalf("写入 FLAC 标签失败: %v", err)
	}

	_, byType := readFlacMeta(t, path)
	comments := byType[flac.VorbisComment]
	if len(comments) != 1 {
		t.Fatalf("应只有一个 Vorbis Comment 块，实际 %d", len(comments))
	}
	body := string(comments[0].Data)
	for _, want := range []string{"测试标题", "测试歌手", "测试专辑", "测试歌词"} {
		if !strings.Contains(body, want) {
			t.Fatalf("Vorbis Comment 缺少 %q: %q", want, body)
		}
	}
}

func TestFLACKeepsExistingPictureWhenNoNewCover(t *testing.T) {
	dir := t.TempDir()
	pic, err := flacpicture.NewFromImageData(flacpicture.PictureTypeFrontCover, "Old", fakePNG(), "image/png")
	if err != nil {
		t.Fatalf("构造测试封面失败: %v", err)
	}
	block := pic.Marshal()
	path := writeFlacFixture(t, dir, []*flac.MetaDataBlock{&block})

	// 没有新封面时只更新文本，旧封面必须原样保留
	if err := writeFLACTagsSafe(&DownloadRequest{Title: "新标题"}, path, nil); err != nil {
		t.Fatalf("写入 FLAC 标签失败: %v", err)
	}
	_, byType := readFlacMeta(t, path)
	if len(byType[flac.Picture]) != 1 {
		t.Fatalf("无新封面时应保留旧封面，实际保留 %d 张", len(byType[flac.Picture]))
	}
}

func TestFLACReplacesPictureWhenNewCoverArrives(t *testing.T) {
	dir := t.TempDir()
	oldPic, err := flacpicture.NewFromImageData(flacpicture.PictureTypeFrontCover, "Old", fakePNG(), "image/png")
	if err != nil {
		t.Fatalf("构造测试封面失败: %v", err)
	}
	oldBlock := oldPic.Marshal()
	path := writeFlacFixture(t, dir, []*flac.MetaDataBlock{&oldBlock})

	// 封面内容必须真正变化，才能验证是「替换」而不是「保留」
	newCover := pngWithColor(color.RGBA{R: 0xAB, G: 0xCD, B: 0xEF, A: 0xFF})
	if err := writeFLACTagsSafe(&DownloadRequest{Title: "标题"}, path, newCover); err != nil {
		t.Fatalf("写入 FLAC 标签失败: %v", err)
	}
	_, byType := readFlacMeta(t, path)
	pics := byType[flac.Picture]
	if len(pics) != 1 {
		t.Fatalf("有新封面时应只保留一张，实际 %d 张", len(pics))
	}
	parsed, err := flacpicture.ParseFromMetaDataBlock(*pics[0])
	if err != nil {
		t.Fatalf("解析封面块失败: %v", err)
	}
	if !bytes.Equal(parsed.ImageData, newCover) {
		t.Fatal("写入的封面内容应为新封面")
	}
}

func TestMP3TagKeepsAudioBytes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "fixture.mp3")
	// 用不带 ID3 标签的裸音频，确保校验的是「写标签前后音频字节不变」
	audio := bytes.Repeat([]byte{0xFF, 0xFB, 0x90, 0x64}, 1024)
	if err := os.WriteFile(path, audio, 0644); err != nil {
		t.Fatal(err)
	}

	req := &DownloadRequest{
		Title:       "标题",
		Singer:      "歌手",
		Album:       "专辑",
		Lyric:       "[00:01.00]歌词",
		EmbedLyrics: true,
	}
	if err := writeMP3TagsSafe(req, path, fakeJPEG()); err != nil {
		t.Fatalf("写入 MP3 标签失败: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(audioPayload(t, data), audio) {
		t.Fatal("写标签后音频数据必须与原始字节完全一致")
	}
	for _, frame := range []string{"TIT2", "TPE1", "TALB", "USLT", "SYLT", "APIC"} {
		if !bytes.Contains(data, []byte(frame)) {
			t.Fatalf("缺少 %s 帧", frame)
		}
	}
}

func TestMP3TagIsIdempotentAcrossRewrites(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "fixture.mp3")
	audio := bytes.Repeat([]byte{0xFF, 0xFB, 0x90, 0x64}, 1024)
	if err := os.WriteFile(path, audio, 0644); err != nil {
		t.Fatal(err)
	}
	req := &DownloadRequest{Title: "标题", Singer: "歌手", Album: "专辑"}

	for i := 0; i < 3; i++ {
		if err := writeMP3TagsSafe(req, path, fakeJPEG()); err != nil {
			t.Fatalf("第 %d 次写标签失败: %v", i+1, err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if count := bytes.Count(data, []byte("ID3")); count != 1 {
		t.Fatalf("重复写入不应堆叠 ID3 标签，实际 %d 处", count)
	}
	if !bytes.Equal(audioPayload(t, data), audio) {
		t.Fatal("重复写标签后音频数据仍应保持一致")
	}
}

func TestMP3ApicUsesUTF16Description(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "fixture.mp3")
	if err := os.WriteFile(path, bytes.Repeat([]byte{0xFF, 0xFB, 0x90, 0x64}, 512), 0644); err != nil {
		t.Fatal(err)
	}
	if err := writeMP3TagsSafe(&DownloadRequest{Title: "标题"}, path, fakeJPEG()); err != nil {
		t.Fatalf("写标签失败: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	// 定位 APIC 帧体：编码字节 + MIME + 0x00 + 图片类型 + 描述
	idx := bytes.Index(data, []byte("APIC"))
	if idx < 0 {
		t.Fatal("未写入 APIC 帧")
	}
	body := data[idx+10:]
	if body[0] != 0x01 {
		t.Fatalf("APIC 描述编码应为 UTF-16(0x01)，实际 0x%02x", body[0])
	}
	mimeEnd := bytes.IndexByte(body, 0x00)
	if mimeEnd <= 1 {
		t.Fatal("APIC MIME 字段异常")
	}
	desc := body[mimeEnd+2:]
	if len(desc) < 2 || desc[0] != 0xFF || desc[1] != 0xFE {
		t.Fatalf("APIC 描述应以 UTF-16LE BOM 开头，实际 %x", desc[:min(4, len(desc))])
	}
}

func TestMP3TagFailureKeepsOriginalFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "fixture.mp3")
	audio := bytes.Repeat([]byte{0xFF, 0xFB, 0x90, 0x64}, 256)
	if err := os.WriteFile(path, audio, 0644); err != nil {
		t.Fatal(err)
	}

	// 没有任何可写字段时应保持原文件不动
	if err := writeMP3TagsSafe(&DownloadRequest{}, path, nil); err != nil {
		t.Fatalf("无内容时不应报错: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, audio) {
		t.Fatal("无字段可写时不应修改文件")
	}
	if files := stagingFiles(t, dir); len(files) != 0 {
		t.Fatalf("不应残留暂存文件: %v", files)
	}
}

func TestImageMimeDetection(t *testing.T) {
	for _, tc := range []struct {
		data []byte
		want string
	}{
		{fakeJPEG(), "image/jpeg"},
		{fakePNG(), "image/png"},
		{[]byte("GIF89a\x01\x00\x01\x00"), "image/gif"},
		{[]byte("RIFF\x00\x00\x00\x00WEBPVP8 "), "image/webp"},
		{[]byte("<html>error</html>"), ""},
		{[]byte{}, ""},
	} {
		if got := detectImageMime(tc.data); got != tc.want {
			t.Fatalf("detectImageMime(%q) = %q, want %q", tc.data, got, tc.want)
		}
	}
}

func stagingFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".anhe-tag-") {
			files = append(files, entry.Name())
		}
	}
	return files
}

// fakePNG 用标准库编码生成真正的 1×1 PNG，flacpicture 会解析图片尺寸
func fakePNG() []byte {
	return pngWithColor(color.RGBA{R: 0x12, G: 0x34, B: 0x56, A: 0xFF})
}

// pngWithColor 生成指定颜色的 1×1 PNG，便于区分新旧封面
func pngWithColor(c color.RGBA) []byte {
	img := image.NewRGBA(image.Rect(0, 0, 1, 1))
	img.Set(0, 0, c)
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

// fakeJPEG 返回带 SOI 头的伪 JPEG（足以通过魔数校验）
func fakeJPEG() []byte {
	return append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, bytes.Repeat([]byte{0x00}, 64)...)
}
