# 本地 API

服务默认监听 `127.0.0.1:45678`（被占用时自动换端口），所有接口仅在本机可访问。

- 基础地址：`http://127.0.0.1:45678`
- 编码：JSON 使用 UTF-8
- CORS：允许任意来源（仅本地服务）
- 错误约定：业务错误通常返回 `4xx` 且响应体为纯文本错误信息

---

## GET /api/config

读取运行配置与音源脚本状态。

```json
{
  "appName": "安禾音乐下载器",
  "version": "1.4.2",
  "defaultDownloadDir": "C:\\Users\\<user>\\Music\\AnHeMusic",
  "hasScript": true,
  "scriptPath": "custom-source.js"
}
```

---

## GET /api/search

多源检索歌曲。

| 参数 | 必填 | 说明 |
| --- | --- | --- |
| `keyword` | 是 | 歌名 / 歌手 / 专辑 |
| `source` | 否 | `all`（默认）/ `tx` / `kg` / `kw` / `wy` |
| `page` | 否 | 页码，默认 1 |
| `pagesize` | 否 | 每页数量，默认 30，最大 100；`all` 模式也按该值截断 |

响应：

```json
{
  "list": [
    {
      "id": "tx_0039MnYb0qxYhV",
      "source": "tx",
      "name": "晴天",
      "singer": "周杰伦",
      "album": "叶惠美",
      "duration": 269,
      "cover": "https://y.qq.com/music/photo_new/T002R500x500M000000MkMni19ClKG.jpg",
      "songmid": "0039MnYb0qxYhV",
      "types": ["128k", "320k", "flac"]
    }
  ],
  "total": 997
}
```

```bash
curl "http://127.0.0.1:45678/api/search?keyword=%E6%99%B4%E5%A4%A9&source=tx&page=1&pagesize=5"
```

---

## GET /api/resolve

解析音频直链。服务端会依次尝试原平台、酷我、酷狗、网易云，并过滤 VIP 试听占位片段。

| 参数 | 必填 | 说明 |
| --- | --- | --- |
| `source` | 否 | 平台标识 |
| `songmid` | 否 | 平台歌曲 ID / Hash；与 `title` 至少提供一个 |
| `title` | 否 | 歌名（跨源匹配用）；与 `songmid` 至少提供一个 |
| `singer` | 否 | 歌手（跨源匹配用，建议提供） |
| `quality` | 否 | `128k` / `320k` / `flac`，默认 320k |

成功响应：

```json
{
  "url": "https://.../xxx.mp3",
  "quality": "320k",
  "format": "mp3",
  "resolver": "酷我直链"
}
```

失败示例（HTTP 404）：

```text
《晴天》暂无可下载的完整音源（VIP / 付费或版权限制），可换其他版本试试
```

缺少 `title` 与 `songmid` 时返回 HTTP 400。

---

## POST /api/probe-audio

本机同源音频验证。输入 JSON `{"url":"https://example.invalid/audio.mp3"}`，成功返回 `{"format":"mp3"}`。探测只读有限的开头字节，支持 MP3、FLAC 及用于试听的 M4A 容器，不代表整首音频已成功下载。仅接受公网 HTTP(S) 音频地址，无效或非音频响应不会进入下载队列。

---

## GET /api/lyric

抓取 LRC 歌词，按平台 ID 精确获取，失败时按歌名 + 歌手全网检索。

| 参数 | 必填 | 说明 |
| --- | --- | --- |
| `source` | 否 | 平台标识 |
| `songmid` | 否 | 平台歌曲 ID；与 `title` 至少提供一个 |
| `title` | 否 | 歌名；与 `songmid` 至少提供一个 |
| `singer` | 否 | 歌手（按歌名检索时建议提供） |

```json
{ "lyric": "[00:00.00]晴天 - 周杰伦\n[00:02.25]词：周杰伦\n..." }
```

缺少 `title` 与 `songmid` 时返回 HTTP 400。

---

## POST /api/download

创建下载任务，立即返回任务信息，实际下载异步进行。

```json
{
  "taskId": "task_1750000000000_ab12",
  "url": "https://.../xxx.mp3",
  "title": "晴天",
  "singer": "周杰伦",
  "album": "叶惠美",
  "quality": "320k",
  "format": "mp3",
  "coverUrl": "https://.../cover.jpg",
  "lyric": "[00:00.00]...",
  "saveDir": "C:\\Users\\<user>\\Music\\AnHeMusic",
  "fileName": "周杰伦 - 晴天",
  "embedCover": true,
  "embedLyrics": true,
  "saveLrcFile": false,
  "source": "tx",
  "songmid": "0039MnYb0qxYhV"
}
```

| 字段 | 说明 |
| --- | --- |
| `taskId` | 可选；缺省或重复时由服务端生成唯一 ID |
| `url` | 必填，仅支持 `http` / `https` 直链 |
| `fileName` | 可选；缺省时使用 `singer - title`，仍为空则返回 400 |
| `format` | `mp3` / `flac`，缺省为 `mp3`，决定扩展名与标签写入方式 |
| `embedCover` | 写入 `APIC` / FLAC Picture |
| `embedLyrics` | 写入 `USLT` + `SYLT` / Vorbis Comment |
| `saveLrcFile` | 额外生成同名 `.lrc` |

参数校验失败（缺 `url`、非 http/https、非法 `format`、无可用户文件名）返回 HTTP 400。

响应中的任务对象使用 `id` 字段（不是 `taskId`）：

```json
{
  "id": "task_1750000000000_ab12",
  "title": "晴天",
  "status": "pending",
  "progress": 0,
  "savePath": "C:\\Users\\<user>\\Music\\AnHeMusic\\周杰伦 - 晴天.mp3"
}
```

---

## GET /api/tasks

返回全部任务（数组）：

```json
[
  {
    "id": "task_1750000000000_ab12",
    "title": "晴天",
    "singer": "周杰伦",
    "album": "叶惠美",
    "quality": "320k",
    "format": "mp3",
    "coverUrl": "https://.../cover.jpg",
    "savePath": "C:\\Users\\<user>\\Music\\AnHeMusic\\周杰伦 - 晴天.mp3",
    "status": "completed",
    "progress": 100,
    "downloadedBytes": 10500000,
    "totalBytes": 10500000,
    "speed": "已完成",
    "createdAt": 1750000000
  }
]
```

`status` 取值：`pending` / `downloading` / `tagging` / `completed` / `error` / `paused`。

> `format` 与 `savePath` 在下载完成后按**实际音频文件头**修正（例如请求 mp3 但上游是 FLAC，会保存为 `.flac`）。

---

## 任务操作接口

四个接口请求体相同，响应均为 `{ "success": bool }`，缺少 `id` 时返回 HTTP 400。

```json
{ "id": "task_1750000000000_ab12" }
```

| 接口 | 作用 | 可用状态 |
| --- | --- | --- |
| `POST /api/cancel-task` | 暂停任务，保留断点文件，状态变为 `paused` | `pending` / `downloading` |
| `POST /api/resume-task` | 从断点续传（`Range`），状态回到 `pending` | `paused` |
| `POST /api/retry-task` | 丢弃半成品后重新下载 | `error` |
| `POST /api/remove-task` | 删除任务记录并清理断点文件 | 非运行中 |

状态不符时返回 `{ "success": false }`，前端按返回值提示，不视为接口错误。

---

## /api/source-script

| 方法 | 说明 |
| --- | --- |
| `GET` | 返回当前音源脚本源码（`application/javascript`） |
| `POST` | 请求体为原始 JS 文本，保存为 `custom-source.js` 并设为当前脚本 |
| `DELETE` | 删除自定义脚本，回退内置音源 |

POST 成功响应：

```json
{ "success": true, "path": "custom-source.js", "size": 38858 }
```

```bash
curl -X POST --data-binary @my-source.js \
  -H "Content-Type: application/javascript" \
  http://127.0.0.1:45678/api/source-script
```

---

## GET /api/select-dir

调起原生 Windows 目录选择器，返回：

```json
{ "selectedDir": "D:\\Music" }
```

用户取消时 `selectedDir` 为空字符串。

---

## POST /api/open-folder

在资源管理器中打开目录或选中文件。

```json
{ "path": "C:\\Users\\<user>\\Music\\AnHeMusic\\周杰伦 - 晴天.mp3" }
```

响应：`{ "success": true }`。
