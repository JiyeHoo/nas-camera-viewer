package main

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

type cameraObservation struct {
	online bool
	at     time.Time
	source string
}

type application struct {
	config   *configStore
	storage  *storageManager
	files    *recordingStore
	recorder *recorder
	policy   atomic.Pointer[settings]
	mutation sync.Mutex
	status   sync.Map
}

func (v *viewer) configure(home, recordingsDir, allowedRoots string) error {
	if err := os.MkdirAll(home, 0700); err != nil {
		return err
	}
	storage, err := newStorageManager(home, recordingsDir, allowedRoots)
	if err != nil {
		return err
	}
	config, err := newConfigStore(v.configPath, home, defaultSettings(storage.DefaultDir()))
	if err != nil {
		return err
	}
	current, err := config.Settings()
	if err != nil {
		return err
	}
	files, err := newRecordingStore(home, storage.Open, func(path string) (uint64, error) {
		volume, err := storage.Capacity(path)
		return volume.FreeBytes, err
	})
	if err != nil {
		return err
	}
	app := &application{config: config, storage: storage, files: files}
	app.policy.Store(&current)
	app.recorder = newRecorder(v, files, app.settings)
	v.app = app
	return nil
}

func (a *application) settings() settings {
	return *a.policy.Load()
}

func (a *application) syncCameras() {
	a.mutation.Lock()
	defer a.mutation.Unlock()
	cameras, err := a.config.Cameras()
	if err == nil {
		a.recorder.Sync(cameras)
	}
}

func (a *application) follow(ctx context.Context) {
	configTicker := time.NewTicker(4 * time.Second)
	defer configTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-configTicker.C:
			a.syncCameras()
		}
	}
}

func (v *viewer) observeCamera(id, source string, online bool) {
	if v.app != nil {
		v.app.status.Store(id, cameraObservation{online: online, at: time.Now(), source: source})
	}
}

func (v *viewer) cameras() ([]camera, error) {
	if v.app != nil {
		return v.app.config.Cameras()
	}
	return readCameras(v.configPath)
}
