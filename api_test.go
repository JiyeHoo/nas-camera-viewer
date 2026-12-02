package main

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func stableAPI(t *testing.T) (*viewer, http.Handler, string) {
	t.Helper()
	home := t.TempDir()
	data := t.TempDir()
	v, err := newViewer(filepath.Join(home, "cameras.json"), "/openclaw/apps/camera-viewer")
	if err != nil {
		t.Fatal(err)
	}
	if err := v.configure(home, data, data); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := v.app.recorder.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	return v, v.routes(), v.app.settings().RecordingsDir
}

func stableRequest(v *viewer, handler http.Handler, method, endpoint, origin, content string, body io.Reader) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, "http://nas.local:9090"+v.mount+"/api/"+endpoint, body)
	if origin != "" {
		request.Header.Set("Origin", origin)
	}
	if content != "" {
		request.Header.Set("Content-Type", content)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func TestCameraConfigurationThroughGatewayHost(t *testing.T) {
	v, routes, _ := stableAPI(t)
	data := `{"name":"客厅","hlsUrl":"http://192.168.1.8/live/index.m3u8?sig=private-signature","recordEnabled":false}`
	write := func(method, path, origin, data string) *httptest.ResponseRecorder {
		return stableRequest(v, routes, method, path, origin, "application/json", strings.NewReader(data))
	}
	for _, rejected := range []string{"", "http://other.example", "http://nas.local:9091", "http://nas.local:9090/"} {
		if r := write(http.MethodPost, "cameras", rejected, data); r.Code != http.StatusForbidden {
			t.Fatalf("origin %q yielded %d", rejected, r.Code)
		}
	}
	const origin = "http://nas.local:9090"
	r := write(http.MethodPost, "cameras", origin, data)
	if r.Code != http.StatusCreated || strings.Contains(r.Body.String(), "private-signature") {
		t.Fatalf("add camera returned %d %s", r.Code, r.Body)
	}
	var item cameraEntry
	if err := json.Unmarshal(r.Body.Bytes(), &item); err != nil || item.ID == "" {
		t.Fatalf("no assigned camera ID: %s", r.Body)
	}
	path := "cameras/" + item.ID
	if r := write(http.MethodPatch, path, origin, `{"name":"入户门口"}`); r.Code != 200 {
		t.Fatalf("edit camera returned %d %s", r.Code, r.Body)
	}
	r = stableRequest(v, routes, http.MethodGet, "cameras", "", "", nil)
	if !strings.Contains(r.Body.String(), "入户门口") || strings.Contains(r.Body.String(), "private-signature") {
		t.Fatalf("unexpected camera list: %s", r.Body)
	}
	r = stableRequest(v, routes, http.MethodGet, path, "", "", nil)
	if !strings.Contains(r.Body.String(), "private-signature") {
		t.Fatalf("edit details lost signed HLS URL: %s", r.Body)
	}
	if r := write(http.MethodDelete, path, origin, ""); r.Code != 204 {
		t.Fatalf("delete camera returned %d %s", r.Code, r.Body)
	}
	r = stableRequest(v, routes, http.MethodGet, "cameras", "", "", nil)
	if !strings.Contains(r.Body.String(), `"cameras":[]`) {
		t.Fatalf("unexpected state after deletion: %s", r.Body)
	}
}

func TestProbeFollowsPrivatePlaylistAndReadsFirstMedia(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/video/home.m3u8":
			http.Redirect(w, r, "master.m3u8", http.StatusFound)
		case "/video/master.m3u8":
			io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000\nvariant.m3u8\n")
		case "/video/variant.m3u8":
			io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\nfirst.ts\n")
		case "/video/first.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			w.Write(append([]byte{0x47}, make([]byte, 187)...))
		case "/video/invalid.m3u8":
			io.WriteString(w, "<html>nothing to see</html>")
		case "/video/forbidden.m3u8":
			w.WriteHeader(403)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	v, routes, _ := stableAPI(t)
	for _, fixture := range []struct {
		url, message string
		ok           bool
	}{
		{upstream.URL + "/video/home.m3u8", "首个视频分片", true},
		{upstream.URL + "/video/invalid.m3u8", "没有收到 HLS 播放列表", false},
		{upstream.URL + "/video/forbidden.m3u8", "未通过授权", false},
		{"https://8.8.8.8/live.m3u8", "局域网 HLS", false},
	} {
		body, _ := json.Marshal(map[string]string{"hlsUrl": fixture.url})
		r := stableRequest(v, routes, http.MethodPost, "cameras/probe", "http://nas.local:9090",
			"application/json", bytes.NewReader(body))
		var output struct {
			OK      bool   `json:"ok"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal(r.Body.Bytes(), &output); err != nil || r.Code != 200 ||
			output.OK != fixture.ok || !strings.Contains(output.Message, fixture.message) ||
			strings.Contains(output.Message, fixture.url) {
			t.Fatalf("unexpected probe status %d and body %s", r.Code, r.Body)
		}
	}
}

func TestSharedFolderSnapshotAndRangeRemainAfterDeletingCamera(t *testing.T) {
	v, routes, data := stableAPI(t)
	const origin = "http://nas.local:9090"
	post := func(method, path string, data any) *httptest.ResponseRecorder {
		body, _ := json.Marshal(data)
		return stableRequest(v, routes, method, path, origin, "application/json", bytes.NewReader(body))
	}
	directory := post(http.MethodPost, "storage/mkdir", map[string]string{"path": data, "name": "家庭录像"})
	if directory.Code != 201 {
		t.Fatalf("create folder: %d %s", directory.Code, directory.Body)
	}
	r := post(http.MethodPatch, "storage", map[string]any{"recordingsDir": filepath.Join(data, "家庭录像"), "minFreeGB": 0})
	if r.Code != 200 {
		t.Fatalf("update recording location: %d %s", r.Code, r.Body)
	}
	if r := post(http.MethodPatch, "storage", map[string]any{"recordingsDir": t.TempDir()}); r.Code != 400 {
		t.Fatalf("path outside granted storage accepted: %d", r.Code)
	}
	add := post(http.MethodPost, "cameras", map[string]string{"name": "客厅", "hlsUrl": "http://127.0.0.1/live.m3u8"})
	var channel cameraEntry
	if err := json.Unmarshal(add.Body.Bytes(), &channel); err != nil || add.Code != 201 {
		t.Fatalf("create camera: %d %s", add.Code, add.Body)
	}
	frame := image.NewRGBA(image.Rect(0, 0, 4, 3))
	frame.Set(0, 0, color.RGBA{R: 30, A: 255})
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, frame, nil); err != nil {
		t.Fatal(err)
	}
	address := "cameras/" + channel.ID
	snap := stableRequest(v, routes, http.MethodPost, address+"/snapshot", origin, "image/jpeg", bytes.NewReader(buf.Bytes()))
	var photo recording
	if err := json.Unmarshal(snap.Body.Bytes(), &photo); err != nil || snap.Code != 201 ||
		!strings.Contains(photo.Path, filepath.Join("家庭录像", "客厅", "抓拍")) {
		t.Fatalf("snapshot: %d %s", snap.Code, snap.Body)
	}
	reply := stableRequest(v, routes, http.MethodDelete, address, origin, "", nil)
	if reply.Code != 204 {
		t.Fatalf("remove camera: %d %s", reply.Code, reply.Body)
	}
	list := stableRequest(v, routes, http.MethodGet, "recordings?type=snapshot&cameraId="+channel.ID, "", "", nil)
	if list.Code != 200 || !strings.Contains(list.Body.String(), photo.ID) {
		t.Fatalf("capture changed on camera deletion: %d %s", list.Code, list.Body)
	}
	req := httptest.NewRequest(http.MethodGet, v.mount+"/api/recordings/"+photo.ID+"/file?download=1", nil)
	req.Header.Set("Range", "bytes=0-2")
	file := httptest.NewRecorder()
	routes.ServeHTTP(file, req)
	if file.Code != 206 || !bytes.Equal(file.Body.Bytes(), buf.Bytes()[:3]) ||
		!strings.HasPrefix(file.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("unexpected download range: %d", file.Code)
	}
	del := stableRequest(v, routes, http.MethodDelete, "recordings/"+photo.ID, origin, "", nil)
	if del.Code != 204 {
		t.Fatalf("delete photo: %d %s", del.Code, del.Body)
	}
	if _, err := os.Stat(photo.Path); !os.IsNotExist(err) {
		t.Fatalf("deleted photo still exists: %v", err)
	}
}
