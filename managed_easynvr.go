package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"
)

const easyNVRPrivatePort = 14005

// Assigned by the Linux network adapter. All vendor listeners must stay in its compartment.
var (
	easyNVRNetworkCommand func(dir string, upstreamPort, relayPort int) (*exec.Cmd, error)
	checkEasyNVRNetwork   func() error
	installEasyNVRNetwork func(context.Context, string) error
)

type easyNVRSetupStatus struct {
	Phase    string `json:"phase"`
	Message  string `json:"message"`
	SetupURL string `json:"setupUrl,omitempty"`
	Provider string `json:"provider,omitempty"`
}

type managedEasyNVR struct {
	root     string
	mount    string
	pkg      easyNVRPackage
	mu       sync.Mutex
	adminMu  sync.Mutex
	admin    managedEasyNVRAdmin
	linkMu   sync.Mutex
	status   easyNVRSetupStatus
	lifetime context.Context
	running  chan struct{}
}

var easyNVRUnavailable = easyNVRSetupStatus{Phase: "unavailable", Message: "这台设备暂不支持应用内的小米接入。"}

func (v *viewer) xiaomiSetupStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, v.currentXiaomiSetup())
}

func (v *viewer) xiaomiSetupStart(w http.ResponseWriter, r *http.Request) {
	var request struct{}
	if !readJSON(w, r, &request) {
		return
	}
	status := v.currentXiaomiSetup()
	if status.Provider == "go2rtc" {
		status = v.go2rtc.start()
		status.Provider = "go2rtc"
	} else if v.managed != nil {
		status = v.managed.start()
	}
	writeJSON(w, http.StatusAccepted, status)
}

func (v *viewer) currentXiaomiSetup() easyNVRSetupStatus {
	if v.go2rtc != nil {
		status := v.go2rtc.state()
		if status.Phase != "unavailable" {
			status.Provider = "go2rtc"
			return status
		}
	}
	if v.managed != nil {
		return v.managed.state()
	}
	return easyNVRUnavailable
}

func newManagedEasyNVR(home, mount string) *managedEasyNVR {
	service := &managedEasyNVR{root: filepath.Join(home, "easynvr"), mount: mount + "/xiaomi-provider",
		status: easyNVRSetupStatus{Phase: "available", Message: "在这台 NAS 上准备小米摄像头接入服务。"}}
	pkg, err := officialEasyNVRPackage()
	if err != nil || easyNVRNetworkCommand == nil {
		service.status = easyNVRUnavailable
	} else {
		service.pkg = pkg
	}
	return service
}

func (s *managedEasyNVR) restore(ctx context.Context) {
	s.mu.Lock()
	s.lifetime = ctx
	s.mu.Unlock()
	if info, err := os.Stat(filepath.Join(s.root, "installed")); err == nil && info.Mode().IsRegular() {
		s.start()
	}
}

func (s *managedEasyNVR) start() easyNVRSetupStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lifetime == nil || s.lifetime.Err() != nil || s.running != nil || s.status.Phase == "unavailable" {
		return s.status
	}
	s.status = easyNVRSetupStatus{Phase: "installing", Message: "正在准备 EasyNVR 接入服务。"}
	done := make(chan struct{})
	s.running = done
	go s.run(s.lifetime, done)
	return s.status
}

func (s *managedEasyNVR) state() easyNVRSetupStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

func (s *managedEasyNVR) wait(ctx context.Context) {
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

func (s *managedEasyNVR) update(phase, message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status = easyNVRSetupStatus{Phase: phase, Message: message}
	if phase == "ready" {
		s.status.SetupURL = s.mount + "/"
	}
}

func (s *managedEasyNVR) run(ctx context.Context, done chan struct{}) {
	defer func() {
		s.mu.Lock()
		s.running = nil
		close(done)
		s.mu.Unlock()
	}()
	restarts := []time.Duration{2 * time.Second, 5 * time.Second, 15 * time.Second}
	for attempt := 0; ; attempt++ {
		start := time.Now()
		err := s.startAndWait(ctx)
		if err == nil || ctx.Err() != nil {
			return
		}
		// Preserve user feedback for an initial installation failure. A previously
		// working installation can recover from a transient process exit.
		if time.Since(start) > 5*time.Minute {
			attempt = 0
		}
		if _, statErr := os.Lstat(filepath.Join(s.root, "installed")); statErr != nil || attempt >= len(restarts) {
			s.update("error", err.Error())
			return
		}
		s.update("starting", "接入服务暂时中断，正在自动恢复。")
		wait := time.NewTimer(restarts[attempt])
		select {
		case <-ctx.Done():
			wait.Stop()
			return
		case <-wait.C:
		}
	}
}

func (s *managedEasyNVR) startAndWait(ctx context.Context) error {
	if checkEasyNVRNetwork != nil {
		if err := checkEasyNVRNetwork(); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(s.root, 0700); err != nil {
		return errors.New("无法创建接入服务目录，请检查 NAS 应用的存储。")
	}
	private, err := os.Lstat(s.root)
	if err != nil || !private.IsDir() || private.Mode().Perm() != 0700 {
		return errors.New("接入服务目录权限无效，请联系管理者。")
	}
	destination := filepath.Join(s.root, "vendor-"+easyNVRVersion)
	port, err := s.localPort()
	if err != nil {
		return errors.New("NAS 暂时无法分配接入服务端口，请重试。")
	}
	info, err := os.Lstat(destination)
	switch {
	case errors.Is(err, os.ErrNotExist):
		root, err := os.OpenRoot(s.root)
		if err != nil {
			return errors.New("无法读取 NAS 应用目录，请重试。")
		}
		capacity, err := diskCapacity(root, s.root, "system")
		root.Close()
		if err != nil || !capacity.Writable || capacity.FreeBytes < uint64(s.pkg.bytes+easyNVRUnpackedMax+(64<<20)) {
			return errors.New("接入服务需要约 700 MB 可用系统盘空间，请释放空间后重试。")
		}
		s.update("installing", "正在从官方来源下载安装接入服务。")
		if err := s.pkg.install(ctx, s.root, destination); err != nil {
			return errors.New("安装接入服务失败，请检查 NAS 的网络和系统盘空间后重试。")
		}
	case err != nil || !info.IsDir() || info.Mode().Perm() != 0700:
		return errors.New("接入服务安装目录不可用，请联系管理者。")
	}
	if installEasyNVRNetwork != nil {
		if err := installEasyNVRNetwork(ctx, destination); err != nil {
			return err
		}
	}
	s.update("starting", "正在启动接入服务。")
	if _, err := os.Stat(filepath.Join(destination, "configs", "config.toml")); errors.Is(err, os.ErrNotExist) {
		command, exited, err := launchEasyNVR(destination, port)
		if err != nil {
			return err
		}
		initialErr := readyEasyNVR(ctx, exited, port, "")
		stopEasyNVRProcess(command, exited)
		if initialErr != nil {
			return initialErr
		}
	}
	if err := configureManagedEasyNVR(destination, ""); err != nil {
		return errors.New("接入服务生成的配置无法读取或保存。")
	}
	command, exited, err := launchEasyNVR(destination, port)
	if err != nil {
		return err
	}
	defer stopEasyNVRProcess(command, exited)
	if err := readyEasyNVR(ctx, exited, port, ""); err != nil {
		return err
	}
	if err := s.setupAdmin(ctx, port); err != nil {
		return err
	}
	defer func() {
		s.adminMu.Lock()
		defer s.adminMu.Unlock()
		s.admin = managedEasyNVRAdmin{}
	}()
	if err := writePrivateDocument(filepath.Join(s.root, "installed"), easyNVRVersion, false); err != nil {
		return errors.New("无法保存接入服务状态，请检查 NAS 应用的存储。")
	}
	s.update("ready", "接入服务已就绪。")
	select {
	case <-ctx.Done():
		return nil
	case <-exited:
		return errors.New("接入服务已退出，请重试启动。")
	}
}

func launchEasyNVR(destination string, port int) (*exec.Cmd, <-chan struct{}, error) {
	command, err := easyNVRNetworkCommand(destination, easyNVRPrivatePort, port)
	if err != nil {
		return nil, nil, err
	}
	command.Dir = destination
	command.Stdout, command.Stderr = io.Discard, io.Discard
	if err := command.Start(); err != nil {
		return nil, nil, errors.New("无法启动接入服务，请确认 NAS 支持隔离运行。")
	}
	exited := make(chan struct{})
	go func() {
		_ = command.Wait()
		close(exited)
	}()
	return command, exited, nil
}

func (s *managedEasyNVR) localPort() (int, error) {
	path := filepath.Join(s.root, "port.json")
	var port int
	if _, err := os.Lstat(path); err == nil {
		source, err := readPrivateDocument(path)
		if err != nil || decodeDocument(source, &port) != nil || port < 1024 || port > 65535 {
			return 0, errors.New("invalid EasyNVR port")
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
		if err := writePrivateDocument(path, port, true); err != nil {
			return 0, err
		}
	}
	return port, nil
}

func readyEasyNVR(parent context.Context, exited <-chan struct{}, port int, prefix string) error {
	ctx, cancel := context.WithTimeout(parent, 45*time.Second)
	defer cancel()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	client := &http.Client{Timeout: 800 * time.Millisecond, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	for {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, easyNVROrigin(port)+prefix+"/cloud/", nil)
		if err != nil {
			return err
		}
		if response, err := client.Do(request); err == nil {
			body, readErr := io.ReadAll(io.LimitReader(response.Body, 1<<16))
			response.Body.Close()
			if response.StatusCode == http.StatusOK && readErr == nil && bytes.Contains(body, []byte("umi.")) {
				return nil
			}
		}
		select {
		case <-ticker.C:
		case <-exited:
			return errors.New("接入服务启动失败，请检查 NAS 是否允许隔离运行。")
		case <-ctx.Done():
			return errors.New("接入服务启动超时，请重试。")
		}
	}
}

func easyNVROrigin(port int) string {
	return "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
}

func stopEasyNVRProcess(command *exec.Cmd, exited <-chan struct{}) {
	select {
	case <-exited:
		return
	default:
	}
	_ = command.Process.Signal(syscall.SIGTERM)
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	select {
	case <-exited:
	case <-timer.C:
		_ = command.Process.Kill()
		<-exited
	}
}
