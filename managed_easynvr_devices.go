package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type xiaomiSetupDevice struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Online *bool  `json:"online,omitempty"`
	Added  bool   `json:"added"`
}

func (v *viewer) xiaomiSetupDevices(w http.ResponseWriter, r *http.Request) {
	if v.currentXiaomiSetup().Provider == "go2rtc" {
		v.go2rtcDevices(w, r)
		return
	}
	if v.managed == nil || v.managed.state().Phase != "ready" {
		replyError(w, http.StatusConflict, "请先启动小米摄像头接入服务。")
		return
	}
	client, token, err := v.managed.adminSession(r.Context())
	if err != nil {
		replyError(w, http.StatusBadGateway, err.Error())
		return
	}
	available, err := listXiaomiSetupDevices(r.Context(), client, token)
	if err != nil {
		replyError(w, http.StatusBadGateway, "无法读取小米摄像头，请返回授权页面确认账号和设备。")
		return
	}
	cameras, err := v.app.config.Cameras()
	if err != nil {
		cameraError(w, err)
		return
	}
	existing := make(map[string]bool, len(cameras))
	for _, item := range cameras {
		existing[item.ID] = true
	}
	for index := range available {
		item := &available[index]
		item.Added = existing[localXiaomiCameraID(item.ID)]
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": available})
}

func (v *viewer) importXiaomiSetupDevices(w http.ResponseWriter, r *http.Request) {
	if v.currentXiaomiSetup().Provider == "go2rtc" {
		v.go2rtcImport(w, r)
		return
	}
	var request struct {
		IDs []string `json:"ids"`
	}
	if !readJSON(w, r, &request) {
		return
	}
	if len(request.IDs) < 1 || len(request.IDs) > 5 {
		replyError(w, http.StatusBadRequest, "请选中 1 到 5 路摄像头。")
		return
	}
	if v.managed == nil || v.managed.state().Phase != "ready" {
		replyError(w, http.StatusConflict, "请先启动小米摄像头接入服务。")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	client, token, err := v.managed.adminSession(ctx)
	if err != nil {
		replyError(w, http.StatusBadGateway, err.Error())
		return
	}
	available, err := listXiaomiSetupDevices(ctx, client, token)
	if err != nil {
		replyError(w, http.StatusBadGateway, "无法读取已授权的摄像头，请确认米家授权。")
		return
	}
	selected := make(map[string]bool, len(request.IDs))
	for _, id := range request.IDs {
		if !easyNVRResourceID.MatchString(id) || selected[id] {
			replyError(w, http.StatusBadRequest, "摄像头选择已失效，请刷新设备列表。")
			return
		}
		selected[id] = true
	}
	candidates := []xiaomiSetupDevice{}
	for _, entry := range available {
		if selected[entry.ID] {
			candidates = append(candidates, entry)
		}
	}
	if len(candidates) != len(selected) {
		replyError(w, http.StatusConflict, "摄像头列表有变化，请刷新后重新选择。")
		return
	}
	cameras, err := v.app.config.Cameras()
	if err != nil {
		cameraError(w, err)
		return
	}
	for _, item := range cameras {
		for index := range candidates {
			if localXiaomiCameraID(candidates[index].ID) == item.ID {
				candidates[index].Added = true
			}
		}
	}
	prepared := make(chan camera, len(candidates))
	for _, candidate := range candidates {
		go func(item xiaomiSetupDevice) {
			result := camera{}
			defer func() { prepared <- result }()
			if item.Added {
				result = camera{ID: localXiaomiCameraID(item.ID)}
				return
			}
			result, _ = v.buildManagedCamera(ctx, client, token, item.ID, item.Name)
		}(candidate)
	}
	imported := map[string]camera{}
	for range candidates {
		item := <-prepared
		if item.ID != "" {
			imported[item.ID] = item
		}
	}
	if len(imported) == 0 {
		replyError(w, http.StatusConflict, "暂时没有可播放的画面。请确认摄像头在线，并在授权页确认已连接。")
		return
	}
	failed := len(candidates) - len(imported)
	queue := []camera{}
	for _, entry := range candidates {
		if item := imported[localXiaomiCameraID(entry.ID)]; item.HLSURL != "" {
			queue = append(queue, item)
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
	writeJSON(w, http.StatusOK, map[string]any{"added": added, "failed": failed})
}

func (v *viewer) buildManagedCamera(ctx context.Context, client *easyNVRClient, token, channelID, name string) (camera, error) {
	if err := client.StartHLS(ctx, token, channelID); err != nil {
		return camera{}, err
	}
	share, err := client.ShareHLS(ctx, token, channelID)
	if err != nil {
		return camera{}, err
	}
	var probeErr error
	for attempt := 0; attempt < 4; attempt++ {
		probeErr = v.probeHLS(ctx, share)
		if probeErr == nil {
			return camera{ID: localXiaomiCameraID(channelID), Name: name, HLSURL: share}, nil
		}
		if ctx.Err() != nil || !errors.Is(probeErr, errProbeMedia) {
			break
		}
	}
	return camera{}, probeErr
}

func (v *viewer) saveManagedCameras(queue []camera) (int, error) {
	if len(queue) == 0 {
		return 0, nil
	}
	v.app.mutation.Lock()
	defer v.app.mutation.Unlock()
	added := 0
	saved, err := v.app.config.UpdateCameras(func(existing []camera) ([]camera, error) {
		order := 0
		ids := make(map[string]bool, len(existing))
		for _, entry := range existing {
			order = min(10000, max(order, entry.SortOrder+1))
			ids[entry.ID] = true
		}
		for _, item := range queue {
			if ids[item.ID] {
				continue
			}
			if len(existing) >= 24 {
				return nil, errManagedCameraLimit
			}
			item.SortOrder = order
			existing = append(existing, item)
			ids[item.ID] = true
			order = min(10000, order+1)
			added++
		}
		return existing, nil
	})
	if err != nil {
		return 0, err
	}
	v.app.recorder.Sync(saved)
	return added, nil
}

var errManagedCameraLimit = errors.New("camera limit")

func localXiaomiCameraID(id string) string {
	fingerprint := sha256.Sum256([]byte(id))
	return "xiaomi-" + hex.EncodeToString(fingerprint[:12])
}

func isLocalXiaomiCamera(id string) bool {
	if isGo2RTCCamera(id) {
		return true
	}
	fingerprint, found := strings.CutPrefix(id, "xiaomi-")
	if !found || len(fingerprint) != 24 {
		return false
	}
	_, err := hex.DecodeString(fingerprint)
	return err == nil
}

func listXiaomiSetupDevices(ctx context.Context, client *easyNVRClient, token string) ([]xiaomiSetupDevice, error) {
	channels, err := client.ListChannels(ctx, token, "")
	if err != nil {
		return nil, err
	}
	devices, err := client.ListDevices(ctx, token)
	if err != nil {
		return nil, err
	}
	xiaomiDevices := make(map[string]easyNVRDevice, len(devices))
	for _, device := range devices {
		if strings.EqualFold(device.Protocol, "xiaomi") {
			xiaomiDevices[device.ID] = device
		}
	}
	items := []xiaomiSetupDevice{}
	seen := map[string]bool{}
	for _, channel := range channels {
		device, linked := xiaomiDevices[channel.DeviceID]
		if (!linked && !strings.EqualFold(channel.Protocol, "xiaomi")) ||
			!easyNVRResourceID.MatchString(channel.ID) || seen[channel.ID] {
			continue
		}
		seen[channel.ID] = true
		name := strings.TrimSpace(channel.Name)
		if name == "" {
			name = strings.TrimSpace(device.Name)
		}
		if name == "" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > 80 || strings.ContainsFunc(name, unicode.IsControl) {
			name = "小米摄像头"
		}
		status := channel.Available
		if status == nil {
			status = device.Available
		}
		items = append(items, xiaomiSetupDevice{ID: channel.ID, Name: name, Online: status})
	}
	return items, nil
}
