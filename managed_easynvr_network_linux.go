//go:build linux

package main

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

var (
	errEasyNVRTun      = errors.New("当前环境没有可用的 /dev/net/tun，无法隔离 EasyNVR 的网络")
	errEasyNVRUserNS   = errors.New("当前 Linux 环境禁用了非特权用户网络命名空间")
	errEasyNVRPasta    = errors.New("找不到用于隔离 EasyNVR 的 pasta 网络组件")
	errEasyNVRArchive  = errors.New("当前环境缺少 dpkg-deb，不能解包 EasyNVR 网络组件")
	errEasyNVRResolver = errors.New("当前容器只有回环 DNS，隔离后的 EasyNVR 无法据此连接小米服务")
)

func init() {
	easyNVRNetworkCommand = newEasyNVRNetwork
	installEasyNVRNetwork = installManagedPasta
	checkEasyNVRNetwork = checkManagedPasta
}

// newEasyNVRNetwork forwards a single TCP listener on the relay loopback.
// EasyNVR and all subprocess listeners live inside pasta's new namespace.
func newEasyNVRNetwork(dir string, upstreamPort, relayPort int) (*exec.Cmd, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if upstreamPort < 1024 || upstreamPort > 65535 || relayPort < 1024 || relayPort > 65535 {
		return nil, errors.New("EasyNVR 端口不在可用范围")
	}
	if err := easyNVRTun(); err != nil {
		return nil, err
	}
	pasta, err := findEasyNVRPasta(dir)
	if err != nil {
		return nil, err
	}
	resolver, err := configuredEasyNVRResolver()
	if err != nil {
		return nil, err
	}
	upstream := filepath.Join(dir, "easynvr")
	command, err := watchEasyNVRProcess(pasta, easyNVRNetworkArgs(resolver, upstreamPort, relayPort, upstream)...)
	if err != nil {
		return nil, err
	}
	command.Dir = dir
	command.Env = easyNVRNetworkEnvironment(os.Environ(), dir, upstreamPort)
	return command, nil
}

func easyNVRNetworkEnvironment(parent []string, directory string, port int) []string {
	env := []string{"HOME=" + directory, "SERVER_HTTP_PORT=" + strconv.Itoa(port)}
	for _, variable := range parent {
		name, _, _ := strings.Cut(variable, "=")
		if name == "PATH" || name == "LANG" || name == "TZ" || strings.HasPrefix(name, "LC_") {
			env = append(env, variable)
		}
	}
	return env
}

func findEasyNVRPasta(dir string) (string, error) {
	managed := filepath.Join(dir, "pasta")
	info, err := os.Lstat(managed)
	switch {
	case err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0:
		return managed, nil
	case err == nil:
		return "", errEasyNVRPasta
	case !errors.Is(err, os.ErrNotExist):
		return "", errEasyNVRPasta
	}
	resolved, err := exec.LookPath("pasta")
	if err != nil {
		return "", errEasyNVRPasta
	}
	return resolved, nil
}

func easyNVRResolver(content []byte) (netip.Addr, error) {
	// pasta forwards to the first resolver from the outer namespace. Use
	// that same address in its namespace so libc and Go DNS both work.
	for _, line := range strings.Split(string(content), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "nameserver" {
			continue
		}
		ip, err := netip.ParseAddr(fields[1])
		if err != nil {
			continue
		}
		ip = ip.Unmap()
		if !ip.Is4() {
			continue
		}
		if ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() {
			return netip.Addr{}, errEasyNVRResolver
		}
		return ip, nil
	}
	return netip.Addr{}, errEasyNVRResolver
}

func easyNVRNetworkArgs(resolver netip.Addr, upstreamPort, relayPort int, executable string) []string {
	return []string{
		"-f", "--config-net", "--no-map-gw", "--dns-forward", resolver.String(),
		"-t", fmt.Sprintf("127.0.0.1/%d:%d", relayPort, upstreamPort),
		"-u", "none", "-T", "none", "-U", "none",
		"--", executable,
	}
}

type easyNVRPastaRelease struct {
	packageSHA string
	binarySHA  string
}

const easyNVRPastaVersion = "0.0~git20230309.7c7625d-1"

var easyNVRPastaReleases = map[string]easyNVRPastaRelease{
	"arm64": {
		"f1302a24d91425dfabef2b6778fd33f5848e36ae6e0efe146dd47da5d80b6bc9",
		"3d4bf41c6b64af9111fd788989f24ac8f23990882c8078e995149a9f2bc3cb17",
	},
	"amd64": {
		"86cbbf887b293caa4602babeae6b2a903b3303ff61ca9b8c383f684d2d8b5e6c",
		"78362c76fb38b1708d3d0c8f850b8d51159909365764ae89002ef4a0c1f3a73d",
	},
}

func checkManagedPasta() error {
	if err := easyNVRTun(); err != nil {
		return err
	}
	if _, err := configuredEasyNVRResolver(); err != nil {
		return err
	}
	if _, ok := easyNVRPastaReleases[runtime.GOARCH]; !ok {
		return errors.New("当前处理器架构没有可用的 EasyNVR 网络组件")
	}
	if _, err := exec.LookPath("pasta"); err != nil {
		if _, err := exec.LookPath("dpkg-deb"); err != nil {
			return errEasyNVRArchive
		}
	}
	// An explicit test catches container seccomp restrictions on user/net
	// namespaces before downloading the much larger native archive.
	if binary, err := exec.LookPath("unshare"); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := exec.CommandContext(ctx, binary, "--user", "--map-root-user", "--net", "true").Run(); err != nil {
			return errEasyNVRUserNS
		}
	}
	return nil
}

func easyNVRTun() error {
	tun, err := os.Stat("/dev/net/tun")
	if err != nil || tun.Mode()&os.ModeCharDevice == 0 {
		return errEasyNVRTun
	}
	device, err := os.OpenFile("/dev/net/tun", os.O_RDWR, 0)
	if err != nil {
		return errEasyNVRTun
	}
	device.Close()
	if value, err := os.ReadFile("/proc/sys/kernel/unprivileged_userns_clone"); err == nil &&
		os.Geteuid() != 0 && strings.TrimSpace(string(value)) == "0" {
		return errEasyNVRUserNS
	}
	return nil
}

func configuredEasyNVRResolver() (netip.Addr, error) {
	config, err := os.ReadFile("/etc/resolv.conf")
	if err != nil {
		return netip.Addr{}, errEasyNVRResolver
	}
	return easyNVRResolver(config)
}

func installManagedPasta(ctx context.Context, dir string) error {
	release, ok := easyNVRPastaReleases[runtime.GOARCH]
	if !ok {
		return errors.New("当前处理器架构没有可用的 EasyNVR 网络组件")
	}
	destination := filepath.Join(dir, "pasta")
	info, err := os.Lstat(destination)
	switch {
	case err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0:
		if info.Size() > 512<<10 {
			return errors.New("已安装的 EasyNVR 网络组件大小无效")
		}
		data, err := os.ReadFile(destination)
		if err != nil || !easyNVRPastaHash(data, release.binarySHA) {
			return errors.New("已安装的 EasyNVR 网络组件校验失败")
		}
		return nil
	case err == nil || !errors.Is(err, os.ErrNotExist):
		return errEasyNVRPasta
	}
	if _, err := exec.LookPath("pasta"); err == nil {
		return nil
	}
	extractor, err := exec.LookPath("dpkg-deb")
	if err != nil {
		return errEasyNVRArchive
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	const pool = "https://deb.debian.org/debian/pool/main/p/passt/passt_"
	address := pool + easyNVRPastaVersion + "_" + runtime.GOARCH + ".deb"
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return errors.New("无法构建 EasyNVR 网络组件下载请求")
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	response, err := client.Do(request)
	if err != nil {
		return errors.New("无法从 Debian 下载 EasyNVR 网络组件")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return errors.New("Debian 未返回 EasyNVR 网络组件")
	}
	packageBytes, err := io.ReadAll(io.LimitReader(response.Body, (512<<10)+1))
	if err != nil || len(packageBytes) > 512<<10 || !easyNVRPastaHash(packageBytes, release.packageSHA) {
		return errors.New("EasyNVR 网络组件下载校验失败")
	}

	pkg, err := os.CreateTemp(dir, ".pasta-*.deb")
	if err != nil {
		return err
	}
	defer os.Remove(pkg.Name())
	_, writeErr := pkg.Write(packageBytes)
	closeErr := pkg.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return err
	}
	// The exact pinned package has already been verified. Extract its one
	// regular executable without installing a system package or scripts.
	command := exec.CommandContext(ctx, extractor, "--fsys-tarfile", pkg.Name())
	raw, err := command.Output()
	if err != nil || len(raw) > 1<<20 {
		return errors.New("无法解包 EasyNVR 网络组件")
	}
	binary, err := readEasyNVRPasta(raw)
	if err != nil || !easyNVRPastaHash(binary, release.binarySHA) {
		return errors.New("EasyNVR 网络可执行文件校验失败")
	}
	staging, err := os.CreateTemp(dir, ".pasta-executable-*")
	if err != nil {
		return err
	}
	defer os.Remove(staging.Name())
	_, writeErr = staging.Write(binary)
	modeErr := staging.Chmod(0700)
	syncErr := staging.Sync()
	closeErr = staging.Close()
	if err := errors.Join(writeErr, modeErr, syncErr, closeErr); err != nil {
		return err
	}
	return os.Rename(staging.Name(), destination)
}

func readEasyNVRPasta(raw []byte) ([]byte, error) {
	reader := tar.NewReader(bytes.NewReader(raw))
	for {
		entry, err := reader.Next()
		if err != nil {
			return nil, err
		}
		if entry.Name != "./usr/bin/passt" && entry.Name != "usr/bin/passt" {
			continue
		}
		if entry.Typeflag != tar.TypeReg || entry.Size <= 0 || entry.Size > 512<<10 {
			return nil, errEasyNVRPasta
		}
		return io.ReadAll(reader)
	}
}

func easyNVRPastaHash(data []byte, expected string) bool {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]) == expected
}
