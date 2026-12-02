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

func TestGo2RTCXiaomiDiscoveryAndPTZ3Profiles(t *testing.T) {
	var listCalls atomic.Int32
	writes := make(chan string, 5)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/xiaomi":
			listCalls.Add(1)
			if r.URL.Query().Get("id") == "" {
				io.WriteString(w, `["10001"]`)
				return
			}
			io.WriteString(w, `{"sources":[
				{"name":"A","url":"xiaomi://10001:cn@192.168.1.30?model=chuangmi.camera.069a01&did=2101"},
				{"name":"B","url":"xiaomi://10001:cn@192.168.1.31?model=chuangmi.camera.069a02&did=2102"}
			]}`)
		case "/api/streams":
			if r.Method != http.MethodPut {
				t.Error("expected a stream PUT")
			}
			writes <- r.URL.Query().Get("src")
		default:
			t.Error("unexpected provider route")
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer provider.Close()
	client := newGo2RTCXiaomi(provider.URL, func(*http.Request) bool { return true })
	current, err := client.list(t.Context())
	if err != nil || len(current) != 2 || listCalls.Load() != 2 {
		t.Fatalf("initial device discovery failed: %v", err)
	}
	id := current[0].ID
	current[0].Name = "cache mutation"
	if stored, err := client.discovered(t.Context()); err != nil || stored[0].Name != "A" || listCalls.Load() != 2 {
		t.Fatalf("import did not reuse an independent authorized device snapshot: %v", err)
	}
	for _, test := range []struct {
		profile go2RTCXiaomiProfile
		query   string
	}{
		{go2RTCXiaomiPTZ3TCP, "did=2101&model=chuangmi.camera.069a01&transport=tcp"},
		{go2RTCXiaomiPTZ3VideoOnly, "audio=0&did=2101&model=chuangmi.camera.069a01&transport=tcp"},
		{go2RTCXiaomiPTZ3AutoQuality, "audio=0&did=2101&model=chuangmi.camera.069a01&subtype=0&transport=tcp"},
		{go2RTCXiaomiDefault, "did=2101&model=chuangmi.camera.069a01"},
	} {
		if err := client.attachWithProfile(t.Context(), id, id, test.profile); err != nil {
			t.Fatalf("profile %d: %v", test.profile, err)
		}
		if source := <-writes; source != "xiaomi://10001:cn@192.168.1.30?"+test.query {
			t.Errorf("profile %d altered its validated camera or extra options", test.profile)
		}
	}
	other := current[1].ID
	if err := client.attachWithProfile(t.Context(), other, other, go2RTCXiaomiPTZ3TCP); !errors.Is(err, errGo2RTCDevice) {
		t.Error("a PTZ 3 profile was accepted for another model")
	}
	if err := client.attachWithProfile(t.Context(), id, id, go2RTCXiaomiProfile(255)); !errors.Is(err, errGo2RTCDevice) {
		t.Error("an unknown profile was accepted")
	}
	if _, err := client.list(t.Context()); err != nil || listCalls.Load() != 4 {
		t.Fatalf("explicit refresh reused a cache: %v", err)
	}
	client.sourcesUntil = time.Now().Add(-time.Second)
	if _, err := client.discovered(t.Context()); err != nil || listCalls.Load() != 6 {
		t.Fatalf("device discovery ignored the stale cache: %v", err)
	}
}
