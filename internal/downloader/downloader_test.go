package downloader

import (
	"context"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// waitTaskStatus 等待任务进入期望状态，超时则测试失败。
func waitTaskStatus(t *testing.T, e *Engine, id string, want TaskStatus) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		e.mu.RLock()
		task, ok := e.tasks[id]
		status := TaskStatus("")
		if ok {
			status = task.Status
		}
		e.mu.RUnlock()

		if ok && status == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}

	e.mu.RLock()
	status := TaskStatus("<missing>")
	if e.tasks[id] != nil {
		status = e.tasks[id].Status
	}
	e.mu.RUnlock()
	t.Fatalf("任务 %s 未进入状态 %s，当前为 %s", id, want, status)
}

func taskSnapshot(e *Engine, id string) (TaskInfo, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	task, ok := e.tasks[id]
	if !ok {
		return TaskInfo{}, false
	}
	return *task, true
}

// fakeMP3 返回一段带 ID3 头的可识别音频负载
func fakeMP3(size int) []byte {
	payload := make([]byte, size)
	copy(payload, "ID3\x03\x00\x00\x00\x00\x00\x00")
	for i := 10; i < size; i++ {
		payload[i] = byte(i)
	}
	return payload
}

// fakeFLAC 构造带 STREAMINFO 的最小合法 FLAC：STREAMINFO 后接一段以帧同步码开头的音频数据
func fakeFLAC(size int) []byte {
	if size < 256 {
		size = 256
	}
	const metadataLen = 8 + 34
	payload := make([]byte, size)
	copy(payload, "fLaC")
	// 最后一个 metadata block = STREAMINFO(0)，长度 34 字节
	payload[4] = 0x80
	payload[5] = 0
	payload[6] = 0
	payload[7] = 34
	// 音频帧必须以 11111111 11111... 同步码开头
	payload[metadataLen] = 0xFF
	payload[metadataLen+1] = 0xF8
	for i := metadataLen + 2; i < size; i++ {
		payload[i] = byte(i)
	}
	return payload
}

// audioPayload 剥离 ID3v2 标签，取出真正的音频字节，用于比较内容是否一致
func audioPayload(t *testing.T, data []byte) []byte {
	t.Helper()
	if len(data) < id3v23HeaderSize || string(data[:3]) != "ID3" {
		return data
	}
	size := syncSafeInt(data[6:10])
	offset := id3v23HeaderSize + size
	if offset > len(data) {
		t.Fatalf("ID3 标签长度越界: %d > %d", offset, len(data))
	}
	return data[offset:]
}

// slowAudioServer 持续缓慢输出数据，便于测试下载中取消。
func slowAudioServer(t *testing.T) *httptest.Server {
	t.Helper()
	payload := fakeMP3(1048576)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for offset := 0; offset < len(payload); offset += 1024 {
			if _, err := w.Write(payload[offset : offset+1024]); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(10 * time.Millisecond)
		}
	}))
}

// rangeServer 模拟支持 Range 的正常音频服务：无 Range 时 200 全量，有 Range 时 206 续传。
func rangeServer(t *testing.T, payload []byte, onRequest func(rangeHeader string)) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rangeHeader := r.Header.Get("Range")
		if onRequest != nil {
			onRequest(rangeHeader)
		}
		start := 0
		if rangeHeader != "" {
			value := strings.TrimPrefix(strings.TrimSuffix(rangeHeader, "-"), "bytes=")
			parsed, err := strconv.Atoi(value)
			if err != nil || parsed < 0 || parsed >= len(payload) {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			start = parsed
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)-start))
		if start > 0 {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(payload)-1, len(payload)))
			w.WriteHeader(http.StatusPartialContent)
		}
		_, _ = w.Write(payload[start:])
	}))
}

func TestEnqueueGeneratesUniqueTaskID(t *testing.T) {
	e := NewEngine(0)
	dir := t.TempDir()

	first := e.Enqueue(&DownloadRequest{URL: "http://example.invalid/a.mp3", Title: "A", SaveDir: dir})
	second := e.Enqueue(&DownloadRequest{URL: "http://example.invalid/b.mp3", Title: "B", SaveDir: dir})

	if first.ID == "" || second.ID == "" {
		t.Fatalf("服务端应生成非空任务 ID: %q %q", first.ID, second.ID)
	}
	if first.ID == second.ID {
		t.Fatalf("不同任务不应共用 ID: %s", first.ID)
	}
	if first.Format != "mp3" {
		t.Fatalf("format 缺省应为 mp3，实际 %q", first.Format)
	}
	if filepath.Ext(first.SavePath) != ".mp3" {
		t.Fatalf("savePath 扩展名错误: %s", first.SavePath)
	}
}

func TestEnqueueKeepsSongTitleWithDots(t *testing.T) {
	e := NewEngine(0)
	task := e.Enqueue(&DownloadRequest{
		URL:      "http://example.invalid/a.mp3",
		Title:    "Mr. Blue Sky",
		Singer:   "ELO",
		FileName: "ELO - Mr. Blue Sky",
		SaveDir:  t.TempDir(),
	})
	if !strings.HasSuffix(task.SavePath, "ELO - Mr. Blue Sky.mp3") {
		t.Fatalf("歌名里的点号不应被当成扩展名剥离: %s", task.SavePath)
	}
}

func TestCancelDownloadingTaskKeepsBreakpointForResume(t *testing.T) {
	srv := slowAudioServer(t)
	defer srv.Close()

	e := NewEngine(1)
	task := e.Enqueue(&DownloadRequest{
		TaskID:  "cancel-delay",
		URL:     srv.URL + "/slow.mp3",
		Title:   "慢速测试",
		Singer:  "测试",
		Format:  "mp3",
		SaveDir: t.TempDir(),
	})

	waitTaskStatus(t, e, task.ID, StatusDownloading)

	// 等待至少写入一部分数据，确保临时文件已经产生
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if snap, ok := taskSnapshot(e, task.ID); ok && snap.DownloadedBytes > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	if !e.CancelTask(task.ID) {
		t.Fatal("下载中的任务应当允许取消")
	}
	waitTaskStatus(t, e, task.ID, StatusPaused)

	snap, _ := taskSnapshot(e, task.ID)
	if snap.ErrorMsg != "" {
		t.Fatalf("取消后不应保留错误信息: %q", snap.ErrorMsg)
	}
	if snap.Speed != "已取消" {
		t.Fatalf("取消后速度文案错误: %q", snap.Speed)
	}
	// 暂停保留断点，继续下载时才能续传
	if _, err := os.Stat(snap.tmpPath); err != nil {
		t.Fatalf("暂停后应保留断点文件: %s: %v", snap.tmpPath, err)
	}
	if _, err := os.Stat(snap.SavePath); !os.IsNotExist(err) {
		t.Fatalf("取消后不应生成最终文件: %s", snap.SavePath)
	}
}

func TestCancelPendingTaskIsSkipped(t *testing.T) {
	srv := slowAudioServer(t)
	defer srv.Close()

	e := NewEngine(1)
	running := e.Enqueue(&DownloadRequest{
		TaskID:  "blocker",
		URL:     srv.URL + "/slow.mp3",
		Title:   "占位任务",
		Format:  "mp3",
		SaveDir: t.TempDir(),
	})
	waitTaskStatus(t, e, running.ID, StatusDownloading)

	pending := e.Enqueue(&DownloadRequest{
		TaskID:  "pending-cancel",
		URL:     srv.URL + "/pending.mp3",
		Title:   "排队取消",
		Format:  "mp3",
		SaveDir: t.TempDir(),
	})
	if !e.CancelTask(pending.ID) {
		t.Fatal("排队中的任务应当允许取消")
	}

	// 给 worker 足够时间，如果逻辑有误它会开始下载并改写状态
	time.Sleep(300 * time.Millisecond)
	snap, _ := taskSnapshot(e, pending.ID)
	if snap.Status != StatusPaused {
		t.Fatalf("排队任务取消后应保持 paused，实际 %s", snap.Status)
	}
	if _, err := os.Stat(snap.tmpPath); !os.IsNotExist(err) {
		t.Fatalf("排队任务取消后不应创建临时文件: %s", snap.tmpPath)
	}

	e.CancelTask(running.ID)
	waitTaskStatus(t, e, running.ID, StatusPaused)
}

func TestCancelCompletedTaskReturnsFalse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload := fakeMP3(2048)
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	e := NewEngine(1)
	task := e.Enqueue(&DownloadRequest{
		TaskID:  "completed-cancel",
		URL:     srv.URL + "/fast.mp3",
		Title:   "完成测试",
		Singer:  "测试",
		Format:  "mp3",
		SaveDir: t.TempDir(),
	})

	waitTaskStatus(t, e, task.ID, StatusCompleted)
	if e.CancelTask(task.ID) {
		t.Fatal("已完成任务不应允许取消")
	}
}

func TestDownloadRejectsErrorPageDisguisedAsAudio(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("<html>上游错误</html>"))
	}))
	defer srv.Close()
	e := NewEngine(1)
	task := e.Enqueue(&DownloadRequest{URL: srv.URL, Title: "错误页", SaveDir: t.TempDir()})
	waitTaskStatus(t, e, task.ID, StatusError)
	snap, _ := taskSnapshot(e, task.ID)
	for _, name := range []string{snap.SavePath, snap.tmpPath} {
		if _, err := os.Stat(name); !os.IsNotExist(err) {
			t.Fatalf("错误页不应保存为文件：%s", name)
		}
	}
}

func TestDownloadRejectsEncryptedContainerURL(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		payload := fakeMP3(2048)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	e := NewEngine(1)
	task := e.Enqueue(&DownloadRequest{
		URL:     srv.URL + "/song.mflac?token=1",
		Title:   "加密格式",
		Format:  "mp3",
		SaveDir: t.TempDir(),
	})
	waitTaskStatus(t, e, task.ID, StatusError)
	snap, _ := taskSnapshot(e, task.ID)
	if !strings.Contains(snap.ErrorMsg, "加密格式") {
		t.Fatalf("应明确提示加密格式，实际: %q", snap.ErrorMsg)
	}
	if hits.Load() != 0 {
		t.Fatal("加密直链不应发起任何下载请求")
	}
}

func TestDownloadUsesHeaderFormatForExtension(t *testing.T) {
	payload := fakeFLAC(4096)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 故意返回通用类型，扩展名只能按文件头确定
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	e := NewEngine(1)
	task := e.Enqueue(&DownloadRequest{
		URL:     srv.URL + "/audio",
		Title:   "无损歌曲",
		Singer:  "测试",
		Format:  "mp3",
		SaveDir: t.TempDir(),
	})
	waitTaskStatus(t, e, task.ID, StatusCompleted)

	snap, _ := taskSnapshot(e, task.ID)
	if filepath.Ext(snap.SavePath) != ".flac" {
		t.Fatalf("应按文件头保存为 FLAC，实际: %s", snap.SavePath)
	}
	if snap.Format != "flac" {
		t.Fatalf("任务格式应更新为 flac，实际: %s", snap.Format)
	}
	data, err := os.ReadFile(snap.SavePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) < len(payload) || string(data[:4]) != "fLaC" {
		t.Fatalf("文件内容不完整: %d 字节", len(data))
	}
}

func TestDownloadAvoidsOverwritingSameName(t *testing.T) {
	payload := fakeMP3(4096)
	srv := rangeServer(t, payload, nil)
	defer srv.Close()

	e := NewEngine(2)
	dir := t.TempDir()
	var paths []string
	for i := 0; i < 2; i++ {
		task := e.Enqueue(&DownloadRequest{
			URL:      srv.URL + "/same.mp3",
			Title:    "同名歌曲",
			Singer:   "测试",
			FileName: "测试 - 同名歌曲",
			Format:   "mp3",
			SaveDir:  dir,
		})
		waitTaskStatus(t, e, task.ID, StatusCompleted)
		snap, _ := taskSnapshot(e, task.ID)
		paths = append(paths, snap.SavePath)
	}

	if paths[0] == paths[1] {
		t.Fatalf("同名文件不应互相覆盖: %s", paths[0])
	}
	if filepath.Base(paths[1]) != "测试 - 同名歌曲 (1).mp3" {
		t.Fatalf("第二个同名文件应加序号，实际: %s", filepath.Base(paths[1]))
	}
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("保存的文件不存在: %s: %v", p, err)
		}
	}
}

func TestResumeTaskContinuesFromBreakpoint(t *testing.T) {
	payload := fakeMP3(256 * 1024)
	var rangeHeaders []string
	srv := rangeServer(t, payload, func(rangeHeader string) {
		rangeHeaders = append(rangeHeaders, rangeHeader)
	})
	defer srv.Close()

	e := NewEngine(1)
	task := e.Enqueue(&DownloadRequest{
		URL:     srv.URL + "/resume.mp3",
		Title:   "续传测试",
		Format:  "mp3",
		SaveDir: t.TempDir(),
	})
	// 先暂停，避免后台 worker 与测试写断点文件竞争
	if !e.CancelTask(task.ID) {
		t.Fatal("排队任务应可暂停")
	}
	waitTaskStatus(t, e, task.ID, StatusPaused)

	partial := payload[:len(payload)/2]
	if err := os.WriteFile(task.tmpPath, partial, 0644); err != nil {
		t.Fatal(err)
	}
	if !e.ResumeTask(task.ID) {
		t.Fatal("暂停任务应可继续")
	}
	waitTaskStatus(t, e, task.ID, StatusCompleted)

	if len(rangeHeaders) == 0 || rangeHeaders[len(rangeHeaders)-1] != fmt.Sprintf("bytes=%d-", len(partial)) {
		t.Fatalf("继续下载应带上断点 Range 头，实际: %v", rangeHeaders)
	}
	snap, _ := taskSnapshot(e, task.ID)
	data, err := os.ReadFile(snap.SavePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(audioPayload(t, data)) != string(audioPayload(t, payload)) {
		t.Fatalf("续传后音频内容应与原始一致（%d vs %d 字节）", len(data), len(payload))
	}
}

func TestPauseDuringTransferThenResumeCompletes(t *testing.T) {
	payload := fakeMP3(512 * 1024)
	srv := slowAudioServer(t)
	defer srv.Close()

	e := NewEngine(1)
	task := e.Enqueue(&DownloadRequest{
		URL:     srv.URL + "/slow.mp3",
		Title:   "暂停续传",
		Format:  "mp3",
		SaveDir: t.TempDir(),
	})
	waitTaskStatus(t, e, task.ID, StatusDownloading)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if snap, ok := taskSnapshot(e, task.ID); ok && snap.DownloadedBytes > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !e.CancelTask(task.ID) {
		t.Fatal("下载中任务应可暂停")
	}
	waitTaskStatus(t, e, task.ID, StatusPaused)
	paused, _ := taskSnapshot(e, task.ID)
	resumeAt := paused.DownloadedBytes
	if resumeAt <= 0 {
		t.Fatal("暂停时应保留下载进度")
	}

	// 换一个支持 Range 的服务继续，验证是从断点续传而不是从头再来
	resumeSrv := rangeServer(t, payload, nil)
	defer resumeSrv.Close()
	e.mu.Lock()
	e.tasks[task.ID].req.URL = resumeSrv.URL + "/resume.mp3"
	e.mu.Unlock()

	if !e.ResumeTask(task.ID) {
		t.Fatal("暂停任务应可继续")
	}
	waitTaskStatus(t, e, task.ID, StatusCompleted)

	snap, _ := taskSnapshot(e, task.ID)
	data, err := os.ReadFile(snap.SavePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(audioPayload(t, data)) != string(audioPayload(t, payload)) {
		t.Fatalf("续传后音频内容应完整（%d vs %d 字节）", len(data), len(payload))
	}
}

func TestInvalidBreakpointFallsBackToFullDownload(t *testing.T) {
	payload := fakeMP3(64 * 1024)
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			// 断点不可满足，模拟服务器 416
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	e := NewEngine(1)
	task := e.Enqueue(&DownloadRequest{
		URL:     srv.URL + "/stale.mp3",
		Title:   "失效断点",
		Format:  "mp3",
		SaveDir: t.TempDir(),
	})
	// 先暂停再伪造断点，确保首次真实请求就走 Range
	if !e.CancelTask(task.ID) {
		t.Fatal("排队任务应可暂停")
	}
	waitTaskStatus(t, e, task.ID, StatusPaused)
	if err := os.WriteFile(task.tmpPath, []byte("stale-partial-data"), 0644); err != nil {
		t.Fatal(err)
	}

	if !e.ResumeTask(task.ID) {
		t.Fatal("暂停任务应可继续")
	}
	waitTaskStatus(t, e, task.ID, StatusCompleted)

	if requests.Load() != 2 {
		t.Fatalf("应回退一次全量请求，实际请求次数: %d", requests.Load())
	}
	snap, _ := taskSnapshot(e, task.ID)
	data, err := os.ReadFile(snap.SavePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(audioPayload(t, data)) != string(audioPayload(t, payload)) {
		t.Fatal("回退全量下载后音频内容应与原始一致")
	}
}

func TestExpiredURLAutoResolvesOnce(t *testing.T) {
	payload := fakeMP3(32 * 1024)
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	e := NewEngine(1)
	var resolved atomic.Int32
	e.SetURLResolver(func(ctx context.Context, req *DownloadRequest) (string, error) {
		resolved.Add(1)
		return srv.URL + "/refreshed.mp3", nil
	})

	task := e.Enqueue(&DownloadRequest{
		URL:     srv.URL + "/expired.mp3",
		Title:   "直链过期",
		Source:  "kw",
		Songmid: "123",
		Format:  "mp3",
		SaveDir: t.TempDir(),
	})
	waitTaskStatus(t, e, task.ID, StatusCompleted)

	if resolved.Load() != 1 {
		t.Fatalf("直链过期应重新取址一次，实际: %d", resolved.Load())
	}
}

func TestExpiredURLOnlyRetriesOnce(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	e := NewEngine(1)
	var resolved atomic.Int32
	e.SetURLResolver(func(ctx context.Context, req *DownloadRequest) (string, error) {
		resolved.Add(1)
		return srv.URL + "/still-expired.mp3", nil
	})

	task := e.Enqueue(&DownloadRequest{
		URL:     srv.URL + "/expired.mp3",
		Title:   "一直过期",
		Format:  "mp3",
		SaveDir: t.TempDir(),
	})
	waitTaskStatus(t, e, task.ID, StatusError)
	if resolved.Load() > 1 {
		t.Fatalf("重新取址不应无限重试，实际: %d", resolved.Load())
	}
	snap, _ := taskSnapshot(e, task.ID)
	if !strings.Contains(snap.ErrorMsg, "重新解析后仍不可用") {
		t.Fatalf("错误提示应说明重新解析也失败，实际: %q", snap.ErrorMsg)
	}
}

func TestExpiredURLReportsResolveFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusGone)
	}))
	defer srv.Close()

	e := NewEngine(1)
	e.SetURLResolver(func(ctx context.Context, req *DownloadRequest) (string, error) {
		return "", fmt.Errorf("暂未找到可用的音源直链")
	})
	task := e.Enqueue(&DownloadRequest{
		URL:     srv.URL + "/gone.mp3",
		Title:   "解析失败",
		Format:  "mp3",
		SaveDir: t.TempDir(),
	})
	waitTaskStatus(t, e, task.ID, StatusError)
	snap, _ := taskSnapshot(e, task.ID)
	if !strings.Contains(snap.ErrorMsg, "重新解析直链失败") {
		t.Fatalf("解析失败时应给出可操作的提示，实际: %q", snap.ErrorMsg)
	}
}

func TestRemoveTaskCleansBreakpoint(t *testing.T) {
	e := NewEngine(0)
	task := e.Enqueue(&DownloadRequest{
		URL:     "http://example.invalid/a.mp3",
		Title:   "清理",
		SaveDir: t.TempDir(),
	})
	e.CancelTask(task.ID)
	if err := os.WriteFile(task.tmpPath, []byte("partial"), 0644); err != nil {
		t.Fatal(err)
	}
	if !e.RemoveTask(task.ID) {
		t.Fatal("已结束任务应允许删除")
	}
	if _, ok := taskSnapshot(e, task.ID); ok {
		t.Fatal("删除后任务不应留在任务表")
	}
	if _, err := os.Stat(task.tmpPath); !os.IsNotExist(err) {
		t.Fatalf("删除任务应清理断点文件: %s", task.tmpPath)
	}
}

func TestParseContentRangeRejectsInvalidShapes(t *testing.T) {
	for _, value := range []string{"", "bytes", "bytes 0-99", "bytes 99-0/1000", "bytes 0-1000/1000", "items 0-99/1000"} {
		if _, ok := parseContentRange(value); ok {
			t.Fatalf("无效 Content-Range 不应被接受: %q", value)
		}
	}
	cr, ok := parseContentRange("bytes 100-199/1000")
	if !ok || cr.start != 100 || cr.end != 199 || cr.total != 1000 {
		t.Fatalf("合法 Content-Range 解析失败: %+v", cr)
	}
}

func TestFakeFlacFixtureIsValid(t *testing.T) {
	payload := fakeFLAC(256)
	// STREAMINFO 块长度应为 34，避免测试夹具自己写错
	if binary.BigEndian.Uint32([]byte{0, payload[5], payload[6], payload[7]}) != 34 {
		t.Fatal("测试用 FLAC 的 STREAMINFO 块长度应为 34")
	}
}
