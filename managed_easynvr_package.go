package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	easyNVRVersion     = "7.7.423"
	easyNVRArchiveRoot = "easynvr-linux-v" + easyNVRVersion
	easyNVRPackageBase = "https://easy-1256405210.cos.ap-nanjing.myqcloud.com/easynvr/v" + easyNVRVersion + "/"
	easyNVRUnpackedMax = 480 * 1024 * 1024
)

type easyNVRPackage struct {
	name   string
	bytes  int64
	sha256 string
}

func officialEasyNVRPackage() (easyNVRPackage, error) {
	const suffix = "-v" + easyNVRVersion + "-cd37b7c3-261110.tar.gz"
	if runtime.GOOS == "linux" {
		switch runtime.GOARCH {
		case "arm64":
			return easyNVRPackage{"easynvr-linux-arm64" + suffix, 134903495, "8cbf19518b0259595f1a9eb93a17809fea2a9dba0ed7ea89c4f7b3585150e96e"}, nil
		case "amd64":
			return easyNVRPackage{"easynvr-linux-amd64" + suffix, 146164607, "b76fb2719ca2fd9d576d0af3145a75d289a7c7ecaaf81582d05dff60020b324c"}, nil
		}
	}
	return easyNVRPackage{}, errors.New("此设备不支持内置 EasyNVR 服务")
}

// Fetch the exact vendor build into private staging and verify it before unpacking.
func (p easyNVRPackage) install(ctx context.Context, parent, destination string) error {
	client := &http.Client{
		Timeout: 15 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, easyNVRPackageBase+p.name, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept-Encoding", "identity")
	response, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("无法下载 EasyNVR 官方安装包：%w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || (response.ContentLength != -1 && response.ContentLength != p.bytes) {
		return errors.New("EasyNVR 官方安装包未返回完整文件")
	}
	stage, err := os.MkdirTemp(parent, ".easynvr-install-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	archive, err := os.OpenFile(filepath.Join(stage, "download.tar.gz"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer archive.Close()
	hash := sha256.New()
	written, err := io.Copy(io.MultiWriter(archive, hash), io.LimitReader(response.Body, p.bytes+1))
	if err != nil {
		return err
	}
	if written != p.bytes || hex.EncodeToString(hash.Sum(nil)) != p.sha256 {
		return errors.New("EasyNVR 官方安装包校验失败")
	}
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return err
	}
	unpacked := filepath.Join(stage, "package")
	if err := os.Mkdir(unpacked, 0700); err != nil {
		return err
	}
	if err := extractEasyNVRPackage(ctx, archive, unpacked); err != nil {
		return err
	}
	for _, name := range []string{"easynvr", "easynvr.com"} {
		info, err := os.Stat(filepath.Join(unpacked, name))
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0700 {
			return errors.New("EasyNVR 官方安装包缺少启动文件")
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return os.Rename(unpacked, destination)
}

func extractEasyNVRPackage(ctx context.Context, source io.Reader, destination string) error {
	compressed, err := gzip.NewReader(source)
	if err != nil {
		return err
	}
	defer compressed.Close()
	target, err := os.OpenRoot(destination)
	if err != nil {
		return err
	}
	defer target.Close()
	archive := tar.NewReader(compressed)
	var total int64
	entries := make(map[string]bool)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entry, err := archive.Next()
		if errors.Is(err, io.EOF) {
			// Read through the gzip trailer so decompression errors are returned.
			_, err = io.Copy(io.Discard, io.LimitReader(compressed, 1<<20))
			return err
		}
		if err != nil {
			return err
		}
		name := strings.TrimSuffix(strings.TrimPrefix(entry.Name, "./"), "/")
		if name == easyNVRArchiveRoot && entry.Typeflag == tar.TypeDir {
			continue
		}
		relative, hasPrefix := strings.CutPrefix(name, easyNVRArchiveRoot+"/")
		if !hasPrefix || path.Clean(relative) != relative || !filepath.IsLocal(relative) ||
			relative == "." || strings.Contains(relative, "\\") || entries[relative] || len(entries) >= 64 ||
			entry.Size < 0 || entry.Size > easyNVRUnpackedMax-total {
			return errors.New("EasyNVR 官方安装包目录结构无效")
		}
		entries[relative] = true
		total += entry.Size
		switch entry.Typeflag {
		case tar.TypeDir:
			if err := target.MkdirAll(relative, 0700); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := target.MkdirAll(path.Dir(relative), 0700); err != nil {
				return err
			}
			mode := os.FileMode(0600)
			if entry.Mode&0100 != 0 {
				mode = 0700
			}
			file, err := target.OpenFile(relative, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(file, archive)
			if err := errors.Join(copyErr, file.Close()); err != nil {
				return err
			}
		default:
			return errors.New("EasyNVR 官方安装包含有不支持的文件类型")
		}
	}
}
