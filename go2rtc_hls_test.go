package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const syntheticGo2RTCCamera = "go2rtc-aaaaaaaaaaaaaaaaaaaaaaaa"

// Mimic the upstream protocol: each master allocates a session, and reading
// any fragment consumes the next bytes even when the n query repeats.
type fakeGo2RTCHLS struct {
	mu       sync.Mutex
	masters  int
	sessions map[string]int
}

func (f *fakeGo2RTCHLS) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if request.URL.Path == go2rtcMasterPath {
		f.masters++
		id := fmt.Sprintf("T%07d", f.masters)
		f.sessions[id] = 0
		fmt.Fprintf(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=192000,CODECS=\"hvc1\"\nhls/playlist.m3u8?id=%s", id)
		return
	}
	id := request.URL.Query().Get("id")
	sequence, ok := f.sessions[id]
	if !ok {
		http.NotFound(w, request)
		return
	}
	switch request.URL.Path {
	case go2rtcMediaPath:
		fmt.Fprintf(w, "#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:%d\n#EXT-X-MAP:URI=\"init.mp4?id=%s\"\n#EXTINF:0.5,\nsegment.m4s?id=%s&n=%d\n#EXTINF:0.5,\nsegment.m4s?id=%s&n=%d\n",
			sequence, id, id, sequence, id, sequence+1)
	case go2rtcInitPath:
		w.Header().Set("Content-Type", "video/mp4")
		w.Write([]byte{0, 0, 0, 8, 'f', 't', 'y', 'p'})
	case go2rtcMP4Path:
		w.Header().Set("Content-Type", "video/iso.segment")
		w.Write([]byte{0, 0, 0, 9, 'm', 'o', 'o', 'f', byte(sequence)})
		f.sessions[id]++
	default:
		http.NotFound(w, request)
	}
}

func hlsMediaLines(playlist string) []string {
	var lines []string
	for _, line := range strings.Split(playlist, "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			lines = append(lines, line)
		}
	}
	return lines
}

func TestGo2RTCLiveIndependentDestructiveSessionsAndRanges(t *testing.T) {
	source := &fakeGo2RTCHLS{sessions: make(map[string]int)}
	server := httptest.NewServer(source)
	defer server.Close()
	v, routes, _ := stableAPI(t)
	_, err := v.app.config.UpdateCameras(func([]camera) ([]camera, error) {
		return []camera{{ID: syntheticGo2RTCCamera, Name: "Fixture",
			HLSURL: server.URL + go2rtcMasterPath + "?src=" + syntheticGo2RTCCamera + "&mp4=all"}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	get := func(method, url, requestedRange string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(method, url, nil)
		if requestedRange != "" {
			request.Header.Set("Range", requestedRange)
		}
		response := httptest.NewRecorder()
		routes.ServeHTTP(response, request)
		if response.Code != http.StatusOK && response.Code != http.StatusPartialContent {
			t.Fatalf("media status %d for %s: %s", response.Code, method, response.Body)
		}
		return response
	}
	root := v.mount + "/streams/" + syntheticGo2RTCCamera + "/index.m3u8"
	get(http.MethodHead, root, "")
	openBrowser := func() []string {
		t.Helper()
		master := hlsMediaLines(get(http.MethodGet, root, "").Body.String())
		if len(master) != 1 {
			t.Fatalf("expected one signed variant, got %d", len(master))
		}
		media := hlsMediaLines(get(http.MethodGet, master[0], "").Body.String())
		if len(media) != 2 || media[0] == media[1] {
			t.Fatalf("expected two signed segments, got %d", len(media))
		}
		return media
	}
	first, second := openBrowser(), openBrowser()
	// The first browser asks for its second chunk before its first.
	for _, item := range []struct {
		uri   string
		value byte
	}{{first[1], 1}, {first[0], 0}, {second[0], 0}, {first[1], 1}, {second[1], 1}} {
		response := get(http.MethodGet, item.uri, "bytes=8-8")
		if response.Code != http.StatusPartialContent ||
			response.Header().Get("Content-Type") != "video/mp4" ||
			!bytes.Equal(response.Body.Bytes(), []byte{item.value}) {
			t.Fatalf("wrong fMP4 fragment: %d %x", response.Code, response.Body.Bytes())
		}
	}
	source.mu.Lock()
	defer source.mu.Unlock()
	if source.masters != 2 || source.sessions["T0000001"] != 2 || source.sessions["T0000002"] != 2 {
		t.Fatalf("upstream received a duplicate consume or shared sessions: %v", source.sessions)
	}
}

func TestGo2RTCRecordingReusesSessionAndResetsTimeline(t *testing.T) {
	source := &fakeGo2RTCHLS{sessions: make(map[string]int)}
	fixture := httptest.NewServer(source)
	defer fixture.Close()
	store, cfg, _ := fixtureRecordingStore(t)
	v, err := newViewer("cameras.json", "")
	if err != nil {
		t.Fatal(err)
	}
	cam := camera{ID: syntheticGo2RTCCamera, Name: "Fixture", HLSURL: fixture.URL + go2rtcMasterPath + "?src=" + syntheticGo2RTCCamera + "&mp4"}
	job := &recorderJob{camera: cam, source: "automatic"}
	base, err := parseHLSURL(cam.HLSURL)
	if err != nil {
		t.Fatal(err)
	}
	manager := &recorder{viewer: v, store: store, ctx: t.Context()}
	active := &recorderCapture{seen: make(map[uint64]string), go2rtc: &go2rtcRecorderSession{}}
	poll := func() {
		t.Helper()
		if _, err := manager.capturePoll(t.Context(), job, base, cfg, active); err != nil {
			t.Fatal(err)
		}
	}
	poll()
	poll()
	source.mu.Lock()
	if source.masters != 1 || source.sessions["T0000001"] != 4 {
		t.Errorf("recorder session/consumes before interruption: %d %v", source.masters, source.sessions)
	}
	delete(source.sessions, "T0000001")
	source.mu.Unlock()
	poll()
	manager.finalize(active)

	items := store.List(cam.ID, "", "video")
	if len(items) != 2 {
		t.Fatalf("got %d files after provider restart", len(items))
	}
	var sizes []string
	for _, item := range items {
		body, err := os.ReadFile(item.Path)
		if err != nil || !bytes.HasPrefix(body, []byte{0, 0, 0, 8, 'f', 't', 'y', 'p'}) || item.Format != "mp4" {
			t.Fatalf("invalid archived content %x: %v", body, err)
		}
		sizes = append(sizes, strconv.Itoa(len(body)))
	}
	joined := strings.Join(sizes, ",")
	if joined != "26,44" && joined != "44,26" {
		t.Fatalf("expected two independently initialized recordings, got file sizes %v", sizes)
	}
}
