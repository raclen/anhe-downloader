package downloader

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	flacpicture "github.com/go-flac/flacpicture"
	flacvorbis "github.com/go-flac/flacvorbis"
	flac "github.com/go-flac/go-flac"
)

// tagFile 下载完成后写入封面与歌词。
//
// 规则（对齐桌面端 download/audio_tag 的行为）：
// - 在暂存副本上处理，任何一步失败都不会破坏已下载的原始音频；
// - 只覆盖调用方给出非空值的字段，缺歌词/缺封面不清空已有内容；
// - 歌词与文本标签先写，封面失败不影响它们落盘。
func (e *Engine) tagFile(req *DownloadRequest, filePath, format string) error {
	if !taggableFormats[format] {
		return nil
	}

	// 1. 需要歌词但请求没带时，自动从多渠道拉取
	if (req.EmbedLyrics || req.SaveLrcFile) && strings.TrimSpace(req.Lyric) == "" {
		req.Lyric = FetchLyric(req.Source, req.Songmid, req.Title, req.Singer)
	}

	// 2. 另存 .lrc（默认关闭）；写失败不影响主流程
	if req.SaveLrcFile && strings.TrimSpace(req.Lyric) != "" {
		lrcPath := strings.TrimSuffix(filePath, filepath.Ext(filePath)) + ".lrc"
		_ = os.WriteFile(lrcPath, []byte(req.Lyric), 0644)
	}

	var coverBytes []byte
	if req.EmbedCover {
		coverBytes = FetchCoverBytes(req.CoverURL, req.Source, req.Songmid, req.Title, req.Singer)
	}

	switch format {
	case "mp3":
		return writeMP3TagsSafe(req, filePath, coverBytes)
	case "flac":
		return writeFLACTagsSafe(req, filePath, coverBytes)
	default:
		return nil
	}
}

// writeMP3TagsSafe 在副本上重新构造 ID3v2.3 标签，成功后原子替换原文件。
func writeMP3TagsSafe(req *DownloadRequest, filePath string, coverBytes []byte) error {
	tag := buildID3v23Tag(req, coverBytes)
	if len(tag) == id3v23HeaderSize {
		// 没有任何可写内容（无标题/歌词/封面）时保持原文件不动
		return nil
	}

	tmp, err := os.CreateTemp(filepath.Dir(filePath), ".anhe-tag-*.tmp")
	if err != nil {
		return fmt.Errorf("创建标签暂存文件失败: %w", err)
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	defer os.Remove(tmpPath)

	if err := copyMP3WithTag(filePath, tmpPath, tag); err != nil {
		return err
	}
	// 写入后回读确认标签真的落盘，避免把空文件替换上去
	if size := fileSize(tmpPath); size <= int64(len(tag)) {
		return errors.New("写入标签后的音频副本异常")
	}
	return replaceFile(tmpPath, filePath)
}

// copyMP3WithTag 剥离原文件已有的 ID3v2 标签，写入新标签后原样复制音频数据。
func copyMP3WithTag(srcPath, dstPath string, tag []byte) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()

	offset := audioOffsetAfterID3(src)
	if _, err := src.Seek(offset, 0); err != nil {
		return err
	}

	dst, err := os.OpenFile(dstPath, os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}
	defer dst.Close()

	if _, err := dst.Write(tag); err != nil {
		return err
	}
	if _, err := ioCopyBuffer(dst, src); err != nil {
		return err
	}
	return dst.Sync()
}

// writeFLACTagsSafe 在副本上重写 Vorbis Comment 与 Picture Block，成功后原子替换。
func writeFLACTagsSafe(req *DownloadRequest, filePath string, coverBytes []byte) error {
	parsed, err := flac.ParseFile(filePath)
	if err != nil {
		return fmt.Errorf("解析 FLAC 失败: %w", err)
	}

	// 保留除 Vorbis Comment 与 Picture 之外的原块，顺序不变
	meta := make([]*flac.MetaDataBlock, 0, len(parsed.Meta)+2)
	var existing *flacvorbis.MetaDataBlockVorbisComment
	for _, block := range parsed.Meta {
		switch block.Type {
		case flac.VorbisComment:
			if cmt, parseErr := flacvorbis.ParseFromMetaDataBlock(*block); parseErr == nil {
				existing = cmt
				continue
			}
			meta = append(meta, block)
		case flac.Picture:
			// 只有拿到新封面时才丢弃旧图；缺封面必须保留原图，不能把已有内容清空
			if len(coverBytes) > 0 {
				continue
			}
			meta = append(meta, block)
		default:
			meta = append(meta, block)
		}
	}

	cmt := existing
	if cmt == nil {
		cmt = flacvorbis.New()
	}

	if err := upsertComment(cmt, flacvorbis.FIELD_TITLE, req.Title); err != nil {
		return err
	}
	if err := upsertComment(cmt, flacvorbis.FIELD_ARTIST, req.Singer); err != nil {
		return err
	}
	if err := upsertComment(cmt, flacvorbis.FIELD_ALBUM, req.Album); err != nil {
		return err
	}
	if req.EmbedLyrics && strings.TrimSpace(req.Lyric) != "" {
		if err := upsertComment(cmt, "LYRICS", req.Lyric); err != nil {
			return err
		}
		if err := upsertComment(cmt, "UNSYNCEDLYRICS", req.Lyric); err != nil {
			return err
		}
	}

	commentBlock := cmt.Marshal()
	meta = append(meta, &commentBlock)

	if len(coverBytes) > 0 {
		if pic, picErr := flacpicture.NewFromImageData(
			flacpicture.PictureTypeFrontCover, "Front Cover", coverBytes, detectImageMime(coverBytes),
		); picErr == nil {
			picBlock := pic.Marshal()
			meta = append(meta, &picBlock)
		}
	}

	parsed.Meta = meta

	tmp, err := os.CreateTemp(filepath.Dir(filePath), ".anhe-tag-*.tmp")
	if err != nil {
		return fmt.Errorf("创建标签暂存文件失败: %w", err)
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	defer os.Remove(tmpPath)

	if err := os.WriteFile(tmpPath, parsed.Marshal(), 0644); err != nil {
		return fmt.Errorf("写入 FLAC 标签失败: %w", err)
	}
	if fileSize(tmpPath) <= 0 {
		return errors.New("写入标签后的音频副本为空")
	}
	return replaceFile(tmpPath, filePath)
}

// upsertComment 先删除同名字段再写入，避免标签重复；值为空时保持原样。
func upsertComment(cmt *flacvorbis.MetaDataBlockVorbisComment, key, value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	keep := cmt.Comments[:0]
	for _, entry := range cmt.Comments {
		if name, _, ok := strings.Cut(entry, "="); ok && strings.EqualFold(name, key) {
			continue
		}
		keep = append(keep, entry)
	}
	cmt.Comments = keep
	return cmt.Add(key, value)
}

func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}
