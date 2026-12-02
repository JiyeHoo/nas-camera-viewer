package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestManagedXiaomiProviderAndCameraImport(t *testing.T) {
	const allowedOrigin = "http://nas.local:9090"
	const vendorToken = "fake-vendor-admin-token"
	const widgetPath = "/xiaomi-provider/proc/xiaomi/"
	const privateSource = "xiaomi://1:cn@192.168.1.30?did=fixture"
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/fixture/index.m3u8" && r.URL.Path != "/fixture/test.ts" &&
			r.Header.Get("Authorization") != "Bearer "+vendorToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/proc/xiaomi/":
			if r.Header.Get("Cookie") != "" || r.Header.Get("Referer") != "" {
				t.Error("outer user credentials reached the vendor")
			}
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Set-Cookie", "token=vendor-secret")
			io.WriteString(w, "<html>provider fixture</html>")
		case "/proc/xiaomi/api/xiaomi":
			io.WriteString(w, "[]")
		case "/devices":
			if r.Method == http.MethodPost {
				var message map[string]string
				if err := json.NewDecoder(r.Body).Decode(&message); err != nil || message["url"] != privateSource {
					t.Error("link did not reach the locally managed vendor")
				}
				io.WriteString(w, `{"device":{"id":"device-1","name":"客厅","protocol":"XIAOMI"}}`)
				return
			}
			io.WriteString(w, `{"items":[{"id":"device-1","name":"客厅","protocol":"XIAOMI"}],"total":1}`)
		case "/channels":
			io.WriteString(w, `{"items":[{"id":"channel-1","name":"客厅","device_id":"device-1","status":true}],"total":1}`)
		case "/channels/channel-1/play":
			io.WriteString(w, "{}")
		case "/channels/channel-1/share":
			io.WriteString(w, `{"address":{"hls":"/fixture/index.m3u8?proof=only-for-app"}}`)
		case "/fixture/index.m3u8":
			io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\ntest.ts\n")
		case "/fixture/test.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			w.Write(append([]byte{0x47}, make([]byte, 187)...))
		default:
			http.NotFound(w, r)
		}
	}))
	defer vendor.Close()
	v, routes, _ := stableAPI(t)
	client, err := newEasyNVRClient(vendor.URL)
	if err != nil {
		t.Fatal(err)
	}
	v.managed = &managedEasyNVR{
		mount:  v.mount + "/xiaomi-provider",
		status: easyNVRSetupStatus{Phase: "ready"},
		admin:  managedEasyNVRAdmin{client: client, login: easyNVRLogin{Token: vendorToken}, renewAt: time.Now().Add(time.Hour)},
	}
	makeRequest := func(method, suffix, origin, body string) *httptest.ResponseRecorder {
		return stableRequest(v, routes, method, "setup/xiaomi/"+suffix, origin, "application/json", strings.NewReader(body))
	}
	httpRequest := httptest.NewRequest(http.MethodGet, allowedOrigin+v.mount+widgetPath+"?parent_origin="+allowedOrigin, nil)
	httpRequest.Header.Set("Authorization", "secret-from-gateway")
	httpRequest.Header.Set("Cookie", "gateway=secret")
	httpRequest.Header.Set("Referer", "https://secret.example/")
	response := httptest.NewRecorder()
	routes.ServeHTTP(response, httpRequest)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "provider fixture") || response.Header().Get("Set-Cookie") != "" {
		t.Fatalf("unexpected protected provider response %d %s", response.Code, response.Body)
	}
	for _, trial := range []struct {
		origin string
		code   int
	}{
		{allowedOrigin, http.StatusForbidden},
		{"https://nas.local:9090", http.StatusOK},
		{"http://127.0.0.1:5050", http.StatusOK},
	} {
		request := httptest.NewRequest(http.MethodPost, trial.origin+v.mount+widgetPath+"api/xiaomi", strings.NewReader("synthetic=1"))
		request.Header.Set("Origin", trial.origin)
		result := httptest.NewRecorder()
		routes.ServeHTTP(result, request)
		if result.Code != trial.code {
			t.Fatalf("vendor POST from %s gave %d, expected %d", trial.origin, result.Code, trial.code)
		}
	}
	if response := makeRequest(http.MethodPost, "link", "https://unrelated.example", "{}"); response.Code != http.StatusForbidden {
		t.Fatalf("unexpected cross-origin status %d", response.Code)
	}
	body := `{"name":"客厅","pullUrl":"` + privateSource + `"}`
	if response := makeRequest(http.MethodPost, "link", allowedOrigin, body); response.Code != http.StatusOK ||
		!strings.Contains(response.Body.String(), `"cameraId":"xiaomi-`) || strings.Contains(response.Body.String(), privateSource) {
		t.Fatalf("unexpected link response %d %s", response.Code, response.Body)
	}
	response = makeRequest(http.MethodGet, "devices", "", "")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"id":"channel-1"`) {
		t.Fatalf("unexpected device list %d %s", response.Code, response.Body)
	}
	for range 2 {
		response = makeRequest(http.MethodPost, "devices", allowedOrigin, `{"ids":["channel-1"]}`)
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"added":0`) || strings.Contains(response.Body.String(), "only-for-app") {
			t.Fatalf("unexpected import result %d %s", response.Code, response.Body)
		}
	}
	cameras, err := v.app.config.Cameras()
	if err != nil || len(cameras) != 1 || !strings.Contains(cameras[0].HLSURL, "only-for-app") {
		t.Fatal("expected one private address after repeated import")
	}
	response = stableRequest(v, routes, http.MethodGet, "cameras/"+cameras[0].ID, "", "", nil)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"managed":true`) ||
		strings.Contains(response.Body.String(), "only-for-app") {
		t.Fatal("managed camera detail exposed its upstream address")
	}
}
