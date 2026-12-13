package downloader

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"anhe-downloader/internal/audiocheck"
)

// 直链过期（401/403/410）时重新取址，每个任务最多自动恢复一次
var errURLExpired = errors.New("下载直链已过期")

// invalidBreakpoint 表示临时文件与服务器断点不匹配，需要丢弃后全量重下
type invalidBreakpoint struct{ reason string }

func (e invalidBreakpoint) Error() string { return e.reason }

// 各平台加密容器后缀：下载回来无法播放，也无法写入标签
var encryptedExtensions = map[string]bool{
	".mflac": true, ".mflac0": true, ".mgg": true, ".mgg1": true, ".mggl": true,
	".mmp4": true, ".qmcflac": true, ".qmcogg": true, ".qmc0": true, ".qmc2": true,
	".qmc3": true, ".ncm": true, ".kwm": true, ".tm0": true, ".tm2": true, ".tm3": true,
}

// 支持写入封面/歌词标签的容器
var taggableFormats = map[string]bool{"mp3": true, "flac": true}

// 允许下载的音频容器（以文件头识别结果为准）
var supportedFormats = map[string]bool{
	"mp3": true, "flac": true, "m4a": true, "aac": true, "ogg": true, "opus": true, "wav": true,
}

// IsSupportedFormat 判断请求里的 format 是否是受支持的音频容器。
func IsSupportedFormat(format string) bool {
	return supportedFormats[strings.ToLower(strings.TrimSpace(format))]
}

// urlPathExtension 取直链路径部分的扩展名，忽略查询参数
func urlPathExtension(rawURL string) string {
	path := rawURL
	if idx := strings.IndexAny(path, "?#"); idx >= 0 {
		path = path[:idx]
	}
	return strings.ToLower(filepath.Ext(path))
}

// downloadAudio 把音频写入任务临时文件，返回文件头识别出的真实格式。
func (e *Engine) downloadAudio(ctx context.Context, req *DownloadRequest, task *TaskInfo) (string, error) {
	if ext := urlPathExtension(req.URL); encryptedExtensions[ext] {
		return "", fmt.Errorf("音源返回加密格式（%s），已拒绝下载", strings.TrimPrefix(ext, "."))
	}
	if err := os.MkdirAll(req.SaveDir, 0755); err != nil {
		return "", fmt.Errorf("创建下载目录失败: %w", err)
	}

	resumeFrom := int64(0)
	if req.resume {
		resumeFrom = existingTempSize(task.tmpPath)
	}

	format, err := e.downloadOnce(ctx, req, task, resumeFrom)
	if err == nil {
		return format, nil
	}
	if errors.Is(err, errTaskCancelled) {
		return "", err
	}

	var badBreakpoint invalidBreakpoint
	if resumeFrom > 0 && errors.As(err, &badBreakpoint) {
		// 不可信断点不能留给下一次续传，否则污染会持续传递
		if removeErr := os.Remove(task.tmpPath); removeErr != nil && !os.IsNotExist(removeErr) {
			return "", fmt.Errorf("清理无效断点失败: %w", removeErr)
		}
		e.noteProgress(task, 0)
		return e.downloadOnce(ctx, req, task, 0)
	}

	// 直链过期：重新取址后全量重下，避免把两个不同文件的字节拼在一起
	if errors.Is(err, errURLExpired) {
		if task.expiredRetried {
			return "", fmt.Errorf("%w，重新解析后仍不可用，请稍后重试或更换音源", err)
		}
		task.expiredRetried = true
		if resolve := e.urlResolver(); resolve != nil {
			refreshed, resolveErr := resolve(ctx, req)
			if resolveErr == nil && strings.TrimSpace(refreshed) != "" {
				req.URL = strings.TrimSpace(refreshed)
				_ = os.Remove(task.tmpPath)
				e.noteProgress(task, 0)
				// 重取址后仍过期/失败时，给出可操作的提示，而不是裸露的 HTTP 码
				retryFormat, retryErr := e.downloadOnce(ctx, req, task, 0)
				if retryErr == nil {
					return retryFormat, nil
				}
				if errors.Is(retryErr, errTaskCancelled) {
					return "", retryErr
				}
				if errors.Is(retryErr, errURLExpired) {
					return "", fmt.Errorf("直链已过期，重新解析后仍不可用，请稍后重试或更换音源")
				}
				return "", fmt.Errorf("直链已过期，重新解析后仍失败：%v", retryErr)
			}
			return "", fmt.Errorf("直链已过期，重新解析直链失败（%v），请稍后重试或更换音源", resolveErr)
		}
		return "", fmt.Errorf("%w，请稍后重试或更换音源", err)
	}
	return "", err
}

// downloadOnce 发起一次下载请求；resumeFrom > 0 时使用 Range 断点。
func (e *Engine) downloadOnce(ctx context.Context, req *DownloadRequest, task *TaskInfo, resumeFrom int64) (string, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, req.URL, nil)
	if err != nil {
		return "", fmt.Errorf("构建请求失败: %w", err)
	}
	httpReq.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")
	httpReq.Header.Set("Referer", refererForURL(req.URL))
	// 续传必须拿到原始字节，不能让中间层把 206 压成压缩流
	httpReq.Header.Set("Accept-Encoding", "identity")
	if resumeFrom > 0 {
		httpReq.Header.Set("Range", fmt.Sprintf("bytes=%d-", resumeFrom))
	}

	resp, err := e.httpClient.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return "", errTaskCancelled
		}
		return "", errors.New("音频下载网络请求失败")
	}
	defer resp.Body.Close()

	// 416 说明服务端认为断点不可满足，交给外层丢弃临时文件后全量重下
	if resumeFrom > 0 && resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		return "", invalidBreakpoint{reason: fmt.Sprintf("HTTP 416 for resume offset %d", resumeFrom)}
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusGone:
		return "", fmt.Errorf("%w（HTTP %d）", errURLExpired, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return "", fmt.Errorf("服务器返回状态码: %d", resp.StatusCode)
	}

	appendMode := resumeFrom > 0 && resp.StatusCode == http.StatusPartialContent
	start := int64(0)
	expectedBody := resp.ContentLength
	total := int64(-1)
	if appendMode {
		cr, ok := parseContentRange(resp.Header.Get("Content-Range"))
		if !ok || cr.start != resumeFrom {
			return "", invalidBreakpoint{reason: "Content-Range 与断点不匹配"}
		}
		if cr.total > 0 {
			if cr.end+1 != cr.total {
				return "", invalidBreakpoint{reason: "Content-Range 未覆盖到文件末尾"}
			}
			total = cr.total
			expectedBody = total - resumeFrom
			if expectedBody <= 0 {
				return "", invalidBreakpoint{reason: "断点已到达文件末尾"}
			}
			if resp.ContentLength > 0 && resp.ContentLength != expectedBody {
				return "", invalidBreakpoint{reason: "Content-Length 与 Content-Range 不一致"}
			}
		}
		start = resumeFrom
	} else if resp.StatusCode == http.StatusPartialContent {
		// 没请求 Range 却拿到 206：不能确定字节坐标，按全量响应处理并从头写
		// （部分 CDN 对普通 GET 也回 206，直接报错会让这些源完全不可用）
		appendMode = false
		start = 0
		expectedBody = resp.ContentLength
		total = -1
		if cr, ok := parseContentRange(resp.Header.Get("Content-Range")); ok && cr.total > 0 {
			total = cr.total
			expectedBody = cr.total
		}
	} else if resp.ContentLength >= 0 {
		total = resp.ContentLength
	}

	// 服务端忽略 Range 时仍是完整响应：从头截断写入
	file, err := openTempForWrite(task.tmpPath, appendMode, start)
	if err != nil {
		return "", err
	}
	closed := false
	closeFile := func() {
		if !closed {
			_ = file.Close()
			closed = true
		}
	}
	defer closeFile()

	format := ""
	if appendMode {
		// 续传时响应体不含文件头，改从已落盘的临时文件校验格式
		format, err = sniffFileFormat(task.tmpPath)
		if err != nil {
			return "", invalidBreakpoint{reason: "断点文件不是有效音频"}
		}
	}

	reader := io.Reader(resp.Body)
	if !appendMode {
		buffered, detected, sniffErr := audiocheck.ReadPrefix(resp.Body)
		if ctx.Err() != nil {
			return "", errTaskCancelled
		}
		if sniffErr != nil || detected == "" {
			return "", errors.New("下载内容不是有效音频（可能是加密格式或错误页）")
		}
		format = detected
		reader = buffered
	}

	e.noteProgress(task, start)
	if total > 0 {
		e.noteTotal(task, total)
	}

	buf := make([]byte, 64*1024)
	downloaded := start
	received := int64(0)
	lastFlush := time.Now()

	for {
		n, readErr := reader.Read(buf)
		if n > 0 {
			if _, writeErr := file.Write(buf[:n]); writeErr != nil {
				return "", fmt.Errorf("写入磁盘失败: %w", writeErr)
			}
			downloaded += int64(n)
			received += int64(n)
			if time.Since(lastFlush) >= 200*time.Millisecond {
				e.noteProgress(task, downloaded)
				if total > 0 {
					e.noteTotal(task, total)
				}
				lastFlush = time.Now()
			}
		}

		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			// Read 被取消时通常返回 context canceled，统一归类为主动取消
			if ctx.Err() != nil {
				return "", errTaskCancelled
			}
			if appendMode && isShortBody(readErr) {
				return "", invalidBreakpoint{reason: "断点续传响应不完整"}
			}
			return "", fmt.Errorf("流读取异常: %w", readErr)
		}
	}

	if ctx.Err() != nil {
		return "", errTaskCancelled
	}
	if expectedBody > 0 && received != expectedBody {
		return "", fmt.Errorf("下载不完整（%d/%d 字节）", received, expectedBody)
	}
	if err := file.Sync(); err != nil {
		return "", fmt.Errorf("写入磁盘失败: %w", err)
	}
	closeFile()

	e.noteProgress(task, downloaded)
	if total > 0 {
		e.noteTotal(task, total)
	}
	return format, nil
}

func (e *Engine) noteProgress(task *TaskInfo, downloaded int64) {
	e.mu.Lock()
	task.DownloadedBytes = downloaded
	if task.TotalBytes > 0 && downloaded > 0 {
		task.Progress = float64(downloaded) / float64(task.TotalBytes) * 100
		// 下载阶段最多显示 99.5%，100% 留给标签写入完成之后
		if task.Status == StatusDownloading && task.Progress > 99.5 {
			task.Progress = 99.5
		}
	}
	e.mu.Unlock()
}

func (e *Engine) noteTotal(task *TaskInfo, total int64) {
	e.mu.Lock()
	if task.TotalBytes != total {
		task.TotalBytes = total
		if task.DownloadedBytes > 0 {
			task.Progress = float64(task.DownloadedBytes) / float64(total) * 100
		}
	}
	e.mu.Unlock()
}

type contentRange struct {
	start int64
	end   int64
	total int64 // -1 表示未知
}

// parseContentRange 解析 "bytes 0-99/1000"，格式不符一律视为不可信
func parseContentRange(value string) (contentRange, bool) {
	value = strings.TrimSpace(value)
	rest, ok := strings.CutPrefix(strings.ToLower(value), "bytes")
	if !ok {
		return contentRange{}, false
	}
	rest = strings.TrimSpace(rest)
	rangePart, totalPart, found := strings.Cut(rest, "/")
	if !found {
		return contentRange{}, false
	}
	startPart, endPart, found := strings.Cut(strings.TrimSpace(rangePart), "-")
	if !found {
		return contentRange{}, false
	}
	start, err1 := strconv.ParseInt(strings.TrimSpace(startPart), 10, 64)
	end, err2 := strconv.ParseInt(strings.TrimSpace(endPart), 10, 64)
	if err1 != nil || err2 != nil || start < 0 || end < start {
		return contentRange{}, false
	}
	total := int64(-1)
	if strings.TrimSpace(totalPart) != "*" {
		parsed, err := strconv.ParseInt(strings.TrimSpace(totalPart), 10, 64)
		if err != nil || parsed <= end {
			return contentRange{}, false
		}
		total = parsed
	}
	return contentRange{start: start, end: end, total: total}, true
}

// openTempForWrite 追加时再核对一次实际长度，避免 metadata 与 open 之间被改动
func openTempForWrite(path string, appendMode bool, start int64) (*os.File, error) {
	if appendMode {
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0644)
		if err != nil {
			return nil, fmt.Errorf("打开断点文件失败: %w", err)
		}
		info, err := file.Stat()
		if err != nil {
			_ = file.Close()
			return nil, invalidBreakpoint{reason: "无法读取断点文件长度"}
		}
		if info.Size() != start {
			_ = file.Close()
			return nil, invalidBreakpoint{reason: fmt.Sprintf("断点长度变化: %d != %d", info.Size(), start)}
		}
		return file, nil
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return nil, fmt.Errorf("创建文件失败: %w", err)
	}
	return file, nil
}

func sniffFileFormat(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	head := make([]byte, 16)
	n, _ := io.ReadFull(file, head)
	format := audiocheck.DetectFormat(head[:n])
	if format == "" {
		return "", errors.New("无法识别的音频文件头")
	}
	return format, nil
}

// isShortBody 识别传输中断类错误，只有这类错误才允许当作断点不完整处理
func isShortBody(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "timeout") || strings.Contains(message, "timed out") {
		return false
	}
	for _, needle := range []string{"unexpected eof", "connection reset", "broken pipe", "use of closed network connection"} {
		if strings.Contains(message, needle) {
			return true
		}
	}
	return errors.Is(err, io.ErrUnexpectedEOF)
}

// publishDownload 按实际音频格式确定扩展名，并用排他占位避免并发任务互相覆盖同名文件。
func publishDownload(tmpPath, dir, baseName, format string) (string, error) {
	ext := "." + format
	for i := 0; i < 500; i++ {
		candidate := filepath.Join(dir, baseName+ext)
		if i > 0 {
			candidate = filepath.Join(dir, fmt.Sprintf("%s (%d)%s", baseName, i, ext))
		}
		placeholder, err := os.OpenFile(candidate, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
		if err != nil {
			if os.IsExist(err) {
				continue
			}
			return "", fmt.Errorf("创建目标文件失败: %w", err)
		}
		_ = placeholder.Close()

		if err := os.Rename(tmpPath, candidate); err != nil {
			// rename 失败时释放占位，避免留下 0 字节空文件占用文件名
			_ = os.Remove(candidate)
			return "", fmt.Errorf("重命名目标文件失败: %w", err)
		}
		return candidate, nil
	}
	return "", errors.New("同名文件过多，无法确定保存路径")
}
