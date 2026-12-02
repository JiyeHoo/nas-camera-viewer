package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
)

const (
	go2RTCVersion     = "1.10.0"
	go2RTCReleaseBase = "https://github.com/AlexxIT/go2rtc/releases/download/v" + go2RTCVersion + "/"
)

type go2RTCPackage struct {
	name   string
	size   int64
	sha256 string
}

func officialGo2RTCPackage() (go2RTCPackage, bool) {
	if runtime.GOOS != "linux" {
		return go2RTCPackage{}, false
	}
	switch runtime.GOARCH {
	case "arm64":
		return go2RTCPackage{"go2rtc_linux_arm64", 5051960, "60cf1bd3fa7fe6fbcbcba94fc61fc628a7576b14e4b485609b68160c86900b58"}, true
	case "amd64":
		return go2RTCPackage{"go2rtc_linux_amd64", 6216540, "4446615151954aa0dd107f69f93cbc643058d891c685c02ac93c385c67c5b922"}, true
	default:
		return go2RTCPackage{}, false
	}
}

func go2RTCCheckRedirect(request *http.Request, chain []*http.Request) error {
	if len(chain) != 1 || request.URL.Scheme != "https" || request.URL.User != nil ||
		request.URL.Port() != "" || request.URL.Fragment != "" {
		return http.ErrUseLastResponse
	}
	switch request.URL.Host {
	case "release-assets.githubusercontent.com", "objects.githubusercontent.com":
		return nil
	default:
		return http.ErrUseLastResponse
	}
}

func (p go2RTCPackage) install(ctx context.Context, destination string) error {
	client := &http.Client{Timeout: 2 * time.Minute, CheckRedirect: go2RTCCheckRedirect}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, go2RTCReleaseBase+p.name, nil)
	if err != nil {
		return err
	}
	request.Header.Set("Accept-Encoding", "identity")
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || (response.ContentLength >= 0 && response.ContentLength != p.size) {
		return errors.New("go2rtc 官方安装包未返回完整文件")
	}
	return p.installBinary(ctx, response.Body, destination)
}

// useBundle returns false only when the expected sibling is absent. A present
// asset must verify even when the private installed copy is already valid.
func (p go2RTCPackage) useBundle(ctx context.Context, executable, destination string, installed bool) (bool, error) {
	source := filepath.Join(filepath.Dir(executable), p.name)
	info, err := os.Lstat(source)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	if !p.bundleFile(info) {
		return true, errors.New("应用安装包中的 go2rtc 程序文件无效")
	}
	file, err := os.OpenFile(source, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return true, err
	}
	defer file.Close()
	current, err := file.Stat()
	if err != nil {
		return true, err
	}
	if !os.SameFile(info, current) || !p.bundleFile(current) {
		return true, errors.New("应用安装包中的 go2rtc 程序文件无效")
	}
	if !installed {
		return true, p.installBinary(ctx, file, destination)
	}
	match, err := p.checkBinary(file, io.Discard)
	if err != nil {
		return true, err
	}
	if !match {
		return true, errors.New("应用安装包中的 go2rtc 程序校验失败")
	}
	return true, ctx.Err()
}

func (p go2RTCPackage) bundleFile(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Nlink == 1 && info.Mode().IsRegular() && info.Size() == p.size
}

func (p go2RTCPackage) installBinary(ctx context.Context, source io.Reader, destination string) error {
	directory := filepath.Dir(destination)
	staging, err := os.CreateTemp(directory, ".go2rtc-install-")
	if err != nil {
		return err
	}
	defer os.Remove(staging.Name())
	defer staging.Close()
	match, err := p.checkBinary(source, staging)
	if err != nil {
		return err
	}
	if !match {
		return errors.New("go2rtc 官方安装包校验失败")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := staging.Chmod(0700); err != nil {
		return err
	}
	if err := staging.Sync(); err != nil {
		return err
	}
	if err := staging.Close(); err != nil {
		return err
	}
	if err := os.Rename(staging.Name(), destination); err != nil {
		return err
	}
	dir, err := os.Open(directory)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func (p go2RTCPackage) installed(destination string) (bool, error) {
	file, err := os.OpenFile(destination, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer file.Close()
	stat, err := file.Stat()
	if err != nil {
		return false, err
	}
	if !ownedGo2RTCFile(stat, 0700) {
		return false, errors.New("go2rtc 安装文件不是私有的独立程序文件")
	}
	return p.checkBinary(file, io.Discard)
}

func (p go2RTCPackage) checkBinary(source io.Reader, destination io.Writer) (bool, error) {
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(destination, hash), io.LimitReader(source, p.size+1))
	if err != nil {
		return false, err
	}
	return size == p.size && hex.EncodeToString(hash.Sum(nil)) == p.sha256, nil
}

func ownedGo2RTCFile(info os.FileInfo, mode os.FileMode) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid()) && stat.Nlink == 1 && info.Mode() == mode
}
