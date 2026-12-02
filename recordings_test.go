package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func fixtureRecordingStore(t *testing.T) (*recordingStore, settings, string) {
	t.Helper()
	home := t.TempDir()
	disk := t.TempDir()
	store, err := newRecordingStore(home, os.OpenRoot, func(string) (uint64, error) { return 500 * uint64(decimalGB), nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.index.Close() })
	return store, settings{RecordingsDir: disk, SliceMinutes: 10}, home
}

func sampleRecording(t *testing.T, store *recordingStore, cfg settings, at time.Time, data string) recording {
	t.Helper()
	cam := camera{ID: "fixture", Name: "合成摄像头"}
	file, err := store.begin(cam, cfg, at, "video", "ts", "manual")
	if err != nil {
		t.Fatal(err)
	}
	if err := file.append(strings.NewReader(data), int64(len(data)), 1.25); err != nil {
		t.Fatal(err)
	}
	record, err := file.close(true)
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func TestRecordingIndexAndCleanerProtectForeignMedia(t *testing.T) {
	store, cfg, home := fixtureRecordingStore(t)
	old := sampleRecording(t, store, cfg, time.Now().AddDate(0, 0, -5), "old")
	current := sampleRecording(t, store, cfg, time.Now(), "present")
	snapshot, err := store.Snapshot(camera{ID: "fixture", Name: "合成摄像头"}, []byte{0xff, 0xd8, 0xff, 1}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(filepath.Dir(old.Path), "230000_合成摄像头.ts")
	if err := os.WriteFile(foreign, []byte("foreign"), 0600); err != nil {
		t.Fatal(err)
	}
	reopened, err := newRecordingStore(home, os.OpenRoot, store.freeBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.index.Close()
	if found := reopened.List("fixture", current.Date, "video"); len(found) != 1 || found[0].ID != current.ID {
		t.Fatalf("filtered recordings: %+v", found)
	}
	if found := reopened.List("fixture", snapshot.Date, "snapshot"); len(found) != 1 || found[0].ID != snapshot.ID {
		t.Fatalf("filtered snapshots: %+v", found)
	}
	cfg.RetentionDays = 2
	reopened.mu.Lock()
	err = reopened.makeSpaceLocked(cfg, 0)
	reopened.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired file was kept: %v", err)
	}
	if data, err := os.ReadFile(foreign); err != nil || string(data) != "foreign" {
		t.Fatalf("foreign file changed: %q %v", data, err)
	}
	if err := os.Remove(current.Path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(current.Path, []byte("new-file"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := reopened.Delete(current.ID); err == nil {
		t.Fatal("deleted a replacement that does not belong to the app")
	}
	if data, err := os.ReadFile(current.Path); err != nil || string(data) != "new-file" {
		t.Fatalf("replacement changed: %q %v", data, err)
	}
}

func TestQuotaCannotUseUntrackedDiskOrDeleteSnapshots(t *testing.T) {
	store, cfg, _ := fixtureRecordingStore(t)
	old := sampleRecording(t, store, cfg, time.Now().Add(-time.Hour), "older")
	young := sampleRecording(t, store, cfg, time.Now(), "latest")
	cfg.MaxTotalGB = 1
	reservation := decimalGB - young.SizeBytes
	if err := store.reserve(cfg, reservation); err != nil {
		t.Fatal(err)
	}
	store.finishReservation(cfg.RecordingsDir, reservation, 0)
	if _, err := os.Stat(old.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("quota did not delete the oldest app file: %v", err)
	}
	cfg.MaxTotalGB, cfg.MinFreeGB = 0, 1
	store.freeBytes = func(string) (uint64, error) { return uint64(decimalGB - 1), nil }
	if err := store.reserve(cfg, 1); !errors.Is(err, errRecordingCapacity) {
		t.Fatalf("reserve with insufficient free bytes: %v", err)
	}
	if _, err := os.Stat(young.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("disk space pressure did not consider the next oldest video: %v", err)
	}
}

func TestRecorderDeduplicatesRollingSignedMediaAndClosesSlice(t *testing.T) {
	store, cfg, _ := fixtureRecordingStore(t)
	var requests atomic.Int64
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cam/index.m3u8":
			http.Redirect(w, r, "/cam/master.m3u8?session=a", http.StatusFound)
		case "/cam/master.m3u8":
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=10000\nvariant/stream.m3u8\n")
		case "/cam/variant/stream.m3u8":
			poll := requests.Add(1)
			if poll == 1 {
				fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:10\n#EXTINF:1,\n10.ts?session=first\n#EXTINF:1,\n11.ts?session=first\n")
			} else {
				fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:11\n#EXTINF:1,\n11.ts?session=%d\n#EXTINF:1,\n12.ts?session=%d\n", poll, poll)
			}
		case "/cam/variant/10.ts", "/cam/variant/11.ts", "/cam/variant/12.ts":
			w.Write([]byte("G" + filepath.Base(r.URL.Path)[:2]))
		default:
			http.NotFound(w, r)
		}
	}))
	defer fixture.Close()
	viewer, err := newViewer("cameras.json", "")
	if err != nil {
		t.Fatal(err)
	}
	cam := camera{ID: "fixture", Name: "门口", HLSURL: fixture.URL + "/cam/index.m3u8"}
	manager := newRecorder(viewer, store, func() settings { return cfg })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	defer manager.Close(ctx)
	manager.Sync([]camera{cam})
	if err := manager.Start(cam); err != nil {
		t.Fatal(err)
	}
	for requests.Load() < 3 && ctx.Err() == nil {
		time.Sleep(20 * time.Millisecond)
	}
	if err := manager.Close(ctx); err != nil {
		t.Fatal(err)
	}
	list := store.List(cam.ID, "", "video")
	if len(list) != 1 || list[0].DurationSeconds != 3 || list[0].Source != "manual" {
		t.Fatalf("expected one finalized three-segment recording: %+v", list)
	}
	record, file, err := store.Open(list[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	body, err := io.ReadAll(file)
	if err != nil || string(body) != "G10G11G12" {
		t.Fatalf("unexpected media payload %q: %v", body, err)
	}
	vod, err := record.VOD()
	if err != nil || !strings.Contains(vod, "#EXT-X-BYTERANGE:3@6\n./file") || strings.Count(vod, "#EXTINF:") != 3 ||
		!strings.Contains(vod, "#EXT-X-ENDLIST") {
		t.Fatalf("unexpected VOD: %s %v", vod, err)
	}
}

func TestRecorderFMP4RangeAndDiscontinuity(t *testing.T) {
	store, cfg, _ := fixtureRecordingStore(t)
	mapBox := append([]byte{0, 0, 0, 8}, []byte("ftyp")...)
	fragBox := append([]byte{0, 0, 0, 8}, []byte("moof")...)
	source := bytes.Join([][]byte{mapBox, fragBox, fragBox}, nil)
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cam/index.m3u8":
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:100\n#EXT-X-MAP:URI=\"all.mp4\",BYTERANGE=\"8@0\"\n#EXTINF:1,\n#EXT-X-BYTERANGE:8@8\nall.mp4\n#EXT-X-DISCONTINUITY\n#EXTINF:1,\n#EXT-X-BYTERANGE:8\nall.mp4\n#EXT-X-ENDLIST\n")
		case "/cam/all.mp4":
			http.ServeContent(w, r, "all.mp4", time.Time{}, bytes.NewReader(source))
		default:
			http.NotFound(w, r)
		}
	}))
	defer fixture.Close()
	v, err := newViewer("cameras.json", "")
	if err != nil {
		t.Fatal(err)
	}
	cam := camera{ID: "fixture", Name: "门口", HLSURL: fixture.URL + "/cam/index.m3u8", RecordEnabled: true}
	root, _ := parseHLSURL(cam.HLSURL)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	manager := &recorder{viewer: v, store: store, ctx: ctx}
	active := &recorderCapture{seen: make(map[uint64]string)}
	_, err = manager.capturePoll(ctx, &recorderJob{camera: cam, source: "automatic"}, root, cfg, active)
	if err != nil {
		t.Fatal(err)
	}
	list := store.List(cam.ID, "", "video")
	if len(list) != 2 {
		t.Fatalf("expected one file on each side of discontinuity: %+v", list)
	}
	for _, item := range list {
		raw, err := os.ReadFile(item.Path)
		if err != nil || !bytes.Equal(raw, append(bytes.Clone(mapBox), fragBox...)) || item.Format != "mp4" || item.Source != "automatic" {
			t.Fatalf("wrong fMP4 file: %+v %x %v", item, raw, err)
		}
	}
}

func TestOptionalRemuxCopiesMediaWithoutBreakingTSPlayback(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("optional FFmpeg is not installed")
	}
	fixture, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i",
		"testsrc2=size=160x96:rate=20", "-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000",
		"-t", "1", "-c:v", "libx264", "-c:a", "aac", "-f", "mpegts", "pipe:1").Output()
	if err != nil {
		t.Skip("optional FFmpeg does not provide the H.264 fixture encoder")
	}
	store, cfg, _ := fixtureRecordingStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	now := time.Now()
	archive := sampleRecording(t, store, cfg, now, string(fixture))
	store.remuxVideo(ctx, ffmpeg, remuxTask{id: archive.ID, cfg: cfg})
	items := store.List("", "", "video")
	if len(items) != 1 || items[0].Format != "mp4" || items[0].ID != archive.ID {
		t.Fatalf("expected the same ID as MP4: %+v", items)
	}
	if out, err := exec.Command(ffmpeg, "-nostdin", "-v", "error", "-xerror", "-i", items[0].Path, "-f", "null", "-").CombinedOutput(); err != nil {
		t.Fatalf("cannot decode remuxed output: %v %s", err, out)
	}
	if _, err := os.Stat(archive.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("native predecessor remained: %v", err)
	}
	watched := sampleRecording(t, store, cfg, now.Add(time.Second), string(fixture))
	_, file, err := store.Open(watched.ID)
	if err != nil {
		t.Fatal(err)
	}
	file.Close()
	store.remuxVideo(ctx, ffmpeg, remuxTask{id: watched.ID, cfg: cfg})
	items = store.List("", "", "video")
	if len(items) != 2 || items[0].ID != watched.ID || items[0].Format != "ts" {
		t.Fatalf("changing the container would invalidate in-flight TS VOD: %+v", items)
	}
}

func TestRecordingIndexRecoversPublicationAndQuarantinedDelete(t *testing.T) {
	store, cfg, home := fixtureRecordingStore(t)
	item := sampleRecording(t, store, cfg, time.Now(), "durable")
	stage := ".recording_" + item.ID + ".ts"
	entry := store.entries[item.ID]
	entry.Pending = stage
	stagePath := filepath.Join(filepath.Dir(item.Path), stage)
	if err := os.Rename(item.Path, stagePath); err != nil {
		t.Fatal(err)
	}
	if err := store.saveEntry(entry); err != nil {
		t.Fatal(err)
	}
	reopened, err := newRecordingStore(home, os.OpenRoot, store.freeBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.index.Close()
	if items := reopened.List("", "", "video"); len(items) != 1 || items[0].ID != item.ID {
		t.Fatalf("pending recording did not recover: %+v", items)
	}
	if content, err := os.ReadFile(item.Path); err != nil || string(content) != "durable" {
		t.Fatalf("recovered content: %q %v", content, err)
	}
	if _, err := os.Stat(stagePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pending link was not removed: %v", err)
	}
	entry = reopened.entries[item.ID]
	entry.Deleting = ".removing_" + newRecordingID()
	quarantine := filepath.Join(filepath.Dir(item.Path), entry.Deleting)
	if err := reopened.saveEntry(entry); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(item.Path, quarantine); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(item.Path, []byte("owner file"), 0600); err != nil {
		t.Fatal(err)
	}
	afterDelete, err := newRecordingStore(home, os.OpenRoot, store.freeBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer afterDelete.index.Close()
	if items := afterDelete.List("", "", "video"); len(items) != 0 {
		t.Fatalf("quarantined deletion stayed indexed: %+v", items)
	}
	if data, err := os.ReadFile(item.Path); err != nil || string(data) != "owner file" {
		t.Fatalf("new owner file changed: %q %v", data, err)
	}
	if _, err := os.Stat(quarantine); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("app quarantine was not deleted: %v", err)
	}
}
