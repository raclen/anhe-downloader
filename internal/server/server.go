package server

import (
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"anhe-downloader/internal/downloader"
)

// 应用名称与版本集中定义，避免界面、接口与提示文案各自维护一份
const (
	appName    = "安禾音乐下载器"
	appVersion = "1.4.2"
)

type Server struct {
	engine            *downloader.Engine
	embedFS           fs.FS
	scriptMu          sync.RWMutex
	scriptPath        string
	bundledScriptPath string
	customScriptPath  string
	musicDir          string
	defaultDir        string
}

func NewServer(engine *downloader.Engine, embedFS fs.FS, scriptPath string) *Server {
	// 默认音乐下载目录：用户的 Music 目录下的 AnHeMusic
	home, err := os.UserHomeDir()
	defaultMusicDir := filepath.Join(".", "AnHeMusic")
	if err == nil && strings.TrimSpace(home) != "" {
		defaultMusicDir = filepath.Join(home, "Music", "AnHeMusic")
	}
	_ = os.MkdirAll(defaultMusicDir, 0755)

	// 直链过期（401/403/410）时由后端重新解析一次，避免长队列里旧直链集体失效
	if engine != nil {
		engine.SetURLResolver(func(ctx context.Context, req *downloader.DownloadRequest) (string, error) {
			result, err := resolveAudio(ctx, req.Source, req.Songmid, req.Title, req.Singer, req.Quality)
			if err != nil || result == nil {
				return "", err
			}
			return result.URL, nil
		})
	}

	customScriptPath := filepath.Join(filepath.Dir(scriptPath), "custom-source.js")
	bundledScriptPath := filepath.Join(filepath.Dir(scriptPath), "长青SVIP音源v1.3.0.protected.js")

	return &Server{
		engine:            engine,
		embedFS:           embedFS,
		scriptPath:        scriptPath,
		bundledScriptPath: bundledScriptPath,
		customScriptPath:  customScriptPath,
		defaultDir:        defaultMusicDir,
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// API 路由
	mux.HandleFunc("/api/config", s.handleConfig)
	mux.HandleFunc("/api/search", s.handleSearch)
	mux.HandleFunc("/api/resolve", s.handleResolve)
	mux.HandleFunc("/api/probe-audio", handleProbeAudio(mediaProbeClient))
	mux.HandleFunc("/api/lyric", s.handleLyric)
	mux.HandleFunc("/api/select-dir", s.handleSelectDir)
	mux.HandleFunc("/api/open-folder", s.handleOpenFolder)
	mux.HandleFunc("/api/source-script", s.handleSourceScript)
	mux.HandleFunc("/api/download", s.handleDownload)
	mux.HandleFunc("/api/tasks", s.handleTasks)
	mux.HandleFunc("/api/cancel-task", s.handleCancelTask)
	mux.HandleFunc("/api/resume-task", s.handleResumeTask)
	mux.HandleFunc("/api/retry-task", s.handleRetryTask)
	mux.HandleFunc("/api/remove-task", s.handleRemoveTask)

	// 前端静态文件托管
	if s.embedFS != nil {
		fileServer := http.FileServer(http.FS(s.embedFS))
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			path := strings.TrimPrefix(r.URL.Path, "/")
			if path == "" {
				path = "index.html"
			}
			// 如果文件在 embedFS 中不存在，重定向回 index.html (SPA 支持)
			if f, err := s.embedFS.Open(path); err != nil {
				r.URL.Path = "/"
			} else {
				_ = f.Close()
			}
			fileServer.ServeHTTP(w, r)
		})
	}

	return s.corsMiddleware(mux)
}

func (s *Server) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")

		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusOK)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	scriptPath := s.currentScriptPath()
	resp := map[string]interface{}{
		"defaultDownloadDir": s.defaultDir,
		"hasScript":          fileExists(scriptPath),
		"scriptPath":         scriptPath,
		"version":            appVersion,
		"appName":            appName,
	}
	writeJSON(w, resp)
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	keyword := strings.TrimSpace(r.URL.Query().Get("keyword"))
	if keyword == "" {
		writeJSON(w, SearchResponse{List: []SearchSong{}, Total: 0})
		return
	}
	source := strings.TrimSpace(r.URL.Query().Get("source"))
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	pageSize, _ := strconv.Atoi(r.URL.Query().Get("pagesize"))
	if pageSize < 1 || pageSize > 100 {
		pageSize = 30
	}

	var list []SearchSong
	var total int
	var err error

	switch source {
	case "kg":
		list, total, err = searchKuGou(keyword, page, pageSize)
	case "kw":
		list, total, err = searchKuWo(keyword, page, pageSize)
	case "wy":
		list, total, err = searchNetEase(keyword, page, pageSize)
	case "tx":
		list, total, err = searchTencent(keyword, page, pageSize)
	case "all":
		fallthrough
	default:
		list, total = searchAllSources(keyword, page, pageSize)
	}

	if err != nil && len(list) == 0 {
		// 仅全网聚合模式降级；指定单一平台时直接返回空，避免串源展示
		if source == "all" || source == "" {
			list, total = searchAllSources(keyword, page, pageSize)
		}
	}

	writeJSON(w, SearchResponse{
		List:  list,
		Total: total,
	})
}

func (s *Server) handleSourceScript(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		scriptPath := s.currentScriptPath()
		kind := "builtin"
		if filepath.Clean(scriptPath) == filepath.Clean(s.customScriptPath) {
			kind = "custom"
		}
		data, err := os.ReadFile(scriptPath)
		if err != nil {
			// 尝试当前目录长青音源
			data, err = os.ReadFile("长青SVIP音源v1.3.0.protected.js")
			kind = "builtin"
		}
		if err != nil {
			http.Error(w, "未找到音源脚本: "+err.Error(), http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.Header().Set("X-Anhe-Source-Kind", kind)
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(data)

	case http.MethodPost:
		body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		if err != nil {
			http.Error(w, "读取上传脚本失败: "+err.Error(), http.StatusBadRequest)
			return
		}
		if len(strings.TrimSpace(string(body))) == 0 {
			http.Error(w, "音源脚本内容为空", http.StatusBadRequest)
			return
		}

		target := s.customScriptPath
		tmp := target + ".tmp"
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			http.Error(w, "创建音源目录失败: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if err := os.WriteFile(tmp, body, 0644); err != nil {
			http.Error(w, "写入音源脚本失败: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if err := os.Rename(tmp, target); err != nil {
			_ = os.Remove(tmp)
			http.Error(w, "保存音源脚本失败: "+err.Error(), http.StatusInternalServerError)
			return
		}

		s.scriptMu.Lock()
		s.scriptPath = target
		s.scriptMu.Unlock()

		writeJSON(w, map[string]interface{}{
			"success": true,
			"path":    target,
			"size":    len(body),
		})

	case http.MethodDelete:
		if err := os.Remove(s.customScriptPath); err != nil && !os.IsNotExist(err) {
			http.Error(w, "删除自定义音源失败: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.scriptMu.Lock()
		s.scriptPath = s.bundledScriptPath
		s.scriptMu.Unlock()
		writeJSON(w, map[string]interface{}{
			"success": true,
			"path":    s.bundledScriptPath,
		})

	default:
		w.Header().Set("Allow", "GET, POST, DELETE")
		http.Error(w, "不支持的请求方法", http.StatusMethodNotAllowed)
	}
}

func (s *Server) currentScriptPath() string {
	s.scriptMu.RLock()
	defer s.scriptMu.RUnlock()
	return s.scriptPath
}

func (s *Server) handleLyric(w http.ResponseWriter, r *http.Request) {
	source := strings.TrimSpace(r.URL.Query().Get("source"))
	songmid := strings.TrimSpace(r.URL.Query().Get("songmid"))
	title := strings.TrimSpace(r.URL.Query().Get("title"))
	singer := strings.TrimSpace(r.URL.Query().Get("singer"))
	if songmid == "" && title == "" {
		http.Error(w, "缺少 title 或 songmid，无法获取歌词", http.StatusBadRequest)
		return
	}
	lrc := downloader.FetchLyric(source, songmid, title, singer)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"lyric": lrc,
	})
}

func (s *Server) handleSelectDir(w http.ResponseWriter, r *http.Request) {
	// 调用 Windows 原生 COM IFileOpenDialog 对话框，无 CMD 窗口，无中文乱码
	dir, err := SelectFolderNative("请选择音乐保存目录")
	if err != nil {
		log.Printf("选择目录异常: %v", err)
	}
	// 用户取消选择时返回空字符串，前端保持原配置不变
	if strings.TrimSpace(dir) == "" {
		writeJSON(w, map[string]string{"selectedDir": ""})
		return
	}
	writeJSON(w, map[string]string{"selectedDir": dir})
}

func (s *Server) handleOpenFolder(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	target := body.Path
	if target == "" {
		target = s.defaultDir
	}
	target = filepath.Clean(target)

	// 存在文件则选中文件，否则打开目录
	if fi, err := os.Stat(target); err == nil {
		if fi.IsDir() {
			_ = exec.Command("explorer.exe", target).Start()
		} else {
			_ = exec.Command("explorer.exe", "/select,", target).Start()
		}
	} else {
		parent := filepath.Dir(target)
		_ = os.MkdirAll(parent, 0755)
		_ = exec.Command("explorer.exe", parent).Start()
	}

	writeJSON(w, map[string]bool{"success": true})
}

func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	var req downloader.DownloadRequest
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// 基础参数校验，避免空任务 / 空 URL / 非法格式写入任务表
	req.URL = strings.TrimSpace(req.URL)
	if req.URL == "" {
		http.Error(w, "缺少音频直链 url", http.StatusBadRequest)
		return
	}
	parsedURL, err := url.Parse(req.URL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		http.Error(w, "音频直链格式不正确，仅支持 http/https", http.StatusBadRequest)
		return
	}

	// format 只是期望值，最终扩展名以下载到的文件头为准；这里只拦截明显非法的输入
	req.Format = strings.ToLower(strings.TrimSpace(req.Format))
	if req.Format == "" {
		req.Format = "mp3"
	}
	if !downloader.IsSupportedFormat(req.Format) {
		http.Error(w, "不支持的音频格式，仅支持 mp3 / flac / m4a / aac / ogg / opus / wav", http.StatusBadRequest)
		return
	}

	req.FileName = strings.TrimSpace(req.FileName)
	if req.FileName == "" {
		parts := make([]string, 0, 2)
		if singer := strings.TrimSpace(req.Singer); singer != "" {
			parts = append(parts, singer)
		}
		if title := strings.TrimSpace(req.Title); title != "" {
			parts = append(parts, title)
		}
		req.FileName = strings.Join(parts, " - ")
	}
	if req.FileName == "" || strings.Trim(req.FileName, ". ") == "" {
		http.Error(w, "缺少有效文件名（fileName 或 title / singer）", http.StatusBadRequest)
		return
	}

	if req.SaveDir == "" {
		req.SaveDir = s.defaultDir
	}

	task := s.engine.Enqueue(&req)
	writeJSON(w, task)
}

func (s *Server) handleTasks(w http.ResponseWriter, r *http.Request) {
	tasks := s.engine.GetTasks()
	writeJSON(w, tasks)
}

func (s *Server) handleCancelTask(w http.ResponseWriter, r *http.Request) {
	s.handleTaskAction(w, r, s.engine.CancelTask)
}

// handleResumeTask 继续已暂停的任务，沿用磁盘断点续传。
func (s *Server) handleResumeTask(w http.ResponseWriter, r *http.Request) {
	s.handleTaskAction(w, r, s.engine.ResumeTask)
}

// handleRetryTask 重试失败任务：丢弃半成品后重新下载。
func (s *Server) handleRetryTask(w http.ResponseWriter, r *http.Request) {
	s.handleTaskAction(w, r, s.engine.RetryTask)
}

// handleRemoveTask 删除已结束的任务记录，并清理遗留断点文件。
func (s *Server) handleRemoveTask(w http.ResponseWriter, r *http.Request) {
	s.handleTaskAction(w, r, s.engine.RemoveTask)
}

// handleTaskAction 统一解析任务 id 并返回 { success: bool } 结果。
func (s *Server) handleTaskAction(w http.ResponseWriter, r *http.Request, action func(string) bool) {
	var body struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	body.ID = strings.TrimSpace(body.ID)
	if body.ID == "" {
		http.Error(w, "缺少任务 id", http.StatusBadRequest)
		return
	}

	writeJSON(w, map[string]bool{"success": action(body.ID)})
}

func writeJSON(w http.ResponseWriter, data interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(data)
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
