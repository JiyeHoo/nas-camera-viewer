package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestConfigStorePreservesLegacyArrayAndPrivatePermissions(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "cameras.json")
	legacy := []byte(`[{"id":"legacy","name":"客厅","hlsUrl":"http://192.168.1.20/live/cam.m3u8"}]`)
	if err := os.WriteFile(path, legacy, 0644); err != nil {
		t.Fatal(err)
	}
	store, err := newConfigStore(path, home, defaultSettings(""))
	if err != nil {
		t.Fatal(err)
	}
	cameras, err := store.Cameras()
	if err != nil || len(cameras) != 1 || cameras[0].ID != "legacy" || cameras[0].RecordEnabled {
		t.Fatalf("legacy configuration: %+v, %v", cameras, err)
	}
	initial, err := store.Settings()
	if err != nil || initial != defaultSettings("") {
		t.Fatalf("initial settings: %+v, %v", initial, err)
	}
	for _, name := range []string{"cameras.json", "settings.json"} {
		info, err := os.Stat(filepath.Join(home, name))
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("private file %s: %v, %v", name, info, err)
		}
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(after, legacy) {
		t.Fatalf("legacy file was rewritten: %s, %v", after, err)
	}
}

func TestConfigStoreConcurrentUpdatesAndFailedMutation(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "cameras.json")
	store, err := newConfigStore(path, home, defaultSettings(""))
	if err != nil {
		t.Fatal(err)
	}
	const count = 12
	var wait sync.WaitGroup
	for i := range count {
		wait.Go(func() {
			_, err := store.UpdateCameras(func(cameras []camera) ([]camera, error) {
				return append(cameras, camera{
					ID: fmt.Sprintf("camera-%d", i), Name: "摄像头", HLSURL: "http://127.0.0.1/live/cam.m3u8",
					RecordEnabled: true, SortOrder: i,
				}), nil
			})
			if err != nil {
				t.Errorf("update camera: %v", err)
			}
			_, err = store.UpdateSettings(func(current settings) (settings, error) {
				current.MaxTotalGB++
				return current, nil
			})
			if err != nil {
				t.Errorf("update settings: %v", err)
			}
		})
	}
	wait.Wait()
	cameras, err := store.Cameras()
	if err != nil || len(cameras) != count {
		t.Fatalf("concurrent camera updates: %+v, %v", cameras, err)
	}
	current, err := store.Settings()
	if err != nil || current.MaxTotalGB != 300+count {
		t.Fatalf("concurrent settings updates: %+v, %v", current, err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateCameras(func(cameras []camera) ([]camera, error) {
		cameras[0].HLSURL = "https://8.8.8.8/live/cam.m3u8"
		return cameras, nil
	}); err == nil {
		t.Fatal("accepted external HLS URL")
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("invalid mutation changed camera settings: %v", err)
	}
	invalid := current
	invalid.SliceMinutes = 11
	if err := store.SaveSettings(invalid); err == nil {
		t.Fatal("accepted unsupported slice duration")
	}
	if persisted, err := store.Settings(); err != nil || persisted != current {
		t.Fatalf("invalid mutation changed recording settings: %+v, %v", persisted, err)
	}
	if _, err := store.UpdateCameras(func([]camera) ([]camera, error) { return nil, nil }); err != nil {
		t.Fatal(err)
	}
	if after, err := os.ReadFile(path); err != nil || string(after) != "[]\n" {
		t.Fatalf("delete-last did not maintain legacy array: %s, %v", after, err)
	}
	files, err := os.ReadDir(home)
	if err != nil || len(files) != 2 {
		t.Fatalf("temporary files remain: %v, %v", files, err)
	}
}

func TestPrivateConfigRefusesAliases(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "cameras.json")
	outside := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(outside, []byte("[]\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, path); err != nil {
		t.Fatal(err)
	}
	if _, err := readCameras(path); err == nil {
		t.Fatal("read a symlinked private config")
	}
	if err := writePrivateDocument(path, []camera{}, false); err == nil {
		t.Fatal("replaced a symlinked private config")
	}
	if info, err := os.Stat(outside); err != nil || info.Mode().Perm() != 0644 {
		t.Fatal("changed target metadata while rejecting a symlink")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(outside, path); err != nil {
		t.Fatal(err)
	}
	if _, err := readCameras(path); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected hard-link result: %v", err)
	}
}
