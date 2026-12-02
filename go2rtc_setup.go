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
		replyError(w, http.StatusForbidden, "请从迅雷私有云手机入口或 NAS 的 HTTPS 入口授权。")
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
	ctx, cancel := context.WithTimeout(r.Context(), 29*time.Second)
	defer cancel()
	authorized, err := client.list(ctx)
	if err != nil {
		replyError(w, http.StatusBadGateway, err.Error())
		return
	}
	names := make(map[string]string, len(authorized))
	for _, camera := range authorized {
		names[camera.ID] = camera.Name
	}
	for _, id := range input.IDs {
		if _, ok := names[id]; !ok {
			replyError(w, http.StatusConflict, "摄像头列表有变化，请刷新后重新选择。")
			return
		}
	}
	result := make(chan camera, len(input.IDs))
	for _, id := range input.IDs {
		go func(id, name string) {
			item := camera{}
			defer func() { result <- item }()
			if err := client.attach(ctx, id, id); err != nil {
				return
			}
			source := base + "/api/stream.m3u8?src=" + url.QueryEscape(id) + "&mp4=all"
			if v.probeGo2RTCHLS(ctx, source, id) == nil {
				item = camera{ID: id, Name: name, HLSURL: source}
			}
		}(id, names[id])
	}
	ready := make(map[string]camera, len(input.IDs))
	for range input.IDs {
		if item := <-result; item.ID != "" {
			ready[item.ID] = item
		}
	}
	if len(ready) == 0 {
		replyError(w, http.StatusConflict, "NAS 暂未收到画面。请确认摄像头在米家里在线，并且 NAS 与摄像头可以在同一局域网通信。")
		return
	}
	queue := make([]camera, 0, len(ready))
	for _, id := range input.IDs {
		if camera, ok := ready[id]; ok {
			queue = append(queue, camera)
		}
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
		"added": added, "failed": len(input.IDs) - len(queue), "cameraId": queue[0].ID,
	})
}
