package main

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

var (
	errProbeAddress = errors.New("请粘贴 EasyNVR 的局域网 HLS 地址，地址需指向 .m3u8 播放列表")
	errProbeNetwork = errors.New("NAS 连不到这个地址，请检查 EasyNVR 是否启动，以及两台设备能否在局域网通信")
	errProbeAuth    = errors.New("这个播放地址未通过授权，请从 EasyNVR 重新复制有效的 HLS 分享地址")
	errProbeFormat  = errors.New("没有收到 HLS 播放列表，请确认已开启 HLS，并复制 HLS 一行的地址")
	errProbeMedia   = errors.New("通道暂时没有可用画面，请在 EasyNVR 确认设备在线后再测试")
	errProbeOrigin  = errors.New("播放列表指向其他地址，请从同一 EasyNVR 服务复制 HLS 分享地址")
)

func (v *viewer) probeCamera(w http.ResponseWriter, r *http.Request) {
	var body struct {
		HLSURL string `json:"hlsUrl"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	start := time.Now()
	reply := struct {
		OK        bool   `json:"ok"`
		ElapsedMS int64  `json:"elapsedMs"`
		Message   string `json:"message"`
	}{}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	err := v.probeHLS(ctx, strings.TrimSpace(body.HLSURL))
	reply.ElapsedMS = time.Since(start).Milliseconds()
	if err == nil {
		reply.OK = true
		reply.Message = "已从 NAS 加载首个视频分片，可以继续添加。"
	} else {
		reply.Message = err.Error()
	}
	writeJSON(w, http.StatusOK, reply)
}

func (v *viewer) probeHLS(ctx context.Context, raw string) error {
	base, err := parseHLSURL(raw)
	if err != nil {
		return errProbeAddress
	}
	// An on-demand stream may have no segments on the first successful poll.
	for attempt := 0; attempt < 3; attempt++ {
		err = v.probePlaylist(ctx, base)
		if !errors.Is(err, errProbeMedia) || attempt == 2 {
			return err
		}
		timer := time.NewTimer(900 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return errProbeMedia
		case <-timer.C:
		}
	}
	return errProbeMedia
}

func (v *viewer) probePlaylist(ctx context.Context, base *url.URL) error {
	current := base
	request := &http.Request{Method: http.MethodGet}
	for depth := 0; depth < 4; depth++ {
		response, err := v.fetchHLS(ctx, request, base, current, true)
		if err != nil {
			return errProbeNetwork
		}
		if response.StatusCode != http.StatusOK {
			response.Body.Close()
			if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
				return errProbeAuth
			}
			return errProbeFormat
		}
		body, err := io.ReadAll(io.LimitReader(response.Body, playlistLimit+1))
		response.Body.Close()
		if err != nil || len(body) > playlistLimit {
			return errProbeFormat
		}
		reference, playlist, err := probeReference(string(body))
		if err != nil {
			return err
		}
		current, err = response.Request.URL.Parse(reference)
		if err != nil || !withinStream(base, current) {
			return errProbeOrigin
		}
		if !playlist {
			return v.probeSegment(ctx, base, current)
		}
	}
	return errProbeFormat
}

func probeReference(body string) (uri string, playlist bool, err error) {
	lines := strings.Split(body, "\n")
	if strings.TrimRight(lines[0], "\r") != "#EXTM3U" {
		return "", false, errProbeFormat
	}
	hasDuration := false
	for _, raw := range lines[1:] {
		line := strings.TrimSpace(raw)
		switch {
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			playlist = true
		case strings.HasPrefix(line, "#EXTINF:"):
			hasDuration = true
		case line != "" && !strings.HasPrefix(line, "#"):
			if playlist || strings.EqualFold(path.Ext(strings.SplitN(line, "?", 2)[0]), ".m3u8") {
				return line, true, nil
			}
			if !hasDuration {
				return "", false, errProbeFormat
			}
			return line, false, nil
		}
	}
	return "", false, errProbeMedia
}

func (v *viewer) probeSegment(ctx context.Context, base, target *url.URL) error {
	request := &http.Request{Method: http.MethodGet}
	response, err := v.fetchHLS(ctx, request, base, target, false)
	if err != nil {
		return errProbeMedia
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		return errProbeAuth
	}
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusPartialContent {
		return errProbeMedia
	}
	content, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if strings.HasPrefix(content, "text/") || content == "application/json" || content == "application/xhtml+xml" {
		return errProbeMedia
	}
	prefix, err := io.ReadAll(io.LimitReader(response.Body, 256))
	trimmed := strings.TrimSpace(string(prefix))
	if err != nil || len(prefix) == 0 || strings.HasPrefix(trimmed, "<") || strings.HasPrefix(trimmed, "#EXTM3U") {
		return errProbeMedia
	}
	return nil
}
