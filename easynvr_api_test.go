package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestEasyNVRManagedAccountAndCameraShare(t *testing.T) {
	const (
		basePath = "/vendor/"
		bearer   = "Bearer test-admin-session"
		source   = "xiaomi://account:cn@192.168.1.20?did=10&model=chuangmi.camera.069a01"
	)
	var links atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != basePath+"login" && r.URL.Path != basePath+"captcha" && r.Header.Get("Authorization") != bearer {
			t.Error("vendor API request missing authentication")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var values map[string]any
		if r.Method == http.MethodPost || r.Method == http.MethodPut {
			if err := json.NewDecoder(r.Body).Decode(&values); err != nil {
				t.Errorf("invalid vendor JSON payload: %v", err)
			}
		}
		switch r.URL.Path {
		case basePath + "captcha":
			fmt.Fprint(w, `{"captcha_id":0}`)
		case basePath + "login":
			if values["username"] != "admin" || values["password"] != easyNVRPassword("fixture-secret") || values["captcha_id"] != float64(0) {
				t.Error("unexpected vendor login payload")
			}
			fmt.Fprint(w, `{"token":"test-admin-session","is_reset_account":true,"timeout_s":3600,"user":{"id":222}}`)
		case basePath + "users/222/reset-account":
			if values["username"] != "admin" || values["password"] != easyNVRPassword("next-fixture-secret") || r.Method != http.MethodPut {
				t.Error("unexpected vendor reset payload")
			}
			fmt.Fprint(w, `{"user_id":222}`)
		case basePath + "devices":
			if r.Method == http.MethodGet {
				item := map[string]any{"id": "a-1", "name": "客厅", "protocol": "XIAOMI", "status": true}
				if links.Load() > 0 {
					item["url"] = source
				}
				json.NewEncoder(w).Encode(map[string]any{"total": 1, "items": []any{item}})
				return
			}
			links.Add(1)
			if values["protocol"] != "XIAOMI" || values["url"] != source || values["name"] != "客厅" {
				t.Error("unexpected vendor link payload")
			}
			fmt.Fprint(w, `{"device":{"id":"a-1","name":"客厅","protocol":"XIAOMI","url":"secret-source"}}`)
		case basePath + "channels":
			if r.URL.Query().Get("device_id") != "a-1" {
				t.Error("missing channel filter")
			}
			fmt.Fprint(w, `{"total":1,"items":[{"id":"c-1","device_id":"a-1","name":"客厅","protocol":"XIAOMI","status":false}]}`)
		case basePath + "channels/c-1/share":
			if r.URL.Query().Get("active_second") != "999999999" || r.Method != http.MethodGet {
				t.Error("invalid HLS share request")
			}
			fmt.Fprint(w, `{"address":{"hls":"/live/c-1/index.m3u8?token=fixture"}}`)
		case basePath + "channels/c-1/play":
			if values["active_second"] != float64(60) || r.Method != http.MethodPost {
				t.Error("invalid HLS playback request")
			}
			fmt.Fprint(w, `{"address":{"hls":"/live/c-1/index.m3u8"}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	client, err := newEasyNVRClient(server.URL + basePath)
	if err != nil {
		t.Fatal(err)
	}
	login, err := client.Login(t.Context(), "admin", "fixture-secret")
	if err != nil || !login.RequiresReset || login.UserID != "222" {
		t.Fatalf("managed login failed: %v", err)
	}
	if err := client.ResetAccount(t.Context(), login, "admin", "next-fixture-secret"); err != nil {
		t.Fatal(err)
	}
	devices, err := client.ListDevices(t.Context(), login.Token)
	if err != nil || len(devices) != 1 || devices[0].Available == nil || !*devices[0].Available {
		t.Fatalf("device list failed: %v", err)
	}
	device, err := client.LinkXiaomi(t.Context(), login.Token, "客厅", source)
	if err != nil || device.ID != "a-1" {
		t.Fatalf("Xiaomi link failed: %v", err)
	}
	device, err = client.LinkXiaomi(t.Context(), login.Token, "客厅", source)
	if err != nil || device.ID != "a-1" || links.Load() != 1 {
		t.Fatalf("Xiaomi link retry added a duplicate: %v", err)
	}
	if exposed, err := json.Marshal(device); err != nil || strings.Contains(string(exposed), "xiaomi://") {
		t.Fatalf("device API data exposed its source: %v", err)
	}
	channels, err := client.ListChannels(t.Context(), login.Token, device.ID)
	if err != nil || len(channels) != 1 || channels[0].ID != "c-1" || channels[0].Available == nil || *channels[0].Available {
		t.Fatalf("channel list failed: %v", err)
	}
	if err := client.StartHLS(t.Context(), login.Token, channels[0].ID); err != nil {
		t.Fatalf("HLS prime failed: %v", err)
	}
	hls, err := client.ShareHLS(t.Context(), login.Token, channels[0].ID)
	if err != nil || hls != server.URL+"/live/c-1/index.m3u8?token=fixture" {
		t.Fatalf("HLS share failed: %v", err)
	}
}

func TestEasyNVRClientRejectsExternalBackendRedirectAndChallenge(t *testing.T) {
	if _, err := newEasyNVRClient("http://192.168.1.20:10000"); err == nil {
		t.Fatal("accepted a non-loopback management API")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/captcha":
			fmt.Fprint(w, `{"captcha_id":9}`)
		case "/channels":
			http.Redirect(w, r, "/unexpected", http.StatusFound)
		case "/channels/channel/share":
			fmt.Fprint(w, `{"address":{"hls":"https://8.8.8.8/live/index.m3u8"}}`)
		default:
			t.Error("followed an unexpected vendor redirect or skipped the login challenge")
		}
	}))
	defer server.Close()
	client, err := newEasyNVRClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = client.Login(t.Context(), "admin", "fixture"); !errors.Is(err, errEasyNVRCaptcha) {
		t.Fatalf("did not report vendor captcha: %v", err)
	}
	if _, err = client.ListChannels(t.Context(), "fixture-token", ""); err == nil || !strings.Contains(err.Error(), "302") {
		t.Fatalf("redirect did not fail closed: %v", err)
	}
	if _, err = client.ShareHLS(t.Context(), "fixture-token", "channel"); !errors.Is(err, errEasyNVRHLS) {
		t.Fatalf("external playlist was not rejected: %v", err)
	}
}
