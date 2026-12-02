package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	go2rtcMasterPath = "/api/stream.m3u8"
	go2rtcMediaPath  = "/api/hls/playlist.m3u8"
	go2rtcInitPath   = "/api/hls/init.mp4"
	go2rtcMP4Path    = "/api/hls/segment.m4s"
	go2rtcTSPath     = "/api/hls/segment.ts"

	go2rtcLiveMaxSessions = 12
	go2rtcLiveSessionSize = 8 << 20
	go2rtcLiveAssetSize   = 4 << 20
)

var (
	go2rtcHLSSessionID = regexp.MustCompile(`^[A-Za-z0-9]{8}$`)
	errGo2RTCLiveRange = errors.New("go2rtc fragment outside the live session")
	errGo2RTCNoMaster  = errors.New("接入服务暂未建立摄像头视频会话")
	errGo2RTCNoVideo   = errors.New("摄像头还未提供可播放的视频轨道")
	errGo2RTCNoInit    = errors.New("已收到摄像头数据，但视频初始化片段不可用")
	errGo2RTCExpired   = errors.New("摄像头视频会话已失效")
)

func isGo2RTCHLSBase(base *url.URL) bool {
	if base == nil || base.Scheme != "http" || base.Hostname() != "127.0.0.1" ||
		base.Port() == "" || base.Path != go2rtcMasterPath || base.RawPath != "" ||
		base.User != nil || base.Fragment != "" {
		return false
	}
	query, err := url.ParseQuery(base.RawQuery)
	return err == nil && len(query) == 2 && len(query["src"]) == 1 &&
		isGo2RTCCamera(query.Get("src")) && len(query["mp4"]) == 1 &&
		(query.Get("mp4") == "" || query.Get("mp4") == "all")
}

func go2rtcHLSAsset(base, target *url.URL) (session string, sequence uint64, valid bool) {
	if target == nil || target.RawPath != "" || !withinStream(base, target) {
		return "", 0, false
	}
	query, err := url.ParseQuery(target.RawQuery)
	if err != nil || len(query["id"]) != 1 || !go2rtcHLSSessionID.MatchString(query.Get("id")) {
		return "", 0, false
	}
	session = query.Get("id")
	switch target.Path {
	case go2rtcInitPath, go2rtcMediaPath:
		return session, 0, len(query) == 1
	case go2rtcMP4Path, go2rtcTSPath:
		sequence, err = strconv.ParseUint(query.Get("n"), 10, 40)
		return session, sequence, err == nil && len(query) == 2 && len(query["n"]) == 1
	default:
		return "", 0, false
	}
}

func (v *viewer) probeGo2RTCHLS(ctx context.Context, raw, id string) error {
	base, err := parseHLSURL(raw)
	if err != nil || !isGo2RTCHLSBase(base) || base.Query().Get("src") != id {
		return errProbeAddress
	}

	// The go2rtc master request can spend 15s probing Xiaomi's media alone,
	// after fetching authorization and negotiating its CS2 connection.
	transport := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 4 * time.Second}).DialContext,
		ResponseHeaderTimeout: 35 * time.Second,
	}
	defer transport.CloseIdleConnections()
	probe := go2rtcHLSProbe{viewer: v, base: base, client: &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	for range 2 {
		err = probe.session(ctx)
		if ctx.Err() != nil || !errors.Is(err, errGo2RTCExpired) {
			return err
		}
	}
	return err
}

type go2rtcHLSProbe struct {
	viewer *viewer
	base   *url.URL
	client *http.Client
}

func (p go2rtcHLSProbe) session(ctx context.Context) error {
	master, err := p.playlist(ctx, p.base, 35*time.Second)
	if err != nil {
		return err
	}
	if len(master.variants) != 1 {
		return errGo2RTCNoMaster
	}
	media, err := p.base.Parse(master.variants[0].uri)
	if err != nil {
		return errProbeOrigin
	}
	sessionID, _, allowed := go2rtcHLSAsset(p.base, media)
	if !allowed || media.Path != go2rtcMediaPath {
		return errProbeOrigin
	}

	wait, stop := context.WithTimeout(ctx, 14*time.Second)
	defer stop()
	receivedFragment := false
	for range 5 {
		list, err := p.playlist(wait, media, 4*time.Second)
		if err != nil {
			return err
		}
		if len(list.segments) == 0 {
			if !waitForGo2RTCProbe(wait) {
				break
			}
			continue
		}
		first := list.segments[0]
		segment, err := media.Parse(first.uri)
		if err != nil {
			return errProbeOrigin
		}
		assetSession, _, allowed := go2rtcHLSAsset(p.base, segment)
		if !allowed || assetSession != sessionID || segment.Path != go2rtcMP4Path {
			return errProbeOrigin
		}
		init, err := media.Parse(first.init.uri)
		if err != nil {
			return errProbeOrigin
		}
		initSession, _, allowed := go2rtcHLSAsset(p.base, init)
		if !allowed || initSession != sessionID || init.Path != go2rtcInitPath {
			return errProbeOrigin
		}

		// Only a segment GET renews the five-second vendor session. A 404
		// here can mean the segment is still pending. Recheck the same media
		// playlist before deciding whether to start a fresh session.
		err = p.fragment(wait, segment, "mp4")
		if err == nil {
			receivedFragment = true
			err = p.fragment(wait, init, "init")
			if err == nil {
				return nil
			}
		}
		if !errors.Is(err, errProbeMedia) {
			return err
		}
		if !waitForGo2RTCProbe(wait) {
			break
		}
	}
	if receivedFragment {
		return errGo2RTCNoInit
	}
	return errProbeMedia
}

func waitForGo2RTCProbe(ctx context.Context) bool {
	timer := time.NewTimer(250 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func (p go2rtcHLSProbe) playlist(parent context.Context, target *url.URL, timeout time.Duration) (recorderPlaylist, error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	response, err := p.get(ctx, target)
	if err != nil {
		return recorderPlaylist{}, err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound && target.Path == go2rtcMediaPath {
		return recorderPlaylist{}, errGo2RTCExpired
	}
	if response.StatusCode != http.StatusOK {
		return recorderPlaylist{}, errGo2RTCNoMaster
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, playlistLimit+1))
	if err != nil || len(body) > playlistLimit {
		return recorderPlaylist{}, errProbeFormat
	}
	if len(bytes.TrimSpace(body)) == 0 {
		// V1.10.0 sends a blank HTTP 200 when AddConsumer fails.
		return recorderPlaylist{}, errGo2RTCNoMaster
	}
	list, err := parseRecorderPlaylist(body)
	if err != nil {
		return recorderPlaylist{}, errProbeFormat
	}
	if target.Path == go2rtcMasterPath && len(list.variants) == 1 && !go2rtcMasterHasVideo(body) {
		return recorderPlaylist{}, errGo2RTCNoVideo
	}
	return list, nil
}

func go2rtcMasterHasVideo(body []byte) bool {
	for _, line := range strings.Split(string(body), "\n") {
		settings, found := strings.CutPrefix(strings.TrimSpace(line), "#EXT-X-STREAM-INF:")
		if !found {
			continue
		}
		for _, codec := range strings.Split(parseRecorderAttributes(settings)["CODECS"], ",") {
			family, _, _ := strings.Cut(strings.TrimSpace(codec), ".")
			switch family {
			case "avc1", "avc3", "hvc1", "hev1":
				return true
			}
		}
	}
	return false
}

func (p go2rtcHLSProbe) fragment(parent context.Context, target *url.URL, format string) error {
	ctx, cancel := context.WithTimeout(parent, 4*time.Second)
	defer cancel()
	response, err := p.get(ctx, target)
	if err != nil {
		if errors.Is(err, errProbeNetwork) && ctx.Err() != nil {
			return errProbeMedia
		}
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || !validRecordingMedia(bufio.NewReader(response.Body), format) {
		return errProbeMedia
	}
	return nil
}

func (p go2rtcHLSProbe) get(ctx context.Context, target *url.URL) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, errProbeOrigin
	}
	if p.viewer.go2rtc != nil && !p.viewer.go2rtc.authorize(request) {
		return nil, errProbeAuth
	}
	response, err := p.client.Do(request)
	if err != nil {
		return nil, errProbeNetwork
	}
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		response.Body.Close()
		return nil, errProbeAuth
	}
	return response, nil
}

type go2rtcLiveCache struct {
	mu       sync.Mutex
	sessions map[string]*go2rtcLiveSession
}

type go2rtcLiveSession struct {
	usedAt   time.Time // Protected by the containing cache's mutex.
	mu       sync.Mutex
	init     []byte
	segments []go2rtcLiveFragment
	size     int
	next     uint64
}

type go2rtcLiveFragment struct {
	sequence uint64
	body     []byte
}

func (c *go2rtcLiveCache) session(key string) *go2rtcLiveSession {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	for id, entry := range c.sessions {
		if now.Sub(entry.usedAt) > 20*time.Second {
			delete(c.sessions, id)
		}
	}
	if entry := c.sessions[key]; entry != nil {
		entry.usedAt = now
		return entry
	}
	if len(c.sessions) >= go2rtcLiveMaxSessions {
		return nil
	}
	if c.sessions == nil {
		c.sessions = make(map[string]*go2rtcLiveSession)
	}
	entry := &go2rtcLiveSession{usedAt: now}
	c.sessions[key] = entry
	return entry
}

func (v *viewer) serveGo2RTCAsset(w http.ResponseWriter, r *http.Request, base, target *url.URL) {
	sessionID, sequence, valid := go2rtcHLSAsset(base, target)
	if !valid || target.Path == go2rtcMediaPath {
		http.NotFound(w, r)
		return
	}
	contentType := "video/mp4"
	if target.Path == go2rtcTSPath {
		contentType = "video/mp2t"
	}
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", contentType)
		return
	}
	session := v.go2rtcLive.session(base.String() + "#" + sessionID)
	if session == nil {
		http.Error(w, "打开的直播过多，请关闭其他窗口后再试", http.StatusServiceUnavailable)
		return
	}
	body, err := session.read(r.Context(), v, base, target, sequence)
	if errors.Is(err, errGo2RTCLiveRange) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "小米直播暂时未连通，请重试", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", contentType)
	http.ServeContent(w, r, path.Base(target.Path), time.Time{}, bytes.NewReader(body))
}

func (s *go2rtcLiveSession) read(ctx context.Context, v *viewer, base, target *url.URL, sequence uint64) ([]byte, error) {
	// A go2rtc fragment GET consumes the next buffered bytes even if n was
	// requested twice. Serialize access and replay recent bytes from memory.
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, fragment := range s.segments {
		if fragment.sequence == sequence && target.Path != go2rtcInitPath {
			return fragment.body, nil
		}
	}
	if target.Path != go2rtcInitPath && (sequence < s.next || sequence > s.next+1) {
		return nil, errGo2RTCLiveRange
	}

	if target.Path != go2rtcTSPath && s.init == nil {
		init := *target
		init.Path = go2rtcInitPath
		init.RawQuery = url.Values{"id": {target.Query().Get("id")}}.Encode()
		body, err := v.readGo2RTCAsset(ctx, base, &init)
		if err != nil {
			return nil, err
		}
		s.init = body
		s.size = len(body)
	}
	if target.Path == go2rtcInitPath {
		return s.init, nil
	}

	for s.next <= sequence {
		next := *target
		query := next.Query()
		query.Set("n", strconv.FormatUint(s.next, 10))
		next.RawQuery = query.Encode()
		body, err := v.readGo2RTCAsset(ctx, base, &next)
		if err != nil {
			return nil, err
		}
		for len(s.segments) != 0 && (len(s.segments) >= 3 || s.size+len(body) > go2rtcLiveSessionSize) {
			s.size -= len(s.segments[0].body)
			s.segments[0] = go2rtcLiveFragment{}
			s.segments = s.segments[1:]
		}
		s.segments = append(s.segments, go2rtcLiveFragment{sequence: s.next, body: body})
		s.size += len(body)
		s.next++
	}
	return s.segments[len(s.segments)-1].body, nil
}

func (v *viewer) readGo2RTCAsset(ctx context.Context, base, target *url.URL) ([]byte, error) {
	// Finish an already requested fragment even if its browser fetch was
	// canceled, so that a retry can receive the same bytes.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
	defer cancel()
	request := &http.Request{Method: http.MethodGet}
	response, err := v.fetchHLS(ctx, request, base, target, false)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return nil, errGo2RTCLiveRange
	}
	if response.StatusCode != http.StatusOK || response.ContentLength > go2rtcLiveAssetSize {
		return nil, errors.New("go2rtc live fragment not available")
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, go2rtcLiveAssetSize+1))
	if err != nil || len(body) == 0 || len(body) > go2rtcLiveAssetSize {
		return nil, errors.New("go2rtc returned an invalid live fragment")
	}
	return body, nil
}

type go2rtcRecorderSession struct {
	media *url.URL
}

func (s *go2rtcRecorderSession) playlist(ctx context.Context, r *recorder, base *url.URL) (recorderPlaylist, *url.URL, bool, error) {
	if s.media != nil {
		list, current, err := r.fetchRecordingPlaylist(ctx, base, s.media)
		if err == nil {
			return list, current, false, nil
		}
		if ctx.Err() != nil {
			return recorderPlaylist{}, nil, false, err
		}
		s.media = nil
	}
	list, current, err := r.fetchRecordingPlaylist(ctx, base, base)
	if err != nil {
		return recorderPlaylist{}, nil, false, err
	}
	if _, _, valid := go2rtcHLSAsset(base, current); !valid || current.Path != go2rtcMediaPath {
		return recorderPlaylist{}, nil, false, errors.New("小米摄像头未返回可录制的播放列表")
	}
	s.media = current
	return list, current, true, nil
}
