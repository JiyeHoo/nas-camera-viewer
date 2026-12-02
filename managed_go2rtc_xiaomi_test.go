package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGo2RTCXiaomiAuthorizationIsBoundToItsOwnerAndPhase(t *testing.T) {
	const providerSecret = "synthetic-private-provider-password"
	var requests atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, ok := r.BasicAuth()
		if r.Method != http.MethodPost || r.URL.Path != "/api/xiaomi" ||
			!ok || user != "fixture" || password != providerSecret || r.ParseForm() != nil {
			t.Error("expected form submission to the authenticated private provider")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch requests.Add(1) {
		case 1:
			if r.PostForm.Get("username") != "login@example.invalid" || r.PostForm.Get("password") != "synthetic-xiaomi-password" {
				t.Error("initial form did not contain only expected login credentials")
			}
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"captcha":"/9j/AA=="}`)
		case 2:
			if len(r.PostForm) != 1 || r.PostForm.Get("captcha") != "CA7" {
				t.Error("CAPTCHA request must only carry the CAPTCHA code")
			}
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"verify_phone":"137****0000","verify_email":"unmasked@example.invalid"}`)
		case 3:
			if len(r.PostForm) != 1 || r.PostForm.Get("verify") != "432100" {
				t.Error("verify request must only carry the verification code")
			}
			http.Error(w, providerSecret, http.StatusInternalServerError)
		case 4:
			if len(r.PostForm) != 1 || r.PostForm.Get("verify") != "432101" {
				t.Error("verify retry must preserve pending authorization")
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Error("a rejected authorization request reached upstream")
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer origin.Close()
	file := filepath.Join(t.TempDir(), "region.json")
	client := newGo2RTCXiaomi(origin.URL, func(req *http.Request) bool {
		req.SetBasicAuth("fixture", providerSecret)
		return true
	}, file)
	owner := strings.Repeat("a", 48)
	other := strings.Repeat("b", 48)
	request := go2RTCAuthInput{Username: "login@example.invalid", Password: "synthetic-xiaomi-password", Region: "tw"}
	challenge, err := client.authorize(t.Context(), owner, request)
	if err != nil || challenge.Phase != "captcha" || len(challenge.ChallengeID) != 48 ||
		challenge.CaptchaType != "image/jpeg" || challenge.Captcha != "/9j/AA==" {
		t.Fatalf("initial challenge = %+v, %v", challenge, err)
	}
	if _, err := client.authorize(t.Context(), other, request); !errors.Is(err, errGo2RTCAuthBusy) {
		t.Fatalf("another owner's request = %v", err)
	}
	if _, err := client.authorize(t.Context(), owner, go2RTCAuthInput{
		ChallengeID: challenge.ChallengeID, Verify: "432100",
	}); !errors.Is(err, errGo2RTCAuthInput) {
		t.Fatalf("wrong challenge phase = %v", err)
	}
	verification, err := client.authorize(t.Context(), owner, go2RTCAuthInput{ChallengeID: challenge.ChallengeID, Captcha: "CA7"})
	if err != nil || verification.Phase != "verify" || verification.ChallengeID == challenge.ChallengeID ||
		verification.MaskedPhone != "137****0000" || verification.MaskedEmail != "" {
		t.Fatalf("OTP challenge = %+v, %v", verification, err)
	}
	if _, err := client.authorize(t.Context(), owner, go2RTCAuthInput{
		ChallengeID: challenge.ChallengeID, Verify: "432100",
	}); !errors.Is(err, errGo2RTCAuthExpired) {
		t.Fatalf("stale challenge = %v", err)
	}
	if _, err := client.authorize(t.Context(), owner, go2RTCAuthInput{
		ChallengeID: verification.ChallengeID, Verify: "432100",
	}); !errors.Is(err, errGo2RTCAuthFailed) || strings.Contains(err.Error(), providerSecret) {
		t.Fatalf("vendor login error escaped unsanitized: %v", err)
	}
	success, err := client.authorize(t.Context(), owner, go2RTCAuthInput{ChallengeID: verification.ChallengeID, Verify: "432101"})
	if err != nil || success != (go2RTCAuthResult{Phase: "authorized"}) {
		t.Fatalf("authorization = %+v, %v", success, err)
	}
	reloaded := newGo2RTCXiaomi(origin.URL, client.addAuth, file)
	info, err := os.Stat(file)
	if err != nil || info.Mode().Perm() != 0600 || reloaded.region != "tw" {
		t.Fatalf("expected private region persistence: %v", err)
	}
}

func TestGo2RTCXiaomiOnlyProvisionsStructuredAuthorizedLocalSources(t *testing.T) {
	var changedIP atomic.Bool
	var changedStream atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			t.Error("provider credentials were not added")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/api/xiaomi":
			if r.Method != http.MethodGet {
				t.Error("unexpected auth mutation")
			}
			if r.URL.RawQuery == "" {
				io.WriteString(w, `["10001"]`)
				return
			}
			if r.URL.Query().Get("id") != "10001" || r.URL.Query().Get("region") != "cn" {
				t.Error("unexpected provider account or Mi Home region")
			}
			ip := "192.168.1.30"
			if changedIP.Load() {
				ip = "192.168.1.31"
			}
			fmt.Fprintf(w, `{"sources":[
				{"name":"客厅","url":"xiaomi://10001:cn@%s?model=chuangmi.camera.069a01&did=7654321"},
				{"name":"不同账号","url":"xiaomi://10002:cn@192.168.1.30?did=7654322&model=chuangmi.camera.069a01"},
				{"name":"回环地址","url":"xiaomi://10001:cn@127.0.0.1?did=7654323&model=chuangmi.camera.069a01"},
				{"name":"无局域网地址","url":"xiaomi://10001:cn@?did=7654324&model=chuangmi.camera.069a01"},
				{"name":"多余字段","url":"xiaomi://10001:cn@192.168.1.30?did=7654325&model=chuangmi.camera.069a01&unexpected=1"}
			]}`, ip)
		case "/api/streams":
			changedStream.Add(1)
			if r.Method != http.MethodPut || !go2RTCCameraID.MatchString(r.URL.Query().Get("name")) ||
				r.URL.Query().Get("src") != "xiaomi://10001:cn@192.168.1.31?did=7654321&model=chuangmi.camera.069a01" {
				t.Error("stream API did not receive the chosen canonical source")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusOK)
		default:
			t.Error("unexpected provider route")
		}
	}))
	defer origin.Close()
	client := newGo2RTCXiaomi(origin.URL, func(req *http.Request) bool {
		req.SetBasicAuth("fixture", "fixture")
		return true
	})
	items, err := client.list(t.Context())
	if err != nil || len(items) != 1 || items[0].Name != "客厅" || items[0].Model != "chuangmi.camera.069a01" {
		t.Fatalf("authorized device list = %+v, %v", items, err)
	}
	initial := items[0].ID
	response, _ := json.Marshal(items)
	for _, value := range []string{"10001", "192.168", "7654321", "xiaomi://"} {
		if strings.Contains(string(response), value) {
			t.Fatalf("private provider data reached browser response: %s", value)
		}
	}
	changedIP.Store(true)
	items, err = client.list(t.Context())
	if err != nil || len(items) != 1 || items[0].ID != initial {
		t.Fatalf("device ID changed when its IP changed: %+v, %v", items, err)
	}
	unknown := "go2rtc-" + strings.Repeat("a", 24)
	if err := client.attach(t.Context(), unknown, unknown); !errors.Is(err, errGo2RTCDevice) {
		t.Fatalf("unexpected source accepted: %v", err)
	}
	if err := client.attach(t.Context(), initial, "another-name"); !errors.Is(err, errGo2RTCDevice) {
		t.Fatalf("unexpected stream name accepted: %v", err)
	}
	if err := client.attach(t.Context(), initial, initial); err != nil || changedStream.Load() != 1 {
		t.Fatalf("managed source installation = %d, %v", changedStream.Load(), err)
	}
	client.sourcesUntil = time.Now().Add(-time.Second)
	if err := client.attach(t.Context(), initial, initial); !errors.Is(err, errGo2RTCDevice) {
		t.Fatalf("stale source was accepted: %v", err)
	}
}
