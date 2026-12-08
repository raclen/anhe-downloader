package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"anhe-downloader/internal/audiocheck"
)

var carrierGradeNAT = netip.MustParsePrefix("100.64.0.0/10")
var globalIPv6 = netip.MustParsePrefix("2000::/3")
var sixToFour = netip.MustParsePrefix("2002::/16")
var teredo = netip.MustParsePrefix("2001::/32")

func isPublicMediaIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !carrierGradeNAT.Contains(ip) &&
		(ip.Is4() || globalIPv6.Contains(ip) && !sixToFour.Contains(ip) && !teredo.Contains(ip))
}

func mediaURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 8192 || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil {
		return nil, errors.New("无效的音频地址")
	}
	if port := u.Port(); port != "" && !(u.Scheme == "https" && port == "443") && !(u.Scheme == "http" && port == "80") {
		return nil, errors.New("不支持的音频端口")
	}
	return u, nil
}

// 连接的是刚检查过的公网 IP；重定向也经过同一限制，不把探测接口变成内网代理。
func dialPublicMedia(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	dialer := net.Dialer{Timeout: 2 * time.Second}
	for _, ip := range ips {
		if !isPublicMediaIP(ip) {
			continue
		}
		if conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port)); err == nil {
			return conn, nil
		}
	}
	return nil, errors.New("未能连接公网音频地址")
}

var mediaProbeClient = &http.Client{
	Timeout: 5 * time.Second,
	Transport: &http.Transport{
		DialContext: dialPublicMedia, ForceAttemptHTTP2: true, MaxIdleConns: 16, IdleConnTimeout: 30 * time.Second,
	},
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > 5 {
			return errors.New("音频地址重定向次数过多")
		}
		_, err := mediaURL(req.URL.String())
		return err
	},
}

type audioProbe struct {
	Format string `json:"format"`
	Size   int64  `json:"-"`
}

func probeAudio(ctx context.Context, client *http.Client, rawURL string) (audioProbe, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	get := func(ranged bool) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")
		if ranged {
			req.Header.Set("Range", "bytes=0-511")
		}
		return client.Do(req)
	}
	resp, err := get(true)
	if err == nil && resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		resp.Body.Close()
		resp, err = get(false)
	}
	if err != nil {
		return audioProbe{}, errors.New("音频探测网络失败或超时")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return audioProbe{}, fmt.Errorf("音频服务返回 HTTP %d", resp.StatusCode)
	}
	size := resp.ContentLength
	if resp.StatusCode == http.StatusPartialContent {
		rangeHeader := resp.Header.Get("Content-Range")
		part, total, found := strings.Cut(rangeHeader, "/")
		end, validRange := strings.CutPrefix(part, "bytes 0-")
		lastByte, rangeErr := strconv.ParseInt(end, 10, 64)
		if !found || !validRange || rangeErr != nil || lastByte < 0 {
			return audioProbe{}, errors.New("音频分段响应无效")
		}
		size = -1
		if total != "*" {
			size, err = strconv.ParseInt(total, 10, 64)
			if err != nil || size <= lastByte {
				return audioProbe{}, errors.New("音频分段响应无效")
			}
		}
	}
	_, format, err := audiocheck.ReadPrefix(resp.Body)
	if err != nil || format == "" {
		return audioProbe{}, errors.New("响应没有可识别的音频文件头")
	}
	return audioProbe{Format: format, Size: size}, nil
}

func handleProbeAudio(client *http.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "不支持的请求方法", http.StatusMethodNotAllowed)
			return
		}
		// WebView 和本地开发页面走同源 API；不能让其他站点调用原生探测。
		host := r.Host
		if name, _, err := net.SplitHostPort(host); err == nil {
			host = name
		}
		ip, _ := netip.ParseAddr(strings.Trim(host, "[]"))
		origin := r.Header.Get("Origin")
		if (host != "localhost" && !ip.IsLoopback()) || (origin != "" && origin != "http://"+r.Host) ||
			r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			http.Error(w, "仅允许本机同源音频探测", http.StatusForbidden)
			return
		}
		kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || kind != "application/json" {
			http.Error(w, "音频探测仅接收 JSON", http.StatusUnsupportedMediaType)
			return
		}
		var input struct{ URL string }
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 12<<10)).Decode(&input); err != nil {
			http.Error(w, "音频探测请求无效", http.StatusBadRequest)
			return
		}
		u, err := mediaURL(strings.TrimSpace(input.URL))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		result, err := probeAudio(r.Context(), client, u.String())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		writeJSON(w, result)
	}
}
