package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const go2RTCLocalUser = "camera-viewer"

// Assigned only by the Linux watchdog launcher.
var managedGo2RTCCommand func(string, ...string) (*exec.Cmd, error)

type managedGo2RTC struct {
	root     string
	setupURL string
	pkg      go2RTCPackage

	mu       sync.Mutex
	status   easyNVRSetupStatus
	lifetime context.Context
	running  chan struct{}
	active   go2RTCEndpoint
}

type go2RTCEndpoint struct {
	authority string
	password  string
}

func newManagedGo2RTC(home, mount string) *managedGo2RTC {
	service := &managedGo2RTC{
		root:     filepath.Join(home, "go2rtc"),
		setupURL: mount + "/xiaomi-provider/",
		status:   easyNVRSetupStatus{Phase: "available", Message: "在这台 NAS 上准备小米摄像头接入服务。"},
	}
	if pkg, ok := officialGo2RTCPackage(); ok && managedGo2RTCCommand != nil {
		service.pkg = pkg
	} else {
		service.status = easyNVRSetupStatus{Phase: "unavailable", Message: "这台设备暂不支持应用内的小米接入。"}
	}
	return service
}

func (s *managedGo2RTC) restore(ctx context.Context) {
	s.mu.Lock()
	s.lifetime = ctx
	s.mu.Unlock()
	info, err := os.Lstat(filepath.Join(s.root, "enabled.json"))
	if err == nil && ownedGo2RTCFile(info, 0600) {
		s.start()
	}
}

func (s *managedGo2RTC) start() easyNVRSetupStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.status.Phase == "unavailable" || s.running != nil || s.lifetime == nil || s.lifetime.Err() != nil {
		return s.status
	}
	s.status = easyNVRSetupStatus{Phase: "installing", Message: "正在准备小米摄像头接入服务。"}
	done := make(chan struct{})
	s.running = done
	go s.run(s.lifetime, done)
	return s.status
}

func (s *managedGo2RTC) state() easyNVRSetupStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

func (s *managedGo2RTC) wait(ctx context.Context) {
	s.mu.Lock()
	done := s.running
	s.mu.Unlock()
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (s *managedGo2RTC) baseURL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active.authority == "" {
		return ""
	}
	return "http://" + s.active.authority
}

func (s *managedGo2RTC) authorize(request *http.Request) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active.authorize(request)
}

func (endpoint go2RTCEndpoint) authorize(request *http.Request) bool {
	if endpoint.authority == "" || endpoint.password == "" || request == nil ||
		request.URL == nil || request.URL.Scheme != "http" ||
		request.URL.User != nil || request.URL.Opaque != "" ||
		request.URL.Host != endpoint.authority ||
		(request.Host != "" && request.Host != endpoint.authority) {
		return false
	}
	if request.Header == nil {
		request.Header = make(http.Header)
	}
	request.SetBasicAuth(go2RTCLocalUser, endpoint.password)
	return true
}

func (s *managedGo2RTC) update(phase, message string, endpoint go2RTCEndpoint) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status = easyNVRSetupStatus{Phase: phase, Message: message}
	s.active = endpoint
	if phase == "ready" {
		s.status.SetupURL = s.setupURL
	}
}

func (s *managedGo2RTC) run(ctx context.Context, done chan struct{}) {
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.active = go2RTCEndpoint{}
		s.running = nil
		close(done)
	}()
	binary, err := s.prepare(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.update("error", err.Error(), go2RTCEndpoint{})
		}
		return
	}

	delays := [...]time.Duration{time.Second, 3 * time.Second, 8 * time.Second}
	retries := 0
	for {
		startedAt := time.Now()
		hadStarted, err := s.runService(ctx, binary)
		if ctx.Err() != nil {
			return
		}
		if hadStarted && time.Since(startedAt) >= time.Minute {
			retries = 0
		}
		if retries == len(delays) || (!hadStarted && retries == 0) {
			s.update("error", err.Error(), go2RTCEndpoint{})
			return
		}
		s.update("starting", "接入服务正在重新启动。", go2RTCEndpoint{})
		timer := time.NewTimer(delays[retries])
		retries++
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (s *managedGo2RTC) prepare(ctx context.Context) (string, error) {
	if err := os.MkdirAll(s.root, 0700); err != nil {
		return "", errors.New("无法创建接入服务目录，请检查 NAS 应用的存储。")
	}
	info, err := os.Lstat(s.root)
	if err != nil || info.Mode() != os.ModeDir|0700 {
		return "", errors.New("接入服务目录权限无效。")
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || stat.Uid != uint32(os.Geteuid()) {
		return "", errors.New("接入服务目录不属于当前应用。")
	}
	if err := writePrivateDocument(filepath.Join(s.root, "enabled.json"), true, true); err != nil {
		return "", errors.New("无法保存接入服务设置。")
	}
	binary := filepath.Join(s.root, "go2rtc-"+go2RTCVersion)
	installed, err := s.pkg.installed(binary)
	if err != nil {
		return "", errors.New("无法验证接入服务程序。")
	}
	// Linux reports the actual running release through /proc/self/exe, so
	// this follows the selected Relay release even when launched via current.
	executable, err := os.Executable()
	if err != nil {
		return "", errors.New("无法定位当前应用的安装包。")
	}
	bundled, err := s.pkg.useBundle(ctx, executable, binary, installed)
	if err != nil {
		return "", errors.New("应用安装包中的 go2rtc 程序校验失败，请重新安装或更新本应用。")
	}
	if !installed && !bundled {
		s.update("installing", "正在下载和校验 go2rtc 官方安装包。", go2RTCEndpoint{})
		if err := s.pkg.install(ctx, binary); err != nil {
			return "", errors.New("下载安装接入服务失败，请检查 NAS 的网络和系统盘空间后重试。")
		}
	}
	return binary, nil
}

func (s *managedGo2RTC) runService(ctx context.Context, binary string) (bool, error) {
	s.update("starting", "正在启动小米摄像头接入服务。", go2RTCEndpoint{})
	endpoint, err := s.configure()
	if err != nil {
		return false, err
	}
	command, err := managedGo2RTCCommand(binary, "-config", "state.yaml", "-config", "runtime.json")
	if err != nil {
		return false, errors.New("无法准备接入服务进程。")
	}
	command.Dir = s.root
	command.Env = []string{"HOME=" + s.root}
	command.Stdout, command.Stderr = io.Discard, io.Discard
	if err := command.Start(); err != nil {
		return false, errors.New("无法启动接入服务。")
	}
	exited := make(chan struct{})
	go func() {
		_ = command.Wait()
		close(exited)
	}()
	defer stopEasyNVRProcess(command, exited)
	if err := readyGo2RTC(ctx, exited, endpoint); err != nil {
		return false, err
	}
	s.update("ready", "接入服务已就绪。", endpoint)
	select {
	case <-ctx.Done():
		return true, nil
	case <-exited:
		return true, errors.New("接入服务多次退出，请重试启动。")
	}
}

func (s *managedGo2RTC) configure() (go2RTCEndpoint, error) {
	state := filepath.Join(s.root, "state.yaml")
	if err := writePrivateBytes(state, nil, true); err != nil {
		return go2RTCEndpoint{}, errors.New("无法创建接入服务账号和通道配置。")
	}
	if info, err := os.Lstat(state); err != nil || !ownedGo2RTCFile(info, 0600) {
		return go2RTCEndpoint{}, errors.New("接入服务账号和通道配置权限无效。")
	}
	port, err := s.localPort()
	if err != nil {
		return go2RTCEndpoint{}, errors.New("NAS 暂时无法分配接入服务端口，请重试。")
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return go2RTCEndpoint{}, errors.New("无法生成接入服务通信凭据。")
	}
	endpoint := go2RTCEndpoint{
		authority: net.JoinHostPort("127.0.0.1", strconv.Itoa(port)),
		password:  base64.RawURLEncoding.EncodeToString(secret[:]),
	}
	config := map[string]any{
		"app": map[string]any{"modules": []string{"api", "hls", "xiaomi"}},
		"api": map[string]any{
			"listen": endpoint.authority, "username": go2RTCLocalUser, "password": endpoint.password, "local_auth": true,
			"tls_listen": "", "unix_listen": "", "base_path": "", "origin": "", "static_dir": "",
			"allow_paths": []string{"/api", "/api/xiaomi", "/api/streams", "/api/stream.m3u8", "/api/hls/playlist.m3u8",
				"/api/hls/init.mp4", "/api/hls/segment.m4s", "/api/hls/segment.ts"},
		},
		"log": map[string]string{"level": "disabled"},
	}
	if err := writePrivateDocument(filepath.Join(s.root, "runtime.json"), config, false); err != nil {
		return go2RTCEndpoint{}, errors.New("无法保存接入服务启动配置。")
	}
	return endpoint, nil
}

func (s *managedGo2RTC) localPort() (int, error) {
	settings := filepath.Join(s.root, "port.json")
	var port int
	if _, err := os.Lstat(settings); err == nil {
		data, err := readPrivateDocument(settings)
		if err != nil || decodeDocument(data, &port) != nil || port < 1024 || port > 65535 {
			return 0, errors.New("invalid go2rtc port")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return 0, err
	}
	defer listener.Close()
	if port == 0 {
		port = listener.Addr().(*net.TCPAddr).Port
		if err := writePrivateDocument(settings, port, true); err != nil {
			return 0, err
		}
	}
	return port, nil
}

func readyGo2RTC(parent context.Context, exited <-chan struct{}, endpoint go2RTCEndpoint) error {
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	client := &http.Client{
		Timeout:       800 * time.Millisecond,
		Transport:     &http.Transport{},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	defer client.CloseIdleConnections()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+endpoint.authority+"/api", nil)
		if err != nil {
			return errors.New("无法检查接入服务状态。")
		}
		endpoint.authorize(request)
		if reply, err := client.Do(request); err == nil {
			var info struct {
				Version string `json:"version"`
			}
			parseErr := json.NewDecoder(io.LimitReader(reply.Body, 8192)).Decode(&info)
			reply.Body.Close()
			if reply.StatusCode == http.StatusOK && parseErr == nil &&
				(info.Version == go2RTCVersion || strings.HasPrefix(info.Version, go2RTCVersion+"+dev.")) {
				return nil
			}
		}
		select {
		case <-exited:
			return errors.New("接入服务启动失败，请重试。")
		case <-ctx.Done():
			return errors.New("接入服务启动超时，请重试。")
		case <-ticker.C:
		}
	}
}
