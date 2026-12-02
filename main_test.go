package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testViewer(t *testing.T, content string) *viewer {
	t.Helper()
	settings := filepath.Join(t.TempDir(), "cameras.json")
	if err := os.WriteFile(settings, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	v, err := newViewer(settings, "/openclaw/apps/camera-viewer")
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func localRequest(t *testing.T, handler http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
	return response
}

func TestHLSRewritesNestedPlaylistAndStreamsPrivateSegments(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
			t.Error("browser credentials reached upstream")
		}
		switch r.URL.Path {
		case "/hls/camera/main.m3u8":
			if r.URL.RawQuery != "token=private-master" {
				t.Error("upstream master query was lost")
			}
			w.Header().Set("Set-Cookie", "upstream-test=restricted")
			http.Redirect(w, r, "variant/master.m3u8?session_id=private-session", http.StatusFound)
		case "/hls/camera/variant/master.m3u8":
			if r.URL.RawQuery != "session_id=private-session" {
				t.Error("upstream HLS session query was lost")
			}
			fmt.Fprint(w, "#EXTM3U\r\n#EXT-X-STREAM-INF:BANDWIDTH=120000\r\nlevel\r\n")
		case "/hls/camera/variant/level":
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:2,\nsegment.ts?ticket=private-fragment\n")
		case "/hls/camera/variant/segment.ts", "/hls/camera/variant/init.mp4":
			if r.URL.Path == "/hls/camera/variant/segment.ts" && (r.URL.RawQuery != "ticket=private-fragment" || r.Header.Get("Range") != "bytes=0-2") {
				t.Error("segment token or range did not reach upstream")
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Range", "bytes 0-2/3")
			w.WriteHeader(http.StatusPartialContent)
			fmt.Fprint(w, "abc")
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	v := testViewer(t, fmt.Sprintf(`[{"id":"living-room","name":"客厅","hlsUrl":%q}]`, upstream.URL+"/hls/camera/main.m3u8?token=private-master"))
	routes := v.routes()
	list := localRequest(t, routes, v.mount+"/api/cameras")
	if list.Code != 200 || !strings.Contains(list.Body.String(), "客厅") || strings.Contains(list.Body.String(), "private-master") {
		t.Fatalf("unexpected channel list status %d, body %s", list.Code, list.Body.String())
	}

	master := localRequest(t, routes, v.mount+"/streams/living-room/index.m3u8")
	lines := strings.Split(master.Body.String(), "\n")
	if master.Code != 200 || len(lines) < 3 || !strings.HasPrefix(lines[2], v.mount+"/streams/living-room/") ||
		strings.Contains(master.Body.String(), "private-session") || master.Header().Get("Set-Cookie") != "" {
		t.Fatalf("unexpected master playlist %d %s", master.Code, master.Body.String())
	}
	variant := localRequest(t, routes, lines[2])
	parts := strings.Split(variant.Body.String(), "\n")
	if variant.Code != 200 || len(parts) < 4 || !strings.Contains(parts[1], "URI=\""+v.mount+"/streams/living-room/") ||
		strings.Contains(variant.Body.String(), "private-fragment") || !strings.HasSuffix(parts[3], ".ts") {
		t.Fatalf("unexpected media playlist %d %s", variant.Code, variant.Body.String())
	}
	r := httptest.NewRequest(http.MethodGet, parts[3], nil)
	r.Header.Set("Range", "bytes=0-2")
	r.Header.Set("Cookie", "gateway=value")
	r.Header.Set("Authorization", "Bearer private-browser")
	media := httptest.NewRecorder()
	routes.ServeHTTP(media, r)
	body, _ := io.ReadAll(media.Result().Body)
	if media.Code != 206 || media.Header().Get("Content-Type") != "video/mp2t" || string(body) != "abc" {
		t.Fatalf("unexpected segment status %d, type %s, body %q", media.Code, media.Header().Get("Content-Type"), body)
	}
}

func TestHLSFailsClosedForUnapprovedReferences(t *testing.T) {
	references := []string{
		"../elsewhere.ts", "http://192.168.1.9/streams/elsewhere.ts",
		"#EXT-X-KEY:METHOD=AES-128,URI=\"../elsewhere.key\"",
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/streams/redirect.m3u8" {
			http.Redirect(w, r, "/elsewhere/main.m3u8", http.StatusTemporaryRedirect)
			return
		}
		if r.URL.Path == "/streams/loop.m3u8" {
			http.Redirect(w, r, "/streams/loop.m3u8", http.StatusTemporaryRedirect)
			return
		}
		for index, line := range references {
			if r.URL.RawQuery == fmt.Sprintf("case=%d", index) {
				fmt.Fprint(w, "#EXTM3U\n"+line+"\n")
				return
			}
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()
	for index := range references {
		v := testViewer(t, fmt.Sprintf(`[{"id":"a","name":"客厅","hlsUrl":%q}]`,
			fmt.Sprintf("%s/streams/main.m3u8?case=%d", upstream.URL, index)))
		reply := localRequest(t, v.routes(), v.mount+"/streams/a/index.m3u8")
		if reply.Code != 502 {
			t.Fatalf("unapproved playlist returned status %d", reply.Code)
		}
	}
	v := testViewer(t, fmt.Sprintf(`[{"id":"b","name":"阳台","hlsUrl":%q},{"id":"loop","name":"循环","hlsUrl":%q}]`,
		upstream.URL+"/streams/redirect.m3u8", upstream.URL+"/streams/loop.m3u8"))
	routes := v.routes()
	for _, entry := range []struct {
		path   string
		status int
	}{
		{"/streams/b/forged-token.ts", 404},
		{"/streams/b/index.m3u8", 502},
		{"/streams/loop/index.m3u8", 502},
	} {
		if reply := localRequest(t, routes, v.mount+entry.path); reply.Code != entry.status {
			t.Fatalf("%s returned %d, want %d", entry.path, reply.Code, entry.status)
		}
	}
}

func TestUnconfiguredViewerIsReadyAndReportsSettingsPath(t *testing.T) {
	settings := filepath.Join(t.TempDir(), "cameras.json")
	if err := ensureConfig(settings); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(settings)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("settings did not have owner-only permissions: %v", err)
	}
	v, err := newViewer(settings, "")
	if err != nil {
		t.Fatal(err)
	}
	routes := v.routes()
	if ready := localRequest(t, routes, "/health"); ready.Code != 200 {
		t.Fatal("empty configuration prevented startup")
	}
	reply := localRequest(t, routes, "/api/cameras")
	if reply.Code != 200 || !strings.Contains(reply.Body.String(), `"cameras":[]`) || !strings.Contains(reply.Body.String(), settings) {
		t.Fatalf("unexpected empty setup state %d %s", reply.Code, reply.Body.String())
	}
}
