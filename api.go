package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image/jpeg"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const snapshotLimit = 4 * 1024 * 1024

var errCameraNotFound = errors.New("找不到这路摄像头")
var errManagedCameraSource = errors.New("这路摄像头由米家接入服务管理，如需重新连接，请打开小米接入向导")

func (v *viewer) registerAPI(mux *http.ServeMux) {
	prefix := v.mount + "/api/"
	mux.HandleFunc("GET "+prefix+"cameras/{id}", v.cameraDetail)
	mux.HandleFunc("POST "+prefix+"cameras/probe", sameOrigin(v.probeCamera))
	mux.HandleFunc("POST "+prefix+"cameras", sameOrigin(v.addCamera))
	mux.HandleFunc("PATCH "+prefix+"cameras/{id}", sameOrigin(v.changeCamera))
	mux.HandleFunc("DELETE "+prefix+"cameras/{id}", sameOrigin(v.changeCamera))
	mux.HandleFunc("POST "+prefix+"cameras/{id}/record/{action}", sameOrigin(v.recordCamera))
	mux.HandleFunc("POST "+prefix+"cameras/{id}/snapshot", sameOrigin(v.snapshotCamera))
	mux.HandleFunc("GET "+prefix+"storage", v.storageState)
	mux.HandleFunc("PATCH "+prefix+"storage", sameOrigin(v.changeStorage))
	mux.HandleFunc("GET "+prefix+"storage/browse", v.browseStorage)
	mux.HandleFunc("POST "+prefix+"storage/mkdir", sameOrigin(v.makeStorageFolder))
	mux.HandleFunc("GET "+prefix+"recordings", v.listRecordings)
	mux.HandleFunc("GET "+prefix+"recordings/{id}/file", v.recordingFile)
	mux.HandleFunc("GET "+prefix+"recordings/{id}/vod.m3u8", v.recordingVOD)
	mux.HandleFunc("DELETE "+prefix+"recordings/{id}", sameOrigin(v.deleteRecording))
	mux.HandleFunc("GET "+prefix+"setup/xiaomi", v.xiaomiSetupStatus)
	mux.HandleFunc("POST "+prefix+"setup/xiaomi", sameOrigin(v.xiaomiSetupStart))
	mux.HandleFunc("GET "+prefix+"setup/xiaomi/devices", v.xiaomiSetupDevices)
	mux.HandleFunc("POST "+prefix+"setup/xiaomi/devices", sameOrigin(v.importXiaomiSetupDevices))
	mux.HandleFunc("POST "+prefix+"setup/xiaomi/authorize", sameOrigin(v.go2rtcAuthorize))
	v.registerXiaomiProvider(mux)
}

func sameOrigin(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		origins := r.Header.Values("Origin")
		site := r.Header.Get("Sec-Fetch-Site")
		if len(origins) != 1 || (site != "" && site != "same-origin") || !matchesHost(origins[0], r.Host) {
			replyError(w, http.StatusForbidden, "请从当前应用页面重新打开并操作")
			return
		}
		handler(w, r)
	}
}

func matchesHost(origin, host string) bool {
	source, err := url.Parse(origin)
	if err != nil || (source.Scheme != "http" && source.Scheme != "https") ||
		source.Host == "" || source.User != nil || source.Path != "" || source.RawQuery != "" ||
		source.ForceQuery || source.Fragment != "" {
		return false
	}
	canonicalPort := func(value *url.URL) string {
		if value.Port() != "" {
			return value.Port()
		}
		if value.Scheme == "https" {
			return "443"
		}
		return "80"
	}
	target, err := url.Parse(source.Scheme + "://" + host)
	return err == nil && target.Path == "" && target.User == nil &&
		strings.EqualFold(source.Hostname(), target.Hostname()) && canonicalPort(source) == canonicalPort(target)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

func replyError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{"ok": false, "message": message})
}

func readJSON(w http.ResponseWriter, r *http.Request, dest any) bool {
	content, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if content != "application/json" {
		replyError(w, http.StatusUnsupportedMediaType, "请求格式不正确，请刷新页面后重试")
		return false
	}
	data := http.MaxBytesReader(w, r.Body, 12*1024)
	defer data.Close()
	raw, err := io.ReadAll(data)
	raw = bytes.TrimSpace(raw)
	if err != nil || len(raw) == 0 || raw[0] != '{' || decodeDocument(raw, dest) != nil {
		replyError(w, http.StatusBadRequest, "请求内容不完整或格式不正确")
		return false
	}
	return true
}

type cameraEntry struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	RecordEnabled bool       `json:"recordEnabled"`
	SortOrder     int        `json:"sortOrder"`
	Recording     bool       `json:"recording"`
	RecStartedAt  *time.Time `json:"recStartedAt,omitempty"`
	RecordMode    string     `json:"recordMode,omitempty"`
	RecordError   string     `json:"recordError,omitempty"`
	Online        *bool      `json:"online,omitempty"`
	Managed       bool       `json:"managed,omitempty"`
}

func (v *viewer) cameraEntry(item camera) cameraEntry {
	entry := cameraEntry{
		ID: item.ID, Name: item.Name, RecordEnabled: item.RecordEnabled, SortOrder: item.SortOrder,
		Managed: isLocalXiaomiCamera(item.ID),
	}
	if v.app != nil {
		state := v.app.recorder.Status(item.ID)
		entry.Recording = state.Recording
		entry.RecordMode = state.Source
		entry.RecordError = state.Error
		if !state.StartedAt.IsZero() {
			entry.RecStartedAt = &state.StartedAt
		}
		if status, ok := v.app.status.Load(item.ID); ok {
			observation := status.(cameraObservation)
			if observation.source == item.HLSURL && time.Since(observation.at) < 45*time.Second {
				entry.Online = &observation.online
			}
		}
		if entry.Online == nil && state.State == "recording" {
			online := true
			entry.Online = &online
		}
	}
	return entry
}

func (v *viewer) listCameras(w http.ResponseWriter, _ *http.Request) {
	items, err := v.cameras()
	response := struct {
		Cameras   []cameraEntry `json:"cameras"`
		SetupFile string        `json:"setupFile,omitempty"`
		Error     string        `json:"error,omitempty"`
	}{Cameras: []cameraEntry{}}
	// Keep the original programmatic response for callers of the legacy viewer.
	if v.app == nil {
		response.SetupFile = v.configPath
	}
	if err != nil {
		response.Error = "暂时无法读取摄像头配置"
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].SortOrder < items[j].SortOrder })
	for _, item := range items {
		response.Cameras = append(response.Cameras, v.cameraEntry(item))
	}
	writeJSON(w, http.StatusOK, response)
}

func (v *viewer) lookupCamera(id string) (camera, error) {
	cameras, err := v.cameras()
	if err != nil {
		return camera{}, err
	}
	for _, item := range cameras {
		if item.ID == id {
			return item, nil
		}
	}
	return camera{}, errCameraNotFound
}

func cameraError(w http.ResponseWriter, err error) {
	if errors.Is(err, errCameraNotFound) {
		replyError(w, http.StatusNotFound, errCameraNotFound.Error())
		return
	}
	replyError(w, http.StatusConflict, "摄像头配置暂时无法读取或保存，请稍后重试")
}

func (v *viewer) cameraDetail(w http.ResponseWriter, r *http.Request) {
	item, err := v.lookupCamera(r.PathValue("id"))
	if err != nil {
		cameraError(w, err)
		return
	}
	hlsURL := item.HLSURL
	if isLocalXiaomiCamera(item.ID) {
		hlsURL = ""
	}
	writeJSON(w, http.StatusOK, struct {
		cameraEntry
		HLSURL string `json:"hlsUrl"`
	}{cameraEntry: v.cameraEntry(item), HLSURL: hlsURL})
}

type cameraPatch struct {
	Name          *string `json:"name"`
	HLSURL        *string `json:"hlsUrl"`
	RecordEnabled *bool   `json:"recordEnabled"`
	SortOrder     *int    `json:"sortOrder"`
}

func cameraInputValid(input cameraPatch) string {
	if input.Name != nil {
		name := strings.TrimSpace(*input.Name)
		if name == "" || utf8.RuneCountInString(name) > 80 ||
			strings.IndexFunc(name, unicode.IsControl) >= 0 {
			return "请填写 1 到 80 个字符的摄像头名称"
		}
	}
	if input.HLSURL != nil {
		if _, err := parseHLSURL(strings.TrimSpace(*input.HLSURL)); err != nil {
			return "请粘贴 EasyNVR 的局域网 HLS 地址，地址需指向 .m3u8 播放列表"
		}
	}
	if input.SortOrder != nil && (*input.SortOrder < 0 || *input.SortOrder > 10000) {
		return "摄像头排序设置无效"
	}
	return ""
}

func (input cameraPatch) apply(item *camera) {
	if input.Name != nil {
		item.Name = strings.TrimSpace(*input.Name)
	}
	if input.HLSURL != nil {
		item.HLSURL = strings.TrimSpace(*input.HLSURL)
	}
	if input.RecordEnabled != nil {
		item.RecordEnabled = *input.RecordEnabled
	}
	if input.SortOrder != nil {
		item.SortOrder = *input.SortOrder
	}
}

func (v *viewer) recordingPathAvailable() bool {
	directory := v.app.settings().RecordingsDir
	if directory == "" {
		return false
	}
	_, err := v.app.storage.ValidateWritable(directory)
	return err == nil
}

func (v *viewer) addCamera(w http.ResponseWriter, r *http.Request) {
	var input cameraPatch
	if !readJSON(w, r, &input) {
		return
	}
	if input.Name == nil || input.HLSURL == nil {
		replyError(w, http.StatusBadRequest, "请填写名称与 EasyNVR 播放地址")
		return
	}
	if issue := cameraInputValid(input); issue != "" {
		replyError(w, http.StatusBadRequest, issue)
		return
	}
	a := v.app
	a.mutation.Lock()
	defer a.mutation.Unlock()
	if input.RecordEnabled != nil && *input.RecordEnabled && !v.recordingPathAvailable() {
		replyError(w, http.StatusConflict, "请先在录像存储与设置中选择可写的机械硬盘目录")
		return
	}
	var randomID [8]byte
	rand.Read(randomID[:])
	item := camera{ID: "camera-" + hex.EncodeToString(randomID[:])}
	input.apply(&item)
	errLimit := errors.New("摄像头数量已达上限")
	saved, err := a.config.UpdateCameras(func(existing []camera) ([]camera, error) {
		if len(existing) >= 24 {
			return nil, errLimit
		}
		if input.SortOrder == nil {
			for _, other := range existing {
				item.SortOrder = min(10000, max(other.SortOrder+1, item.SortOrder))
			}
		}
		return append(existing, item), nil
	})
	if errors.Is(err, errLimit) {
		replyError(w, http.StatusConflict, "最多可添加 24 路摄像头")
		return
	}
	if err != nil {
		cameraError(w, err)
		return
	}
	a.recorder.Sync(saved)
	writeJSON(w, http.StatusCreated, v.cameraEntry(item))
}

func (v *viewer) changeCamera(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	deleting := r.Method == http.MethodDelete
	var input cameraPatch
	if !deleting {
		if !readJSON(w, r, &input) {
			return
		}
		if issue := cameraInputValid(input); issue != "" {
			replyError(w, http.StatusBadRequest, issue)
			return
		}
	}
	a := v.app
	a.mutation.Lock()
	defer a.mutation.Unlock()
	if input.RecordEnabled != nil && *input.RecordEnabled && !v.recordingPathAvailable() {
		replyError(w, http.StatusConflict, "请先在录像存储与设置中选择可写的机械硬盘目录")
		return
	}
	var updated camera
	saved, err := a.config.UpdateCameras(func(existing []camera) ([]camera, error) {
		for i, item := range existing {
			if item.ID != id {
				continue
			}
			if deleting {
				return append(existing[:i], existing[i+1:]...), nil
			}
			if input.HLSURL != nil && isLocalXiaomiCamera(id) {
				return nil, errManagedCameraSource
			}
			input.apply(&existing[i])
			updated = existing[i]
			return existing, nil
		}
		return nil, errCameraNotFound
	})
	if errors.Is(err, errManagedCameraSource) {
		replyError(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		cameraError(w, err)
		return
	}
	if deleting || input.HLSURL != nil {
		a.status.Delete(id)
	}
	a.recorder.Sync(saved)
	if deleting {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusOK, v.cameraEntry(updated))
}

func (v *viewer) recordCamera(w http.ResponseWriter, r *http.Request) {
	action := r.PathValue("action")
	if action != "start" && action != "stop" {
		replyError(w, http.StatusNotFound, "找不到录像操作")
		return
	}
	a := v.app
	a.mutation.Lock()
	defer a.mutation.Unlock()
	item, err := v.lookupCamera(r.PathValue("id"))
	if err != nil {
		cameraError(w, err)
		return
	}
	if action == "start" {
		if !v.recordingPathAvailable() {
			replyError(w, http.StatusConflict, "请先选择一个可写的机械硬盘录像目录")
			return
		}
		err = a.recorder.Start(item)
	} else {
		err = a.recorder.Stop(item.ID)
	}
	if err != nil {
		replyError(w, http.StatusConflict, "暂时无法切换录像状态，请稍后重试")
		return
	}
	writeJSON(w, http.StatusOK, v.cameraEntry(item))
}

func (v *viewer) snapshotCamera(w http.ResponseWriter, r *http.Request) {
	content, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if content != "image/jpeg" {
		replyError(w, http.StatusUnsupportedMediaType, "抓拍需要 JPEG 图片")
		return
	}
	defer r.Body.Close()
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, snapshotLimit))
	var exceeded *http.MaxBytesError
	if errors.As(err, &exceeded) {
		replyError(w, http.StatusRequestEntityTooLarge, "抓拍图片超过 4 MB")
		return
	}
	if err != nil || len(data) < 3 || data[0] != 0xff || data[1] != 0xd8 || data[2] != 0xff {
		replyError(w, http.StatusBadRequest, "抓拍图片没有成功生成，请重试")
		return
	}
	info, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil || info.Width <= 0 || info.Height <= 0 || info.Width > 8192 || info.Height > 8192 {
		replyError(w, http.StatusBadRequest, "请重新抓拍当前画面")
		return
	}
	a := v.app
	a.mutation.Lock()
	defer a.mutation.Unlock()
	item, err := v.lookupCamera(r.PathValue("id"))
	if err != nil {
		cameraError(w, err)
		return
	}
	snapshot, err := a.files.Snapshot(item, data, a.settings())
	if err != nil {
		replyError(w, http.StatusConflict, "无法保存抓拍，请检查录像目录和剩余空间")
		return
	}
	writeJSON(w, http.StatusCreated, snapshot)
}

func (v *viewer) storageState(w http.ResponseWriter, _ *http.Request) {
	a := v.app
	policy := a.settings()
	disks, _ := a.storage.Disks()
	if disks == nil {
		disks = []diskVolume{}
	}
	type response struct {
		Settings settings     `json:"settings"`
		Disks    []diskVolume `json:"disks"`
		Current  *diskVolume  `json:"current,omitempty"`
		Warning  string       `json:"warning,omitempty"`
	}
	output := response{Settings: policy, Disks: disks}
	if policy.RecordingsDir == "" {
		output.Warning = "还没有选定录像盘。可先观看直播，选好机械硬盘后再开启录像。"
	} else if current, err := a.storage.Capacity(policy.RecordingsDir); err == nil {
		output.Current = &current
		switch {
		case !current.Writable:
			output.Warning = "当前录像目录无法写入，请检查磁盘或更换目录。"
		case current.Kind == "system":
			output.Warning = "当前目录在系统盘，请选择机械硬盘保存录像。"
		case current.FreeBytes <= uint64(policy.MinFreeGB)*1_000_000_000:
			output.Warning = "硬盘剩余空间已达到保留值，清理出空间前将暂停新录像。"
		}
	} else {
		output.Warning = "录像盘暂时无法访问，请重新挂载或更换目录。"
	}
	writeJSON(w, http.StatusOK, output)
}

type storagePatch struct {
	RecordingsDir  *string `json:"recordingsDir"`
	SliceMinutes   *int    `json:"sliceMinutes"`
	RetentionDays  *int    `json:"retentionDays"`
	MaxTotalGB     *int    `json:"maxTotalGB"`
	MinFreeGB      *int    `json:"minFreeGB"`
	PreferMP4Remux *bool   `json:"preferMP4Remux"`
}

func (v *viewer) changeStorage(w http.ResponseWriter, r *http.Request) {
	var patch storagePatch
	if !readJSON(w, r, &patch) {
		return
	}
	a := v.app
	a.mutation.Lock()
	defer a.mutation.Unlock()
	next := a.settings()
	if patch.RecordingsDir != nil {
		canonical, err := a.storage.ValidateWritable(*patch.RecordingsDir)
		if err != nil {
			replyError(w, http.StatusBadRequest, "这个目录无法写入，请选择机械硬盘上的可用目录")
			return
		}
		next.RecordingsDir = canonical
	}
	if patch.SliceMinutes != nil {
		next.SliceMinutes = *patch.SliceMinutes
	}
	if patch.RetentionDays != nil {
		next.RetentionDays = *patch.RetentionDays
	}
	if patch.MaxTotalGB != nil {
		next.MaxTotalGB = *patch.MaxTotalGB
	}
	if patch.MinFreeGB != nil {
		next.MinFreeGB = *patch.MinFreeGB
	}
	if patch.PreferMP4Remux != nil {
		next.PreferMP4Remux = *patch.PreferMP4Remux
	}
	if err := a.config.SaveSettings(next); err != nil {
		replyError(w, http.StatusBadRequest, "未能保存录像策略，请检查切片时长、保留天数和空间设置")
		return
	}
	a.policy.Store(&next)
	if cameras, err := a.config.Cameras(); err == nil {
		a.recorder.Sync(cameras)
	}
	a.files.CheckAsync(next)
	v.storageState(w, r)
}

func (v *viewer) browseStorage(w http.ResponseWriter, r *http.Request) {
	storage := v.app.storage
	path := r.URL.Query().Get("path")
	result, err := storage.Browse(path)
	if err != nil {
		replyError(w, http.StatusBadRequest, "无法打开这个目录，请从可用机械硬盘重新选择")
		return
	}
	if path == "" {
		disks, _ := storage.Disks()
		writeJSON(w, http.StatusOK, struct {
			storageBrowse
			Disks []diskVolume `json:"disks"`
		}{storageBrowse: result, Disks: disks})
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (v *viewer) makeStorageFolder(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Path string `json:"path"`
		Name string `json:"name"`
	}
	if !readJSON(w, r, &request) {
		return
	}
	path, err := v.app.storage.Mkdir(request.Path, request.Name)
	if err != nil {
		replyError(w, http.StatusBadRequest, "无法新建文件夹，请检查名称是否有效或与现有文件夹重复")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"path": path})
}

func (v *viewer) listRecordings(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	kind, date, id := query.Get("type"), query.Get("date"), query.Get("cameraId")
	if kind != "" && kind != "video" && kind != "snapshot" {
		replyError(w, http.StatusBadRequest, "请选择录像或抓拍")
		return
	}
	if date != "" {
		if _, err := time.Parse(time.DateOnly, date); err != nil {
			replyError(w, http.StatusBadRequest, "请选择有效日期")
			return
		}
	}
	page := 1
	if raw := query.Get("page"); raw != "" {
		var err error
		page, err = strconv.Atoi(raw)
		if err != nil || page < 1 || page > 1_000_000 {
			replyError(w, http.StatusBadRequest, "页码无效")
			return
		}
	}
	all := v.app.files.List("", "", kind)
	names := make(map[string]string)
	current, _ := v.cameras()
	for _, item := range current {
		names[item.ID] = item.Name
	}
	dates := make(map[string]bool)
	filtered := []recording{}
	for _, item := range all {
		if _, exists := names[item.CameraID]; !exists {
			names[item.CameraID] = item.CameraName
		}
		if id != "" && item.CameraID != id {
			continue
		}
		dates[item.Date] = true
		if date == "" || item.Date == date {
			filtered = append(filtered, item)
		}
	}
	dateList := make([]string, 0, len(dates))
	for day := range dates {
		dateList = append(dateList, day)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(dateList)))
	cameraList := make([]cameraEntry, 0, len(names))
	for cameraID, name := range names {
		cameraList = append(cameraList, cameraEntry{ID: cameraID, Name: name})
	}
	sort.Slice(cameraList, func(i, j int) bool {
		return cameraList[i].Name < cameraList[j].Name ||
			(cameraList[i].Name == cameraList[j].Name && cameraList[i].ID < cameraList[j].ID)
	})
	const pageSize = 40
	start := min(len(filtered), (page-1)*pageSize)
	end := min(len(filtered), start+pageSize)
	writeJSON(w, http.StatusOK, struct {
		Recordings []recording   `json:"recordings"`
		Dates      []string      `json:"dates"`
		Cameras    []cameraEntry `json:"cameras"`
		Page       int           `json:"page"`
		Total      int           `json:"total"`
		HasMore    bool          `json:"hasMore"`
	}{filtered[start:end], dateList, cameraList, page, len(filtered), end < len(filtered)})
}

func (v *viewer) recordingFile(w http.ResponseWriter, r *http.Request) {
	item, file, err := v.app.files.Open(r.PathValue("id"))
	if err != nil {
		replyError(w, http.StatusNotFound, "找不到录像文件，请检查录像盘或刷新列表")
		return
	}
	defer file.Close()
	content := map[string]string{"mp4": "video/mp4", "ts": "video/mp2t", "jpg": "image/jpeg"}
	w.Header().Set("Content-Type", content[item.Format])
	name := filepath.Base(item.Path)
	if r.URL.Query().Get("download") == "1" {
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	}
	http.NewResponseController(w).SetWriteDeadline(time.Time{})
	http.ServeContent(w, r, name, item.StartAt, file)
}

func (v *viewer) recordingVOD(w http.ResponseWriter, r *http.Request) {
	item, file, err := v.app.files.Open(r.PathValue("id"))
	if err != nil {
		replyError(w, http.StatusNotFound, "找不到这条录像")
		return
	}
	file.Close()
	playlist, err := item.VOD()
	if err != nil {
		replyError(w, http.StatusBadRequest, "该录像可直接打开文件播放")
		return
	}
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Content-Length", strconv.Itoa(len(playlist)))
	http.NewResponseController(w).SetWriteDeadline(time.Time{})
	if r.Method == http.MethodGet {
		io.WriteString(w, playlist)
	}
}

func (v *viewer) deleteRecording(w http.ResponseWriter, r *http.Request) {
	if err := v.app.files.Delete(r.PathValue("id")); err != nil {
		replyError(w, http.StatusConflict, "未能删除这条记录，请检查录像盘或刷新列表")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
