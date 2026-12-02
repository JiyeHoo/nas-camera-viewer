package main

import (
	"os"
	"strings"
	"syscall"
)

func storageArgumentPath(path string) (string, error) {
	path, err := cleanStoragePath(path)
	if err != nil {
		return "", err
	}
	// macOS places its standard temporary paths behind fixed system aliases.
	if storageContains("/tmp", path) || storageContains("/var", path) {
		path = "/private" + path
	}
	return path, nil
}

func startupStoragePath(path string) (string, bool, error) {
	path, err := storageArgumentPath(path)
	return path, false, err
}

func storageMounts() []storageMount {
	const mountNowait = 2
	count, err := syscall.Getfsstat(nil, mountNowait)
	if err != nil || count < 1 {
		return nil
	}
	stats := make([]syscall.Statfs_t, count)
	count, err = syscall.Getfsstat(stats, mountNowait)
	if err != nil {
		return nil
	}
	mounts := []storageMount{}
	for _, stat := range stats[:min(count, len(stats))] {
		path := mountString(stat.Mntonname[:])
		if strings.HasPrefix(path, "/Volumes/") {
			mounts = append(mounts, storageMount{path: path, source: mountString(stat.Mntfromname[:]), fs: mountString(stat.Fstypename[:])})
		}
	}
	return mounts
}

func mountString(chars []int8) string {
	var value strings.Builder
	for _, char := range chars {
		if char == 0 {
			break
		}
		value.WriteByte(byte(char))
	}
	return value.String()
}

func openStorageChild(parent *os.Root, name string) (*os.Root, error) {
	before, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.IsDir() {
		return nil, errStoragePath
	}
	child, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, openErr := child.Stat(".")
	after, pathErr := parent.Lstat(name)
	if openErr != nil || pathErr != nil || !os.SameFile(before, opened) || !os.SameFile(opened, after) {
		child.Close()
		return nil, errStoragePath
	}
	return child, nil
}

func getStorageIdentity(root *os.Root) (storageIdentity, error) {
	info, err := root.Stat(".")
	if err != nil {
		return storageIdentity{}, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return storageIdentity{}, errStorageOffline
	}
	return storageIdentity{device: uint64(stat.Dev)}, nil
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
