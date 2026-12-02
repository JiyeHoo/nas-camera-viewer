package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestGo2RTCPackagePublishesOnlyVerifiedBytes(t *testing.T) {
	const payload = "pinned executable fixture"
	digest := sha256.Sum256([]byte(payload))
	pkg := go2RTCPackage{size: int64(len(payload)), sha256: hex.EncodeToString(digest[:])}
	root := t.TempDir()
	destination := filepath.Join(root, "go2rtc")
	if err := pkg.installBinary(t.Context(), strings.NewReader(payload), destination); err != nil {
		t.Fatal(err)
	}
	if ok, err := pkg.installed(destination); !ok || err != nil {
		t.Fatalf("verified binary not detected: %v", err)
	}
	if err := pkg.installBinary(t.Context(), strings.NewReader(payload+"!"), destination); err == nil {
		t.Fatal("a mismatched package replaced the verified binary")
	}
	if ok, err := pkg.installed(destination); !ok || err != nil {
		t.Fatalf("the valid binary changed after failed verification: %v", err)
	}
	files, err := os.ReadDir(root)
	if err != nil || len(files) != 1 {
		t.Fatalf("install left a staging file: %v, %v", files, err)
	}
}

func TestGo2RTCUsesOnlyVerifiedBundledSibling(t *testing.T) {
	const contents = "upstream program"
	digest := sha256.Sum256([]byte(contents))
	pkg := go2RTCPackage{name: "go2rtc_linux_arm64", size: int64(len(contents)), sha256: hex.EncodeToString(digest[:])}
	for _, item := range []struct {
		name     string
		prepare  func(string) error
		present  bool
		accepted bool
	}{
		{name: "absent"},
		{name: "verified sibling", present: true, accepted: true, prepare: func(path string) error {
			return os.WriteFile(path, []byte(contents), 0600)
		}},
		{name: "wrong length", present: true, prepare: func(path string) error {
			return os.WriteFile(path, []byte("wrong"), 0600)
		}},
		{name: "same length wrong hash", present: true, prepare: func(path string) error {
			return os.WriteFile(path, []byte(strings.Repeat("x", len(contents))), 0600)
		}},
		{name: "broken symlink", present: true, prepare: func(path string) error {
			return os.Symlink(filepath.Join(filepath.Dir(path), "missing"), path)
		}},
		{name: "directory", present: true, prepare: func(path string) error {
			return os.Mkdir(path, 0700)
		}},
	} {
		t.Run(item.name, func(t *testing.T) {
			release := t.TempDir()
			sibling := filepath.Join(release, pkg.name)
			if item.prepare != nil {
				if err := item.prepare(sibling); err != nil {
					t.Fatal(err)
				}
			}
			executable := filepath.Join(release, "nas-camera-viewer")
			destination := filepath.Join(t.TempDir(), "private")
			present, err := pkg.useBundle(t.Context(), executable, destination, false)
			if present != item.present || (err == nil) != (!item.present || item.accepted) {
				t.Fatalf("unexpected sibling result %t, %v", present, err)
			}
			if installed, err := pkg.installed(destination); installed != item.accepted || err != nil {
				t.Fatalf("unexpected installed result %t, %v", installed, err)
			}
			if item.present && !item.accepted {
				if present, err := pkg.useBundle(t.Context(), executable, destination, true); !present || err == nil {
					t.Fatal("a private existing program must not hide a corrupt bundled sibling")
				}
			}
		})
	}
}

func TestGo2RTCDownloadRedirectPolicy(t *testing.T) {
	first := &http.Request{URL: &url.URL{Scheme: "https", Host: "github.com"}}
	for _, item := range []struct {
		target  string
		allowed bool
	}{
		{"https://release-assets.githubusercontent.com/asset", true},
		{"https://objects.githubusercontent.com/asset", true},
		{"http://release-assets.githubusercontent.com/asset", false},
		{"https://release-assets.githubusercontent.com:8443/asset", false},
		{"https://someone@release-assets.githubusercontent.com/asset", false},
		{"https://github.com/other", false},
		{"https://example.test/asset", false},
	} {
		r, err := http.NewRequest(http.MethodGet, item.target, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := go2RTCCheckRedirect(r, []*http.Request{first}); (err == nil) != item.allowed {
			t.Fatalf("%s: %v", item.target, err)
		}
		if err := go2RTCCheckRedirect(r, []*http.Request{first, first}); err == nil {
			t.Fatal("redirect must not chain")
		}
	}
}

func TestGo2RTCPrivateSetupAndScopedAuthorization(t *testing.T) {
	manager := &managedGo2RTC{root: t.TempDir()}
	first, err := manager.configure()
	if err != nil {
		t.Fatal(err)
	}
	data, err := readPrivateDocument(filepath.Join(manager.root, "runtime.json"))
	if err != nil {
		t.Fatal(err)
	}
	var options struct {
		App struct{ Modules []string }
		API struct {
			Listen     string
			LocalAuth  bool     `json:"local_auth"`
			AllowPaths []string `json:"allow_paths"`
		}
	}
	if err := json.Unmarshal(data, &options); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(options.App.Modules, []string{"api", "hls", "xiaomi"}) ||
		!options.API.LocalAuth || !strings.HasPrefix(options.API.Listen, "127.0.0.1:") ||
		slices.Contains(options.API.AllowPaths, "/api/config") || slices.Contains(options.API.AllowPaths, "/api/restart") {
		t.Fatalf("unexpected go2rtc security options: %+v", options)
	}
	mutableConfig := filepath.Join(manager.root, "state.yaml")
	if err := os.WriteFile(mutableConfig, []byte("streams: {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	second, err := manager.configure()
	if err != nil {
		t.Fatal(err)
	}
	if first.authority != second.authority || first.password == second.password {
		t.Fatal("a restart must keep the HLS port and rotate the local service password")
	}
	if kept, _ := os.ReadFile(mutableConfig); string(kept) != "streams: {}\n" {
		t.Fatalf("mutable state got replaced: %q", kept)
	}
	manager.update("ready", "", second)
	for _, host := range []string{"http://" + second.authority, "https://" + second.authority, "http://localhost", "http://example.test"} {
		req, err := http.NewRequest(http.MethodGet, host+"/api/stream.m3u8", nil)
		if err != nil {
			t.Fatal(err)
		}
		match := host == manager.baseURL()
		if manager.authorize(req) != match {
			t.Fatalf("unexpected authorization scope for %s", host)
		}
		user, secret, present := req.BasicAuth()
		if (user == go2RTCLocalUser && secret == second.password && present) != match {
			t.Fatalf("unexpected authorization headers for %s", host)
		}
	}
}
