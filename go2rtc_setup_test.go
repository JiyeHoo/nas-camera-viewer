package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestGo2RTCOnboardingFromPhone(t *testing.T) {
	const source = "xiaomi://123456:cn@192.168.1.8?did=fixture&model=chuangmi.camera.069a01"
	const owner = "aaaaaaaabbbbbbbbccccccccddddddddeeeeeeeeffffffff"
	const origin = "http://127.0.0.1:5050"
	const secret = "test-loopback-password"
	var loginRequests atomic.Int32
	var addedStream atomic.Bool
	var compatibleMaster atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, ok := r.BasicAuth()
		if !ok || user != go2RTCLocalUser || password != secret {
			t.Error("managed request lacked its private local authentication")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/xiaomi":
			if r.Method == http.MethodPost {
				if err := r.ParseForm(); err != nil {
					t.Error(err)
				}
				switch loginRequests.Add(1) {
				case 1:
					if r.FormValue("username") != "fixture-account" || r.FormValue("password") != "fixture-password" {
						t.Error("unexpected authorization input")
					}
					w.WriteHeader(http.StatusUnauthorized)
					io.WriteString(w, `{"verify_phone":"18****44"}`)
				case 2:
					if r.FormValue("verify") != "102030" || r.FormValue("password") != "" {
						t.Error("verification must send only the code")
					}
					w.WriteHeader(http.StatusOK)
				}
				return
			}
			if r.URL.Query().Get("id") == "" {
				io.WriteString(w, `["123456"]`)
			} else {
				io.WriteString(w, `{"sources":[{"name":"客厅云台","url":"`+source+`"}]}`)
			}
		case "/api/streams":
			if r.Method != http.MethodPut || !isGo2RTCCamera(r.URL.Query().Get("name")) ||
				r.URL.Query().Get("src") != source {
				t.Error("device attachment did not use its authorized upstream source")
			}
			addedStream.Store(true)
		case go2rtcMasterPath:
			if !addedStream.Load() {
				t.Error("probe ran before registering the camera")
			}
			if r.URL.Query().Get("mp4") == "" {
				compatibleMaster.Store(true)
			}
			io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=100000\nhls/playlist.m3u8?id=abc123xy\n")
		case go2rtcMediaPath:
			io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\nsegment.ts?id=abc123xy&n=0\n")
		case go2rtcTSPath:
			w.Header().Set("Content-Type", "video/mp2t")
			w.Write(append([]byte{0x47}, make([]byte, 187)...))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	v, routes, _ := stableAPI(t)
	v.go2rtc = &managedGo2RTC{active: go2RTCEndpoint{authority: strings.TrimPrefix(upstream.URL, "http://"), password: secret},
		status: easyNVRSetupStatus{Phase: "ready", SetupURL: v.mount + "/xiaomi-provider/"}}
	call := func(method, target, from, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, from+v.mount+"/api/"+target, strings.NewReader(body))
		request.Header.Set("X-Xiaomi-Setup", owner)
		request.Header.Set("Origin", from)
		request.Header.Set("Sec-Fetch-Site", "same-origin")
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		routes.ServeHTTP(response, request)
		return response
	}
	const route = "setup/xiaomi"
	response := call("GET", route, origin, "")
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"provider":"go2rtc"`) {
		t.Fatalf("go2rtc wasn't selected: %d", response.Code)
	}
	const login = `{"username":"fixture-account","password":"fixture-password","region":"cn"}`
	if response := call("POST", route+"/authorize", "http://nas.local:9090", login); response.Code != 403 || loginRequests.Load() != 0 {
		t.Fatal("LAN HTTP accepted Xiaomi credentials")
	}
	response = call("POST", route+"/authorize", origin, login)
	var challenge go2RTCAuthResult
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &challenge) != nil ||
		challenge.Phase != "verify" || challenge.ChallengeID == "" || challenge.MaskedPhone == "" ||
		strings.Contains(response.Body.String(), "fixture-password") {
		t.Fatalf("invalid verification challenge: %d", response.Code)
	}
	verify, _ := json.Marshal(go2RTCAuthInput{Verify: "102030", ChallengeID: challenge.ChallengeID})
	if response := call("POST", route+"/authorize", origin, string(verify)); response.Code != 200 ||
		!strings.Contains(response.Body.String(), `"phase":"authorized"`) {
		t.Fatalf("verification failed: %d", response.Code)
	}
	response = call("GET", route+"/devices", origin, "")
	var listing struct {
		Items []xiaomiSetupDevice
	}
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &listing) != nil || len(listing.Items) != 1 ||
		strings.Contains(response.Body.String(), "192.168.1.8") || listing.Items[0].Added {
		t.Fatalf("device list failed: %d", response.Code)
	}
	id := listing.Items[0].ID
	raw := `{"ids":["` + id + `"]}`
	response = call("POST", route+"/devices", origin, raw)
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"added":1`) ||
		!strings.Contains(response.Body.String(), `"cameraId":"`+id+`"`) {
		t.Fatalf("camera attach failed: %d %s", response.Code, response.Body)
	}
	response = call("POST", route+"/devices", origin, raw)
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"added":0`) {
		t.Fatalf("repeated camera attach failed: %d", response.Code)
	}
	response = call("GET", "cameras/"+id, origin, "")
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"managed":true`) ||
		strings.Contains(response.Body.String(), "stream.m3u8") || strings.Contains(response.Body.String(), secret) {
		t.Fatal("managed camera exposed its upstream details")
	}
	compat := httptest.NewRecorder()
	routes.ServeHTTP(compat, httptest.NewRequest("GET", origin+v.mount+"/streams/"+id+"/video-only.m3u8", nil))
	lines := strings.Split(strings.TrimSpace(compat.Body.String()), "\n")
	if compat.Code != 200 || !compatibleMaster.Load() || len(lines) < 3 {
		t.Fatalf("compatible live playlist failed: %d", compat.Code)
	}
	variant := httptest.NewRecorder()
	routes.ServeHTTP(variant, httptest.NewRequest("GET", origin+lines[len(lines)-1], nil))
	if variant.Code != 200 || !strings.Contains(variant.Body.String(), "#EXTINF") {
		t.Fatalf("compatible live playlist lost its signed media link: %d", variant.Code)
	}
}
