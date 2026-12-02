package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type recordingStatus struct {
	Recording bool      `json:"recording"`
	StartedAt time.Time `json:"recStartedAt"`
	Source    string    `json:"source,omitempty"`
	State     string    `json:"state"`
	Error     string    `json:"error,omitempty"`
}

type recorder struct {
	viewer *viewer
	store  *recordingStore
	policy func() settings
	ctx    context.Context
	cancel context.CancelFunc

	mu        sync.Mutex
	desired   map[string]camera
	overrides map[string]bool
	jobs      map[string]*recorderJob
	workers   sync.WaitGroup
	finished  chan struct{}
}

type recorderJob struct {
	camera camera
	source string
	cancel context.CancelFunc
	status recordingStatus
}

func newRecorder(v *viewer, store *recordingStore, policy func() settings) *recorder {
	ctx, cancel := context.WithCancel(context.Background())
	r := &recorder{
		viewer: v, store: store, policy: policy, ctx: ctx, cancel: cancel,
		desired: make(map[string]camera), overrides: make(map[string]bool),
		jobs: make(map[string]*recorderJob), finished: make(chan struct{}),
	}
	r.workers.Add(1)
	go func() {
		defer r.workers.Done()
		ticker := time.NewTicker(2 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				r.store.CheckAsync(r.policy())
			}
		}
	}()
	r.workers.Add(1)
	go func() {
		defer r.workers.Done()
		r.store.processRemux(ctx)
	}()
	r.store.CheckAsync(policy())
	return r
}

func (r *recorder) Sync(cameras []camera) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ctx.Err() != nil {
		return
	}
	next := make(map[string]camera, len(cameras))
	for _, cam := range cameras {
		next[cam.ID] = cam
		if previous, ok := r.desired[cam.ID]; ok && !previous.RecordEnabled && cam.RecordEnabled {
			delete(r.overrides, cam.ID)
		}
	}
	for id := range r.desired {
		if _, ok := next[id]; !ok {
			delete(r.overrides, id)
		}
	}
	r.desired = next
	for id := range r.jobs {
		r.reconcile(id)
	}
	for id := range next {
		r.reconcile(id)
	}
}

func (r *recorder) Start(cam camera) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ctx.Err() != nil {
		return errors.New("录像服务正在退出")
	}
	cfg := r.policy()
	if cfg.RecordingsDir == "" {
		return errors.New("请先选择录像存储目录")
	}
	if _, err := r.store.freeBytes(cfg.RecordingsDir); err != nil {
		return errors.New("无法访问录像存储目录")
	}
	r.desired[cam.ID] = cam
	if r.jobs[cam.ID] == nil || !r.jobs[cam.ID].status.Recording {
		r.overrides[cam.ID] = true
	}
	r.reconcile(cam.ID)
	return nil
}

func (r *recorder) Stop(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.desired[id]; !ok {
		return os.ErrNotExist
	}
	r.overrides[id] = false
	r.reconcile(id)
	return nil
}

func (r *recorder) Status(id string) recordingStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	if job := r.jobs[id]; job != nil {
		return job.status
	}
	return recordingStatus{State: "stopped"}
}

func (r *recorder) Close(ctx context.Context) error {
	r.mu.Lock()
	if r.ctx.Err() == nil {
		r.cancel()
		go func() {
			r.workers.Wait()
			close(r.finished)
		}()
	}
	r.mu.Unlock()
	select {
	case <-r.finished:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// reconcile is called with r.mu held. A worker owns its camera until it has
// closed the current slice, including while a configuration change stops it.
func (r *recorder) reconcile(id string) {
	cam, exists := r.desired[id]
	running, overridden := r.overrides[id]
	source := "automatic"
	if overridden && running {
		source = "manual"
	}
	if !overridden {
		running = cam.RecordEnabled
	}
	running = running && exists && r.ctx.Err() == nil
	if job := r.jobs[id]; job != nil {
		if !running || job.camera.Name != cam.Name || job.camera.HLSURL != cam.HLSURL || job.source != source {
			job.status.Recording = false
			job.status.State = "stopping"
			job.cancel()
		}
		return
	}
	if !running {
		return
	}
	ctx, cancel := context.WithCancel(r.ctx)
	job := &recorderJob{camera: cam, source: source, cancel: cancel, status: recordingStatus{
		Recording: true, StartedAt: time.Now(), Source: source, State: "connecting",
	}}
	r.jobs[id] = job
	r.workers.Add(1)
	go func() {
		defer r.workers.Done()
		r.capture(ctx, job)
		r.mu.Lock()
		delete(r.jobs, id)
		r.reconcile(id)
		r.mu.Unlock()
	}()
}

func (r *recorder) update(job *recorderJob, state, message string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if job.status.State != "stopping" {
		job.status.State = state
		job.status.Error = message
	}
}

type recorderCapture struct {
	slice    *recordingFile
	seen     map[uint64]string
	go2rtc   *go2rtcRecorderSession
	sequence uint64
	haveLast bool
	discont  uint64
	end      time.Time
	initKey  string
}

func (r *recorder) capture(ctx context.Context, job *recorderJob) {
	base, err := parseHLSURL(job.camera.HLSURL)
	managed := isGo2RTCCamera(job.camera.ID)
	if err != nil || managed && (!isGo2RTCHLSBase(base) || base.Query().Get("src") != job.camera.ID) {
		r.update(job, "error", "请检查 EasyNVR HLS 地址")
		<-ctx.Done()
		return
	}
	active := &recorderCapture{seen: make(map[uint64]string)}
	if managed {
		active.go2rtc = &go2rtcRecorderSession{}
	}
	defer r.finalize(active)
	retry := []time.Duration{2 * time.Second, 5 * time.Second, 10 * time.Second, 30 * time.Second}
	failures := 0
	for ctx.Err() == nil {
		cfg := r.policy()
		if active.slice != nil && active.slice.cfg != cfg {
			r.finalize(active)
		}
		delay, err := r.capturePoll(ctx, job, base, cfg, active)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if errors.Is(err, errRecordingCapacity) {
				r.update(job, "blocked", errRecordingCapacity.Error())
			} else {
				r.update(job, "reconnecting", err.Error())
			}
			delay = retry[min(failures, len(retry)-1)]
			failures++
			// Release partial data for playback during a long outage or
			// when the capacity policy cannot permit another segment.
			if failures > 2 || errors.Is(err, errRecordingCapacity) {
				r.finalize(active)
			}
		} else {
			failures = 0
			r.update(job, "recording", "")
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (r *recorder) fetchRecordingPlaylist(ctx context.Context, base, start *url.URL) (recorderPlaylist, *url.URL, error) {
	current := start
	for depth := 0; depth < 4; depth++ {
		request := &http.Request{Method: http.MethodGet, Header: make(http.Header)}
		response, err := r.viewer.fetchHLS(ctx, request, base, current, true)
		if err != nil {
			return recorderPlaylist{}, nil, errors.New("无法连接 EasyNVR 播放列表")
		}
		if response.StatusCode != http.StatusOK {
			response.Body.Close()
			return recorderPlaylist{}, nil, errors.New("EasyNVR 视频流未就绪或链接已失效")
		}
		body, err := io.ReadAll(io.LimitReader(response.Body, playlistLimit+1))
		response.Body.Close()
		if err != nil || len(body) > playlistLimit {
			return recorderPlaylist{}, nil, errors.New("无法读取 EasyNVR 播放列表")
		}
		list, err := parseRecorderPlaylist(body)
		if err != nil {
			return recorderPlaylist{}, nil, err
		}
		current = response.Request.URL
		if len(list.variants) == 0 {
			return list, current, nil
		}
		sort.SliceStable(list.variants, func(i, j int) bool {
			return list.variants[i].bandwidth > list.variants[j].bandwidth
		})
		current, err = recorderURL(base, current, list.variants[0].uri)
		if err != nil {
			return recorderPlaylist{}, nil, err
		}
	}
	return recorderPlaylist{}, nil, errors.New("HLS 播放列表嵌套层级过多")
}

func recorderURL(base, current *url.URL, raw string) (*url.URL, error) {
	target, err := current.Parse(raw)
	if err != nil || !withinStream(base, target) {
		return nil, errors.New("HLS 分片离开 EasyNVR 设定的视频目录")
	}
	return target, nil
}

func recorderFingerprint(target *url.URL, offset recorderRange) string {
	return target.EscapedPath() + "@" + strconv.FormatInt(offset.offset, 10) + ":" + strconv.FormatInt(offset.length, 10)
}

func (r *recorder) capturePoll(ctx context.Context, job *recorderJob, base *url.URL, cfg settings, active *recorderCapture) (time.Duration, error) {
	if cfg.RecordingsDir == "" {
		return 0, errors.New("尚未选择录像存储目录")
	}
	var list recorderPlaylist
	var current *url.URL
	var err error
	if active.go2rtc != nil {
		var restarted bool
		list, current, restarted, err = active.go2rtc.playlist(ctx, r, base)
		if restarted {
			r.finalize(active)
			clear(active.seen)
			active.haveLast = false
			active.end = time.Time{}
		}
	} else {
		list, current, err = r.fetchRecordingPlaylist(ctx, base, base)
	}
	if err != nil {
		return 0, err
	}
	if len(list.segments) == 0 {
		return 0, errors.New("EasyNVR 还没有可录制的分片")
	}
	fallback := time.Now()
	for _, segment := range list.segments {
		fallback = fallback.Add(-time.Duration(segment.duration * float64(time.Second)))
	}
	last := list.segments[len(list.segments)-1]
	if active.haveLast && last.sequence <= active.sequence {
		recentReplay := false
		for _, segment := range list.segments {
			target, err := recorderURL(base, current, segment.uri)
			if err != nil {
				return 0, err
			}
			if active.seen[segment.sequence] == recorderFingerprint(target, segment.rangeValue) {
				recentReplay = true
				break
			}
		}
		if !recentReplay {
			r.finalize(active)
			clear(active.seen)
			active.haveLast = false
			active.end = time.Time{}
		}
	}
	for _, segment := range list.segments {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		start := segment.start
		if start.IsZero() {
			start = fallback
		}
		fallback = fallback.Add(time.Duration(segment.duration * float64(time.Second)))
		if active.haveLast && segment.sequence <= active.sequence || segment.gap {
			continue
		}
		target, err := recorderURL(base, current, segment.uri)
		if err != nil {
			return 0, err
		}
		format, initKey := "ts", ""
		var initialization *url.URL
		if segment.init.uri != "" {
			format = "mp4"
			initialization, err = recorderURL(base, current, segment.init.uri)
			if err != nil {
				return 0, err
			}
			initKey = recorderFingerprint(initialization, segment.init.rangeValue)
		}
		contiguous := active.haveLast && segment.sequence == active.sequence+1 &&
			segment.discontinuity == active.discont && !segment.reset
		if !contiguous || initKey != active.initKey {
			r.finalize(active)
		} else if segment.start.IsZero() || start.Before(active.end) {
			start = active.end
		}
		if active.slice == nil {
			if start.After(time.Now().Add(24 * time.Hour)) {
				start = time.Now()
			}
			active.slice, err = r.store.begin(job.camera, cfg, start.Local(), "video", format, job.source)
			if err != nil {
				return 0, errors.New("无法写入录像目录，请检查硬盘挂载和权限")
			}
			if initialization != nil {
				err = r.writeSourceAsset(ctx, active.slice, base, initialization, segment.init.rangeValue, "init", 0)
				if err != nil {
					_, _ = active.slice.close(false)
					active.slice = nil
					return 0, err
				}
			}
		}
		err = r.writeSourceAsset(ctx, active.slice, base, target, segment.rangeValue, format, segment.duration)
		if err != nil {
			return 0, err
		}
		active.seen[segment.sequence] = recorderFingerprint(target, segment.rangeValue)
		if segment.sequence >= 512 {
			delete(active.seen, segment.sequence-512)
		}
		if len(active.seen) > 512 {
			for sequence := range active.seen {
				if sequence < segment.sequence-511 {
					delete(active.seen, sequence)
				}
			}
		}
		active.haveLast, active.sequence = true, segment.sequence
		active.discont, active.initKey = segment.discontinuity, initKey
		active.end = start.Add(time.Duration(segment.duration * float64(time.Second)))
		if active.slice.entry.Recording.DurationSeconds >= float64(max(cfg.SliceMinutes, 1)*60) ||
			active.slice.size >= 8<<30 || len(active.slice.entry.Segments) >= recorderPlaylistSegments {
			r.finalize(active)
		}
	}
	if list.ended {
		r.finalize(active)
		return 30 * time.Second, nil
	}
	return max(time.Second, min(list.target/2, 30*time.Second)), nil
}

func (r *recorder) writeSourceAsset(ctx context.Context, file *recordingFile, base, target *url.URL, offset recorderRange, kind string, duration float64) error {
	request := &http.Request{Method: http.MethodGet, Header: make(http.Header)}
	if offset.length > 0 {
		request.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset.offset, offset.offset+offset.length-1))
	}
	response, err := r.viewer.fetchHLS(ctx, request, base, target, false)
	if err != nil {
		return errors.New("无法连接 EasyNVR 录像分片")
	}
	defer response.Body.Close()
	if offset.length > 0 {
		rangePrefix := fmt.Sprintf("bytes %d-%d/", offset.offset, offset.offset+offset.length-1)
		if response.StatusCode != http.StatusPartialContent ||
			!strings.HasPrefix(response.Header.Get("Content-Range"), rangePrefix) ||
			response.ContentLength >= 0 && response.ContentLength != offset.length {
			return errors.New("EasyNVR 未返回请求的录像字节范围")
		}
	} else if response.StatusCode != http.StatusOK {
		return errors.New("EasyNVR 录像分片未就绪或链接已失效")
	}
	limit := response.ContentLength
	if offset.length > 0 {
		limit = offset.length
	}
	if limit < 0 {
		limit = mediaLimit
	}
	if limit == 0 || limit > mediaLimit {
		return errors.New("EasyNVR 录像分片大小无效")
	}
	body := bufio.NewReader(response.Body)
	if !validRecordingMedia(body, kind) {
		return errors.New("EasyNVR 录像分片格式不受支持")
	}
	err = file.append(body, limit, duration)
	if err != nil && !errors.Is(err, errRecordingCapacity) {
		return errors.New("写入录像分片失败")
	}
	return err
}

func validRecordingMedia(input *bufio.Reader, kind string) bool {
	if kind == "ts" {
		prefix, err := input.Peek(1)
		return err == nil && prefix[0] == 0x47
	}
	prefix, err := input.Peek(8)
	if err != nil {
		return false
	}
	box := string(prefix[4:8])
	if kind == "init" {
		return box == "ftyp" || box == "moov"
	}
	return box == "styp" || box == "moof" || box == "sidx" || box == "emsg" || box == "prft"
}

func (r *recorder) finalize(active *recorderCapture) {
	if active.slice == nil {
		return
	}
	file := active.slice
	active.slice = nil
	item, err := file.close(true)
	if err == nil && item.ID != "" && item.Format == "ts" && file.cfg.PreferMP4Remux {
		r.store.offerRemux(r.ctx, item.ID, file.cfg)
	}
	cfg := file.cfg
	if r.policy != nil {
		cfg = r.policy()
	}
	if cfg.RecordingsDir == file.cfg.RecordingsDir {
		r.store.CheckAsync(cfg)
	}
}
