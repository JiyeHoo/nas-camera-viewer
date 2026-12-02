package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"unicode/utf8"
)

const configLimit = 64 << 10

var cameraID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

type camera struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	HLSURL        string `json:"hlsUrl"`
	RecordEnabled bool   `json:"recordEnabled"`
	SortOrder     int    `json:"sortOrder"`
}

type settings struct {
	RecordingsDir  string `json:"recordingsDir"`
	SliceMinutes   int    `json:"sliceMinutes"`
	RetentionDays  int    `json:"retentionDays"`
	MaxTotalGB     int    `json:"maxTotalGB"`
	MinFreeGB      int    `json:"minFreeGB"`
	PreferMP4Remux bool   `json:"preferMP4Remux"`
}

type configStore struct {
	mu           sync.Mutex
	camerasPath  string
	settingsPath string
	defaults     settings
}

func defaultSettings(recordingsDir string) settings {
	return settings{
		RecordingsDir: recordingsDir, SliceMinutes: 10, RetentionDays: 14,
		MaxTotalGB: 300, MinFreeGB: 20, PreferMP4Remux: true,
	}
}

func newConfigStore(configPath, home string, defaults settings) (*configStore, error) {
	store := &configStore{camerasPath: configPath, settingsPath: filepath.Join(home, "settings.json"), defaults: defaults}
	if err := ensureConfig(store.camerasPath); err != nil {
		return nil, err
	}
	if err := writePrivateDocument(store.settingsPath, store.defaults, true); err != nil {
		return nil, err
	}
	return store, nil
}

func ensureConfig(path string) error {
	return writePrivateDocument(path, []camera{}, true)
}

func readCameras(path string) ([]camera, error) {
	raw, err := readPrivateDocument(path)
	if err != nil {
		return nil, err
	}
	cameras := []camera{}
	if err := decodeDocument(raw, &cameras); err != nil || cameras == nil {
		return nil, errors.New("配置需要是包含 id、name 和 hlsUrl 的 JSON 数组")
	}
	if err := validateCameras(cameras); err != nil {
		return nil, err
	}
	return cameras, nil
}

func validateCameras(cameras []camera) error {
	if len(cameras) > 24 {
		return errors.New("最多配置 24 路摄像头")
	}
	ids := make(map[string]bool, len(cameras))
	for index, camera := range cameras {
		_, err := parseHLSURL(camera.HLSURL)
		if err != nil || !cameraID.MatchString(camera.ID) || ids[camera.ID] ||
			strings.TrimSpace(camera.Name) == "" || utf8.RuneCountInString(camera.Name) > 80 {
			return fmt.Errorf("第 %d 路配置无效，请检查唯一 id、名称和局域网 HLS 地址", index+1)
		}
		ids[camera.ID] = true
	}
	return nil
}

func (s *configStore) Cameras() ([]camera, error) {
	return readCameras(s.camerasPath)
}

func (s *configStore) UpdateCameras(update func([]camera) ([]camera, error)) ([]camera, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cameras, err := s.Cameras()
	if err != nil {
		return nil, err
	}
	cameras, err = update(cameras)
	if err != nil {
		return nil, err
	}
	if err := validateCameras(cameras); err != nil {
		return nil, err
	}
	if cameras == nil {
		cameras = []camera{}
	}
	if err := writePrivateDocument(s.camerasPath, cameras, false); err != nil {
		return nil, err
	}
	return cameras, nil
}

func (s *configStore) Settings() (settings, error) {
	raw, err := readPrivateDocument(s.settingsPath)
	if err != nil {
		return settings{}, err
	}
	value := s.defaults
	if len(bytes.TrimSpace(raw)) == 0 || bytes.TrimSpace(raw)[0] != '{' || decodeDocument(raw, &value) != nil {
		return settings{}, errors.New("录像设置文件格式无效")
	}
	if err := validateSettings(value); err != nil {
		return settings{}, err
	}
	return value, nil
}

func (s *configStore) SaveSettings(value settings) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveSettings(value)
}

func (s *configStore) UpdateSettings(update func(settings) (settings, error)) (settings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	value, err := s.Settings()
	if err != nil {
		return settings{}, err
	}
	value, err = update(value)
	if err != nil {
		return settings{}, err
	}
	if err := s.saveSettings(value); err != nil {
		return settings{}, err
	}
	return value, nil
}

func (s *configStore) saveSettings(value settings) error {
	if err := validateSettings(value); err != nil {
		return err
	}
	return writePrivateDocument(s.settingsPath, value, false)
}

func validateSettings(value settings) error {
	if value.RecordingsDir != "" {
		if _, err := cleanStoragePath(value.RecordingsDir); err != nil {
			return err
		}
	}
	switch value.SliceMinutes {
	case 5, 10, 30:
	default:
		return errors.New("录像切片时长请选择 5、10 或 30 分钟")
	}
	switch value.RetentionDays {
	case 0, 7, 14, 30:
	default:
		return errors.New("录像保留时间请选择 7、14、30 天或不限")
	}
	if value.MaxTotalGB < 1 || value.MaxTotalGB > 1_000_000 || value.MinFreeGB < 0 || value.MinFreeGB > 1_000_000 {
		return errors.New("录像空间上限或磁盘预留空间无效")
	}
	return nil
}

func decodeDocument(raw []byte, result any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(result); err != nil {
		return err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return errors.New("unexpected data after JSON document")
	}
	return nil
}

func readPrivateDocument(path string) ([]byte, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errors.New("配置文件无法读取")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("配置文件无法读取")
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || stat.Nlink != 1 {
		return nil, errors.New("配置文件需要是独立文件")
	}
	if info.Mode().Perm() != 0600 {
		if err := file.Chmod(0600); err != nil {
			return nil, errors.New("配置文件权限需设为 0600")
		}
	}
	raw, err := io.ReadAll(io.LimitReader(file, configLimit+1))
	if err != nil || len(raw) > configLimit {
		return nil, errors.New("配置文件读取失败或超过 64 KB")
	}
	return raw, nil
}

func writePrivateDocument(path string, value any, createOnly bool) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return writePrivateBytes(path, append(data, '\n'), createOnly)
}

func writePrivateBytes(path string, data []byte, createOnly bool) error {
	if info, err := os.Lstat(path); err == nil {
		if createOnly {
			return nil
		}
		if !info.Mode().IsRegular() {
			return errors.New("配置文件需要是独立文件")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(data) > configLimit {
		return errors.New("配置文件超过 64 KB")
	}
	directory, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer directory.Close()
	file, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if err := file.Chmod(0600); err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if createOnly {
		if err := os.Link(file.Name(), path); err != nil {
			if errors.Is(err, os.ErrExist) {
				return nil
			}
			return err
		}
		if err := os.Remove(file.Name()); err != nil {
			return err
		}
	} else if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	return directory.Sync()
}
