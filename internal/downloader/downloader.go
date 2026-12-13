package downloader

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type TaskStatus string

const (
	StatusPending     TaskStatus = "pending"
	StatusDownloading TaskStatus = "downloading"
	StatusTagging     TaskStatus = "tagging"
	StatusCompleted   TaskStatus = "completed"
	StatusError       TaskStatus = "error"
	StatusPaused      TaskStatus = "paused"
)

type DownloadRequest struct {
	TaskID      string `json:"taskId"`
	URL         string `json:"url"`
	Title       string `json:"title"`
	Singer      string `json:"singer"`
	Album       string `json:"album"`
	Quality     string `json:"quality"`
	Format      string `json:"format"`
	CoverURL    string `json:"coverUrl"`
	Lyric       string `json:"lyric"`
	SaveDir     string `json:"saveDir"`
	FileName    string `json:"fileName"`
	EmbedCover  bool   `json:"embedCover"`
	EmbedLyrics bool   `json:"embedLyrics"`
	SaveLrcFile bool   `json:"saveLrcFile"`
	Source      string `json:"source"`
	Songmid     string `json:"songmid"`

	// resume 表示本次执行沿用磁盘上已有的临时文件继续下载（暂停后继续）。
	resume bool
}

type TaskInfo struct {
	ID              string     `json:"id"`
	Title           string     `json:"title"`
	Singer          string     `json:"singer"`
	Album           string     `json:"album"`
	Quality         string     `json:"quality"`
	Format          string     `json:"format"`
	CoverURL        string     `json:"coverUrl"`
	SavePath        string     `json:"savePath"`
	Status          TaskStatus `json:"status"`
	Progress        float64    `json:"progress"`
	DownloadedBytes int64      `json:"downloadedBytes"`
	TotalBytes      int64      `json:"totalBytes"`
	Speed           string     `json:"speed"`
	ErrorMsg        string     `json:"errorMsg,omitempty"`
	CreatedAt       int64      `json:"createdAt"`

	cancelFunc context.CancelFunc
	lastBytes  int64
	lastTime   time.Time

	// 任务执行所需的内部状态，不参与 JSON 序列化
	req            *DownloadRequest
	tmpPath        string
	baseName       string
	expiredRetried bool
}

// errTaskCancelled 标记用户主动取消，用于与网络异常区分
var errTaskCancelled = errors.New("任务已终止")

// newTaskID 生成服务端兜底任务 ID
func newTaskID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("task_%d_%s", time.Now().UnixMilli(), hex.EncodeToString(b[:]))
}

type Engine struct {
	mu         sync.RWMutex
	tasks      map[string]*TaskInfo
	queue      chan *DownloadRequest
	httpClient *http.Client

	// resolveURL 由上层注入：直链过期（401/403/410）时重新取址一次。
	resolveMu  sync.RWMutex
	resolveURL func(ctx context.Context, req *DownloadRequest) (string, error)
}

func NewEngine(maxConcurrent int) *Engine {
	e := &Engine{
		tasks: make(map[string]*TaskInfo),
		queue: make(chan *DownloadRequest, 200),
		httpClient: &http.Client{
			Timeout: 0, // 流式下载不设全局单一超时，依赖 Context 控制
			Transport: &http.Transport{
				DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
				TLSHandshakeTimeout:   15 * time.Second,
				ResponseHeaderTimeout: 30 * time.Second,
				MaxIdleConns:          100,
				IdleConnTimeout:       90 * time.Second,
				ForceAttemptHTTP2:     true,
				// 续传必须拿到原始字节，不能让中间层把 206 压成压缩流
				DisableCompression: true,
			},
		},
	}

	for i := 0; i < maxConcurrent; i++ {
		go e.worker()
	}

	// 速度采样定时器
	go e.speedTicker()

	return e
}

// SetURLResolver 注入直链过期后的重新取址逻辑（通常为后端统一解析）。
func (e *Engine) SetURLResolver(fn func(ctx context.Context, req *DownloadRequest) (string, error)) {
	e.resolveMu.Lock()
	e.resolveURL = fn
	e.resolveMu.Unlock()
}

func (e *Engine) urlResolver() func(ctx context.Context, req *DownloadRequest) (string, error) {
	e.resolveMu.RLock()
	defer e.resolveMu.RUnlock()
	return e.resolveURL
}

func (e *Engine) Enqueue(req *DownloadRequest) *TaskInfo {
	// 规范化输出格式；服务端兜底生成任务 ID，避免空 ID 任务互相覆盖
	req.Format = strings.ToLower(strings.TrimSpace(req.Format))
	if req.Format == "" {
		req.Format = "mp3"
	}

	e.mu.Lock()
	if strings.TrimSpace(req.TaskID) == "" || e.tasks[req.TaskID] != nil {
		req.TaskID = newTaskID()
	}

	// 文件名兜底，避免 savePath 退化成目录本身
	if strings.TrimSpace(req.FileName) == "" {
		req.FileName = strings.TrimSpace(req.Singer + " - " + req.Title)
		if req.FileName == "-" {
			req.FileName = "未命名"
		}
	}

	// 只剥离音频扩展名，最终扩展名以实际下载到的文件头为准；其它点号属于歌名
	base := strings.TrimSuffix(req.FileName, filepath.Ext(req.FileName))
	if !isAudioExtension(filepath.Ext(req.FileName)) {
		base = req.FileName
	}
	base = sanitizeFileName(base)
	if base == "" {
		base = "未命名"
	}

	// 预测输出路径（下载完成后再按实际格式与同名冲突重新确定）
	savePath := filepath.Join(req.SaveDir, base+"."+req.Format)

	task := &TaskInfo{
		ID:        req.TaskID,
		Title:     req.Title,
		Singer:    req.Singer,
		Album:     req.Album,
		Quality:   req.Quality,
		Format:    req.Format,
		CoverURL:  req.CoverURL,
		SavePath:  savePath,
		Status:    StatusPending,
		Progress:  0,
		Speed:     "排队中",
		CreatedAt: time.Now().Unix(),
		lastTime:  time.Now(),

		req:      req,
		tmpPath:  savePath + "." + req.TaskID + ".downloading",
		baseName: base,
	}

	e.tasks[req.TaskID] = task
	e.mu.Unlock()

	req.resume = false
	e.queue <- req
	return snapshot(task)
}

// snapshot 复制任务快照，避免调用方在持锁区外读到半更新的字段。
func snapshot(t *TaskInfo) *TaskInfo {
	if t == nil {
		return nil
	}
	cloned := *t
	cloned.cancelFunc = nil
	cloned.req = nil
	return &cloned
}

func (e *Engine) GetTasks() []*TaskInfo {
	e.mu.RLock()
	defer e.mu.RUnlock()

	list := make([]*TaskInfo, 0, len(e.tasks))
	for _, t := range e.tasks {
		list = append(list, snapshot(t))
	}
	return list
}

func (e *Engine) CancelTask(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()

	t, ok := e.tasks[id]
	if !ok {
		return false
	}

	// 仅排队中或下载中的任务可取消；标签写入阶段无法安全中断
	if t.Status != StatusPending && t.Status != StatusDownloading {
		return false
	}

	t.ErrorMsg = ""
	t.Speed = "已取消"
	// 排队中的任务不会进入 worker；下载中的任务交给 processDownload 收尾为 paused
	if t.Status == StatusPending {
		t.Status = StatusPaused
	} else if t.cancelFunc != nil {
		t.cancelFunc()
	}
	return true
}

// ResumeTask 让已暂停的任务沿用磁盘断点继续下载。
func (e *Engine) ResumeTask(id string) bool {
	e.mu.Lock()
	t, ok := e.tasks[id]
	if !ok || t.Status != StatusPaused || t.req == nil {
		e.mu.Unlock()
		return false
	}
	t.Status = StatusPending
	t.Speed = "排队中"
	t.ErrorMsg = ""
	t.req.resume = true
	req := t.req
	e.mu.Unlock()

	e.queue <- req
	return true
}

// RetryTask 丢弃半成品后重新下载失败的任务。
func (e *Engine) RetryTask(id string) bool {
	e.mu.Lock()
	t, ok := e.tasks[id]
	if !ok || t.Status != StatusError || t.req == nil {
		e.mu.Unlock()
		return false
	}
	tmpPath := t.tmpPath
	t.Status = StatusPending
	t.Speed = "排队中"
	t.ErrorMsg = ""
	t.Progress = 0
	t.DownloadedBytes = 0
	t.TotalBytes = 0
	t.lastBytes = 0
	t.lastTime = time.Now()
	t.expiredRetried = false
	t.req.resume = false
	req := t.req
	e.mu.Unlock()

	if tmpPath != "" {
		_ = os.Remove(tmpPath)
	}
	e.queue <- req
	return true
}

// RemoveTask 删除已结束的任务记录，并清理遗留的断点文件。
func (e *Engine) RemoveTask(id string) bool {
	e.mu.Lock()
	t, ok := e.tasks[id]
	if !ok {
		e.mu.Unlock()
		return false
	}
	// 运行中的任务必须先取消，避免删除记录后仍有写入
	if t.Status == StatusDownloading || t.Status == StatusTagging {
		e.mu.Unlock()
		return false
	}
	delete(e.tasks, id)
	tmpPath := t.tmpPath
	e.mu.Unlock()

	if tmpPath != "" {
		_ = os.Remove(tmpPath)
	}
	return true
}

func (e *Engine) worker() {
	for req := range e.queue {
		e.processDownload(req)
	}
}

func (e *Engine) processDownload(req *DownloadRequest) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	e.mu.Lock()
	task, exists := e.tasks[req.TaskID]
	if !exists {
		e.mu.Unlock()
		return
	}
	// 排队期间已被取消，直接跳过
	if task.Status != StatusPending {
		e.mu.Unlock()
		return
	}
	task.cancelFunc = cancel
	task.Status = StatusDownloading
	task.ErrorMsg = ""
	task.Speed = "连接中"
	task.Progress = 0
	task.DownloadedBytes = existingTempSize(task.tmpPath)
	task.lastBytes = task.DownloadedBytes
	task.lastTime = time.Now()
	e.mu.Unlock()

	format, err := e.downloadAudio(ctx, req, task)
	if err != nil {
		e.mu.Lock()
		if errors.Is(err, errTaskCancelled) {
			// 暂停保留断点，继续时可从已有字节续传
			task.Status = StatusPaused
			task.Speed = "已取消"
			task.ErrorMsg = ""
		} else {
			task.Status = StatusError
			task.ErrorMsg = err.Error()
			task.Speed = "下载失败"
			// 出错后的半成品与直链可能已不匹配，清掉避免污染后续重试
			_ = os.Remove(task.tmpPath)
		}
		e.mu.Unlock()
		return
	}

	// 下载刚结束、发布前被暂停：保留断点，等用户继续，不留下已落盘却没入库的文件
	if ctx.Err() != nil {
		e.mu.Lock()
		task.Status = StatusPaused
		task.Speed = "已取消"
		e.mu.Unlock()
		return
	}

	finalPath, err := publishDownload(task.tmpPath, req.SaveDir, task.baseName, format)
	if err != nil {
		e.mu.Lock()
		task.Status = StatusError
		task.ErrorMsg = err.Error()
		task.Speed = "保存失败"
		e.mu.Unlock()
		_ = os.Remove(task.tmpPath)
		return
	}

	e.mu.Lock()
	task.SavePath = finalPath
	task.Format = format
	task.Status = StatusTagging
	task.Progress = 100
	task.Speed = "写入标签与封面"
	e.mu.Unlock()

	// 标签写入失败不破坏已下载音频，任务仍然算完成
	if err := e.tagFile(req, finalPath, format); err != nil {
		log.Printf("写入标签失败: %s: %v", finalPath, err)
	}

	e.mu.Lock()
	task.Status = StatusCompleted
	task.Speed = "已完成"
	e.mu.Unlock()
}

func (e *Engine) speedTicker() {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for range ticker.C {
		e.mu.Lock()
		now := time.Now()
		for _, task := range e.tasks {
			if task.Status != StatusDownloading {
				continue
			}

			deltaBytes := task.DownloadedBytes - task.lastBytes
			duration := now.Sub(task.lastTime).Seconds()
			if duration <= 0 {
				duration = 1
			}

			speedBps := float64(deltaBytes) / duration
			task.Speed = formatSpeed(speedBps)
			task.lastBytes = task.DownloadedBytes
			task.lastTime = now
		}
		e.mu.Unlock()
	}
}

func formatSpeed(bytesPerSec float64) string {
	if bytesPerSec >= 1024*1024 {
		return fmt.Sprintf("%.2f MB/s", bytesPerSec/(1024*1024))
	} else if bytesPerSec >= 1024 {
		return fmt.Sprintf("%.1f KB/s", bytesPerSec/1024)
	}
	return fmt.Sprintf("%.0f B/s", bytesPerSec)
}

// audioExtensions 识别需要剥离的音频扩展名，其它后缀视为歌名的一部分。
var audioExtensions = map[string]bool{
	".mp3": true, ".flac": true, ".m4a": true, ".aac": true,
	".ogg": true, ".opus": true, ".wav": true, ".wma": true,
}

func isAudioExtension(ext string) bool {
	return audioExtensions[strings.ToLower(ext)]
}

func sanitizeFileName(name string) string {
	illegal := []string{"<", ">", ":", "\"", "/", "\\", "|", "?", "*"}
	for _, ch := range illegal {
		name = strings.ReplaceAll(name, ch, "_")
	}
	name = strings.TrimSpace(name)
	// Windows 不允许文件名以点或空格结尾
	name = strings.TrimRight(name, ". ")
	if runes := []rune(name); len(runes) > 120 {
		name = strings.TrimRight(string(runes[:120]), ". ")
	}
	return name
}

// refererForURL 按音频/图片域名设置合适的 Referer，避免第三方 CDN 拒绝请求
func refererForURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "https://y.qq.com/"
	}
	host := strings.ToLower(u.Host)
	switch {
	case strings.Contains(host, "163.com"), strings.Contains(host, "126.net"):
		return "https://music.163.com/"
	case strings.Contains(host, "qq.com"), strings.Contains(host, "qpic.cn"), strings.Contains(host, "gtimg.cn"):
		return "https://y.qq.com/"
	case strings.Contains(host, "kuwo"):
		return "https://www.kuwo.cn/"
	case strings.Contains(host, "kugou"):
		return "https://www.kugou.com/"
	case strings.Contains(host, "migu"):
		return "https://music.migu.cn/"
	case strings.Contains(host, "douyin"), strings.Contains(host, "byteimg"):
		return "https://music.douyin.com/"
	default:
		return "https://y.qq.com/"
	}
}

func existingTempSize(path string) int64 {
	if path == "" {
		return 0
	}
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() < 0 {
		return 0
	}
	return fi.Size()
}
