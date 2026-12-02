package main

import (
	"os"
	"strconv"
	"strings"
	"syscall"
)

func storageArgumentPath(path string) (string, error) { return cleanStoragePath(path) }

func startupStoragePath(path string) (string, bool, error) {
	if path == "/proc/self/cwd" {
		resolved, err := os.Readlink(path)
		if err != nil || strings.HasSuffix(resolved, " (deleted)") {
			return "", true, errStorageOffline
		}
		resolved, err = cleanStoragePath(resolved)
		return resolved, true, err
	}
	cleaned, err := storageArgumentPath(path)
	return cleaned, false, err
}

func storageMounts() []storageMount {
	raw, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return nil
	}
	return parseStorageMounts(string(raw))
}

func openStorageChild(parent *os.Root, name string) (*os.Root, error) {
	directory, err := parent.Open(".")
	if err != nil {
		return nil, err
	}
	defer directory.Close()
	fd, err := syscall.Openat(int(directory.Fd()), name, syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer syscall.Close(fd)
	return os.OpenRoot("/proc/self/fd/" + strconv.Itoa(fd))
}

func getStorageIdentity(root *os.Root) (storageIdentity, error) {
	file, err := root.Open(".")
	if err != nil {
		return storageIdentity{}, err
	}
	defer file.Close()
	return diskIdentityForFile(file)
}

func diskIdentityForFile(file *os.File) (storageIdentity, error) {
	var stat syscall.Stat_t
	if err := syscall.Fstat(int(file.Fd()), &stat); err != nil {
		return storageIdentity{}, err
	}
	raw, err := os.ReadFile("/proc/self/fdinfo/" + strconv.FormatUint(uint64(file.Fd()), 10))
	if err != nil {
		return storageIdentity{}, err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if value, ok := strings.CutPrefix(line, "mnt_id:"); ok {
			if id := strings.TrimSpace(value); id != "" {
				return storageIdentity{device: uint64(stat.Dev), mountID: id}, nil
			}
			break
		}
	}
	return storageIdentity{}, errStorageOffline
}

func getStorageFS(root *os.Root) (storageFS, error) {
	file, err := root.Open(".")
	if err != nil {
		return storageFS{}, err
	}
	defer file.Close()
	var stat syscall.Statfs_t
	if err := syscall.Fstatfs(int(file.Fd()), &stat); err != nil {
		return storageFS{}, err
	}
	return storageFS{blockSize: uint64(stat.Bsize), total: stat.Blocks, free: stat.Bfree, available: stat.Bavail, readOnly: stat.Flags&1 != 0}, nil
}
