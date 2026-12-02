package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sync"
	"time"
)

type go2rtcSetupClient struct {
	mu         sync.Mutex
	importMu   sync.Mutex
	base       string
	regionFile string
	client     *go2RTCXiaomi
}

func isGo2RTCCamera(id string) bool {
	return go2RTCCameraID.MatchString(id)
}

func (v *viewer) go2rtcXiaomiClient() (*go2RTCXiaomi, string) {
	if v.go2rtc == nil {
		return nil, ""
	}
	base := v.go2rtc.baseURL()
	if base == "" {
		return nil, ""
	}
	state := &v.go2rtcSetup
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.client == nil || state.base != base {
		state.base = base
		state.client = newGo2RTCXiaomi(base, v.go2rtc.authorize, state.regionFile)
	}
	return state.client, base
}

func (v *viewer) go2rtcAuthorize(w http.ResponseWriter, r *http.Request) {
	if !secureXiaomiOrigin(r.Header.Get("Origin")) {
		replyError(w, http.StatusForbidden, "电脑请通过 NAS 的 HTTPS 入口授权。手机也可使用迅雷私有云入口。")
		return
	}
	owner := r.Header.Get("X-Xiaomi-Setup")
	if !go2RTCOpaqueID.MatchString(owner) {
		replyError(w, http.StatusBadRequest, "授权页面已失效，请返回应用重新打开。")
		return
	}
	var input go2RTCAuthInput
	if !readJSON(w, r, &input) {
		return
	}
	client, _ := v.go2rtcXiaomiClient()
	if client == nil {
		replyError(w, http.StatusConflict, "请先启动小米摄像头接入服务。")
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(100 * time.Second))
	result, err := client.authorize(r.Context(), owner, input)
	if err != nil {
		code, message := http.StatusBadGateway, "暂时无法连接小米授权服务，请稍后重试。"
		switch {
		case errors.Is(err, errGo2RTCAuthInput):
			code, message = http.StatusBadRequest, err.Error()
		case errors.Is(err, errGo2RTCAuthBusy), errors.Is(err, errGo2RTCAuthExpired):
			code, message = http.StatusConflict, err.Error()
		case errors.Is(err, errGo2RTCAuthFailed):
			code, message = http.StatusUnprocessableEntity, err.Error()
		}
		replyError(w, code, message)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (v *viewer) go2rtcDevices(w http.ResponseWriter, r *http.Request) {
	client, _ := v.go2rtcXiaomiClient()
	if client == nil {
		replyError(w, http.StatusConflict, "请先启动小米摄像头接入服务。")
		return
	}
	available, err := client.list(r.Context())
	if err != nil {
		replyError(w, http.StatusBadGateway, err.Error())
		return
	}
	existing, err := v.app.config.Cameras()
	if err != nil {
		cameraError(w, err)
		return
	}
	added := make(map[string]bool, len(existing))
	for _, camera := range existing {
		added[camera.ID] = true
	}
	items := make([]xiaomiSetupDevice, 0, len(available))
	for _, camera := range available {
		if isGo2RTCCamera(camera.ID) {
			items = append(items, xiaomiSetupDevice{ID: camera.ID, Name: camera.Name, Added: added[camera.ID]})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (v *viewer) go2rtcImport(w http.ResponseWriter, r *http.Request) {
	var input struct {
		IDs []string `json:"ids"`
	}
	if !readJSON(w, r, &input) {
		return
	}
	if len(input.IDs) < 1 || len(input.IDs) > 5 {
		replyError(w, http.StatusBadRequest, "请选择 1 到 5 路摄像头。")
		return
	}
	selected := make(map[string]bool, len(input.IDs))
	for _, id := range input.IDs {
		if !isGo2RTCCamera(id) || selected[id] {
			replyError(w, http.StatusBadRequest, "摄像头选择已失效，请刷新设备列表。")
			return
		}
		selected[id] = true
	}
	client, base := v.go2rtcXiaomiClient()
	if client == nil {
		replyError(w, http.StatusConflict, "请先启动小米摄像头接入服务。")
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(105 * time.Second))
	ctx, cancel := context.WithTimeout(r.Context(), 100*time.Second)
	defer cancel()
	if !v.go2rtcSetup.importMu.TryLock() {
		replyError(w, http.StatusConflict, "应用正在测流，请等待当前操作完成。")
		return
	}
	defer v.go2rtcSetup.importMu.Unlock()
	authorized, err := client.discovered(ctx)
	if err != nil {
		replyError(w, http.StatusBadGateway, err.Error())
		return
	}
	devices := make(map[string]go2RTCXiaomiDevice, len(authorized))
	for _, camera := range authorized {
		devices[camera.ID] = camera
	}
	for _, id := range input.IDs {
		if _, ok := devices[id]; !ok {
			replyError(w, http.StatusConflict, "摄像头列表有变化，请刷新后重新选择。")
			return
		}
	}
	configured, err := v.app.config.Cameras()
	if err != nil {
		cameraError(w, err)
		return
	}
	existing := make(map[string]camera, len(configured))
	for _, item := range configured {
		existing[item.ID] = item
	}
	results := make(chan go2rtcImportResult, len(input.IDs))
	for _, id := range input.IDs {
		if item, ok := existing[id]; ok {
			results <- go2rtcImportResult{deviceID: id, camera: item}
			continue
		}
		go func(device go2RTCXiaomiDevice) {
			results <- v.tryImportGo2RTC(ctx, client, base, device)
		}(devices[id])
	}
	ready := make(map[string]go2rtcImportResult, len(input.IDs))
	for range input.IDs {
		result := <-results
		ready[result.deviceID] = result
	}
	queue := make([]camera, 0, len(input.IDs))
	issues := []go2rtcImportIssue{}
	compatibility := false
	for _, id := range input.IDs {
		result := ready[id]
		if result.issue != nil {
			issues = append(issues, *result.issue)
		} else {
			queue = append(queue, result.camera)
			compatibility = compatibility || result.compatibility
		}
	}
	if len(queue) == 0 {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok": false, "code": issues[0].Code, "message": issues[0].Message,
		})
		return
	}
	added, err := v.saveManagedCameras(queue)
	if errors.Is(err, errManagedCameraLimit) {
		replyError(w, http.StatusConflict, "最多可添加 24 路摄像头。")
		return
	}
	if err != nil {
		cameraError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"added": added, "failed": len(issues), "cameraId": queue[0].ID, "compatibility": compatibility, "issues": issues,
	})
}

type go2rtcImportResult struct {
	deviceID      string
	camera        camera
	compatibility bool
	issue         *go2rtcImportIssue
}

func (v *viewer) tryImportGo2RTC(ctx context.Context, client *go2RTCXiaomi, base string, device go2RTCXiaomiDevice) go2rtcImportResult {
	result := go2rtcImportResult{deviceID: device.ID}
	isPTZ3 := device.Model == "chuangmi.camera.069a01"
	profile := go2RTCXiaomiDefault
	if isPTZ3 {
		profile = go2RTCXiaomiPTZ3TCP
	}
	if err := client.attachWithProfile(ctx, device.ID, device.ID, profile); err != nil {
		result.issue = &xiaomiRegisterFailure
		return result
	}
	source := base + "/api/stream.m3u8?src=" + url.QueryEscape(device.ID) + "&mp4=all"
	tryMedia := func() error {
		attempt, cancel := context.WithTimeout(ctx, 39*time.Second)
		defer cancel()
		return v.probeGo2RTCHLS(attempt, source, device.ID)
	}
	if tryMedia() == nil {
		result.camera = camera{ID: device.ID, Name: device.Name, HLSURL: source}
		return result
	}
	issue := client.diagnoseStream(ctx, device.ID)
	if isPTZ3 && ctx.Err() == nil &&
		(issue == xiaomiProfileFailure || issue == xiaomiMediaFailure) {
		if client.attachWithProfile(ctx, device.ID, device.ID, go2RTCXiaomiPTZ3AutoQuality) == nil {
			if tryMedia() == nil {
				result.camera = camera{ID: device.ID, Name: device.Name, HLSURL: source}
				result.compatibility = true
				return result
			}
		}
	}
	result.issue = &issue
	return result
}
