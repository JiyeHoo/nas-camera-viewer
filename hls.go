package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"
)

const (
	playlistLimit = 1 << 20
	mediaLimit    = 64 << 20
	redirectLimit = 2
)

var (
	uriAttribute = regexp.MustCompile(`([,:]URI=)"([^"]+)"`)
	byteRange    = regexp.MustCompile(`^bytes=(?:[0-9]{1,12}-[0-9]{0,12}|-[0-9]{1,12})$`)
)

func safePath(reference *url.URL) bool {
	lower := strings.ToLower(reference.EscapedPath())
	if strings.ContainsAny(reference.Path, "\\%\x00\r\n") ||
		strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") {
		return false
	}
	for _, part := range strings.Split(reference.Path, "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	return strings.HasPrefix(reference.Path, "/")
}

func withinStream(base, target *url.URL) bool {
	directory := strings.TrimSuffix(path.Dir(base.Path), "/") + "/"
	return target.Scheme == base.Scheme && target.Host == base.Host &&
		target.User == nil && target.Fragment == "" && safePath(target) &&
		strings.HasPrefix(target.Path, directory) && len(target.RequestURI()) <= 2048
}

func (v *viewer) signedReference(base, current *url.URL, cameraID, raw string, playlist bool) (string, error) {
	target, err := current.Parse(raw)
	if err != nil || !withinStream(base, target) {
		return "", errors.New("HLS media points outside the configured stream directory")
	}
	kind := byte('m')
	extension := strings.ToLower(path.Ext(target.Path))
	if playlist || strings.HasSuffix(strings.ToLower(target.Path), ".m3u8") {
		kind = 'p'
		extension = ".m3u8"
	} else {
		switch extension {
		case ".ts", ".mp4", ".m4s", ".cmfv", ".cmfa", ".aac", ".mp3", ".vtt", ".webvtt":
		default:
			extension = ".bin"
		}
	}
	plaintext := append([]byte{kind}, []byte(target.RequestURI())...)
	sealed := v.sealer.Seal(nil, nil, plaintext, []byte(cameraID+"\n"+base.String()))
	return v.mount + "/streams/" + cameraID + "/" + base64.RawURLEncoding.EncodeToString(sealed) + extension, nil
}

func (v *viewer) openReference(base *url.URL, cameraID, token string) (*url.URL, bool, error) {
	if token == "index.m3u8" {
		return base, true, nil
	}
	if len(token) > 3000 {
		return nil, false, errors.New("HLS reference too large")
	}
	sealed, err := base64.RawURLEncoding.DecodeString(strings.TrimSuffix(token, path.Ext(token)))
	if err != nil {
		return nil, false, err
	}
	decoded, err := v.sealer.Open(nil, nil, sealed, []byte(cameraID+"\n"+base.String()))
	if err != nil || len(decoded) < 2 {
		return nil, false, errors.New("invalid HLS reference")
	}
	target, err := base.Parse(string(decoded[1:]))
	if err != nil || !withinStream(base, target) {
		return nil, false, errors.New("invalid HLS reference")
	}
	return target, decoded[0] == 'p', nil
}

func (v *viewer) rewritePlaylist(body string, base, current *url.URL, id string) (string, error) {
	lines := strings.Split(body, "\n")
	if strings.TrimRight(lines[0], "\r") != "#EXTM3U" {
		return "", errors.New("invalid HLS playlist")
	}
	nextPlaylist := false
	for index, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		switch {
		case line == "":
			continue
		case !strings.HasPrefix(line, "#"):
			rewritten, err := v.signedReference(base, current, id, line, nextPlaylist)
			if err != nil {
				return "", err
			}
			lines[index] = rewritten
			nextPlaylist = false
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			nextPlaylist = true
		case strings.HasPrefix(line, "#EXT-X-DEFINE:") || strings.HasPrefix(line, "#EXT-X-CONTENT-STEERING:"):
			return "", errors.New("unsupported HLS variable or steering tag")
		case strings.Contains(line, "URI="):
			var rewriteErr error
			lines[index] = uriAttribute.ReplaceAllStringFunc(line, func(attribute string) string {
				pieces := uriAttribute.FindStringSubmatch(attribute)
				playlist := strings.HasPrefix(line, "#EXT-X-MEDIA:") ||
					strings.HasPrefix(line, "#EXT-X-I-FRAME-STREAM-INF:") ||
					strings.HasPrefix(line, "#EXT-X-RENDITION-REPORT:")
				reference, err := v.signedReference(base, current, id, pieces[2], playlist)
				if err != nil {
					rewriteErr = err
					return attribute
				}
				return pieces[1] + "\"" + reference + "\""
			})
			if rewriteErr != nil {
				return "", rewriteErr
			}
		}
	}
	return strings.Join(lines, "\n"), nil
}

func (v *viewer) stream(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cameras, err := v.cameras()
	if err != nil {
		http.Error(w, "未能读取摄像头配置", http.StatusServiceUnavailable)
		return
	}
	for _, camera := range cameras {
		if camera.ID == id {
			base, _ := parseHLSURL(camera.HLSURL)
			if base == nil || isGo2RTCCamera(id) && (!isGo2RTCHLSBase(base) || base.Query().Get("src") != id) {
				http.NotFound(w, r)
				return
			}
			v.serveHLS(w, r, base, id)
			return
		}
	}
	http.NotFound(w, r)
}

func (v *viewer) serveHLS(w http.ResponseWriter, r *http.Request, base *url.URL, id string) {
	reference := r.PathValue("reference")
	fetchBase := base
	if reference == "video-only.m3u8" && isGo2RTCCamera(id) && isGo2RTCHLSBase(base) {
		alternate := *base
		query := alternate.Query()
		query.Set("mp4", "")
		alternate.RawQuery = query.Encode()
		fetchBase = &alternate
		reference = "index.m3u8"
	}
	upstream, playlist, err := v.openReference(fetchBase, id, reference)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if isGo2RTCCamera(id) {
		if !playlist {
			v.serveGo2RTCAsset(w, r, base, upstream)
			return
		}
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			return
		}
	}
	root := reference == "index.m3u8" && r.Method == http.MethodGet
	timeout := 25 * time.Second
	if root && isGo2RTCCamera(id) {
		timeout = 40 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	response, err := v.fetchHLS(ctx, r, fetchBase, upstream, playlist)
	if err != nil {
		if root && r.Context().Err() == nil {
			v.observeCamera(id, base.String(), false)
		}
		http.Error(w, "无法连接 EasyNVR 视频流", http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK && (playlist || response.StatusCode != http.StatusPartialContent) {
		if root {
			v.observeCamera(id, base.String(), false)
		}
		if !playlist && response.StatusCode == http.StatusRequestedRangeNotSatisfiable {
			w.Header().Set("Content-Range", response.Header.Get("Content-Range"))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		http.Error(w, "EasyNVR 视频流未就绪或需要授权", http.StatusBadGateway)
		return
	}
	if playlist {
		ok := v.servePlaylist(w, r, response, base, response.Request.URL, id)
		if root && r.Context().Err() == nil {
			v.observeCamera(id, base.String(), ok)
		}
		return
	}
	serveMedia(w, response, response.Request.URL)
}

func (v *viewer) fetchHLS(ctx context.Context, incoming *http.Request, base, current *url.URL, playlist bool) (*http.Response, error) {
	go2rtc := isGo2RTCHLSBase(base)
	for attempt := 0; ; attempt++ {
		request, err := http.NewRequestWithContext(ctx, incoming.Method, current.String(), nil)
		if err != nil {
			return nil, err
		}
		if go2rtc {
			if current.String() != base.String() {
				_, _, valid := go2rtcHLSAsset(base, current)
				if !valid || playlist != (current.Path == go2rtcMediaPath) {
					return nil, errors.New("go2rtc HLS reference is outside the managed media paths")
				}
			}
			if v.go2rtc != nil && !v.go2rtc.authorize(request) {
				return nil, errors.New("go2rtc HLS origin does not belong to the managed process")
			}
		}
		if rangeValue := incoming.Header.Get("Range"); !playlist && byteRange.MatchString(rangeValue) {
			request.Header.Set("Range", rangeValue)
		}
		client := v.client
		if go2rtc && current.String() == base.String() && v.go2rtcMasterClient != nil {
			client = v.go2rtcMasterClient
		}
		response, err := client.Do(request)
		if err != nil {
			return nil, err
		}
		switch response.StatusCode {
		case 301, 302, 303, 307, 308:
		default:
			return response, nil
		}
		next, err := response.Location()
		response.Body.Close()
		// EasyNVR appends an HLS session ID in a redirect. Keep the follow-up
		// request within the same origin and directory as the configured stream.
		if err != nil || attempt >= redirectLimit || !withinStream(base, next) {
			return nil, errors.New("HLS redirect is outside the stream directory or exceeds the limit")
		}
		current = next
	}
}

func (v *viewer) servePlaylist(w http.ResponseWriter, r *http.Request, response *http.Response, base, upstream *url.URL, id string) bool {
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		return true
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, playlistLimit+1))
	if err != nil || len(body) > playlistLimit {
		http.Error(w, "无法读取 HLS 播放列表", http.StatusBadGateway)
		return false
	}
	rewritten, err := v.rewritePlaylist(string(body), base, upstream, id)
	if err != nil {
		http.Error(w, "返回内容不是兼容的 HLS 播放列表", http.StatusBadGateway)
		return false
	}
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	fmt.Fprint(w, rewritten)
	return true
}

func serveMedia(w http.ResponseWriter, response *http.Response, upstream *url.URL) {
	contentType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	switch contentType {
	case "", "application/octet-stream", "binary/octet-stream":
		switch strings.ToLower(path.Ext(upstream.Path)) {
		case ".ts":
			contentType = "video/mp2t"
		case ".mp4", ".m4s", ".cmfv", ".cmfa":
			contentType = "video/mp4"
		case ".aac":
			contentType = "audio/aac"
		case ".vtt", ".webvtt":
			contentType = "text/vtt"
		default:
			contentType = "application/octet-stream"
		}
	case "video/mp2t", "video/mp4", "audio/mp4", "audio/aac", "audio/mpeg", "text/vtt", "application/mp4":
	default:
		http.Error(w, "HLS 媒体类型不受支持", http.StatusBadGateway)
		return
	}
	if response.ContentLength > mediaLimit {
		http.Error(w, "HLS 媒体文件过大", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", contentType)
	for _, field := range []string{"Accept-Ranges", "Content-Range", "Content-Length"} {
		if value := response.Header.Get(field); value != "" {
			w.Header().Set(field, value)
		}
	}
	w.WriteHeader(response.StatusCode)
	io.Copy(w, io.LimitReader(response.Body, mediaLimit))
}
