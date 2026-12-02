package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"
)

var (
	errStoragePath     = errors.New("请选择允许的数据盘内的实际文件夹")
	errStorageOffline  = errors.New("所选磁盘或文件夹当前不可用")
	errStorageReadOnly = errors.New("所选文件夹不可写")
	errStorageName     = errors.New("请输入有效的文件夹名称")
)

type diskVolume struct {
	Path       string `json:"path"`
	Label      string `json:"label"`
	Kind       string `json:"kind"`
	TotalBytes uint64 `json:"totalBytes"`
	FreeBytes  uint64 `json:"freeBytes"`
	UsedBytes  uint64 `json:"usedBytes"`
	Writable   bool   `json:"writable"`
}

type storageFolder struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type storageBrowse struct {
	Path    string          `json:"path"`
	Parent  string          `json:"parent"`
	Folders []storageFolder `json:"folders"`
}

type storageMount struct {
	path, source, fs string
}

type storageIdentity struct {
	device  uint64
	mountID string
}

type storageFS struct {
	blockSize, total, free uint64
	available              uint64
	readOnly               bool
}

type storageBoundary struct {
	path     string
	kind     string
	pinned   bool
	identity storageIdentity
	info     os.FileInfo
}

type storageManager struct {
	home       string
	workspace  string
	pinned     bool
	allowed    []string
	defaultDir string
	system     storageIdentity
	systemRoot storageIdentity
}

func newStorageManager(home, recordingsDir, allowedRoots string) (*storageManager, error) {
	home, err := filepath.EvalSymlinks(home)
	if err != nil {
		return nil, err
	}
	home, err = filepath.Abs(home)
	if err != nil {
		return nil, err
	}
	homeRoot, err := openStoragePath(home)
	if err != nil {
		return nil, err
	}
	defer homeRoot.Close()
	system, err := getStorageIdentity(homeRoot)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(string(filepath.Separator))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	systemRoot, err := getStorageIdentity(root)
	if err != nil {
		return nil, err
	}
	manager := &storageManager{home: home, system: system, systemRoot: systemRoot}
	if strings.TrimSpace(allowedRoots) != "" {
		for _, name := range strings.Split(allowedRoots, ",") {
			path, err := storageArgumentPath(strings.TrimSpace(name))
			if err != nil || !manager.pathAllowed(path) {
				return nil, errStoragePath
			}
			if !slices.Contains(manager.allowed, path) {
				manager.allowed = append(manager.allowed, path)
			}
		}
	}
	if recordingsDir != "" {
		path, pinned, err := startupStoragePath(recordingsDir)
		if err != nil && !errors.Is(err, errStorageOffline) {
			return nil, err
		}
		if manager.pathAllowed(path) {
			manager.workspace, manager.pinned = path, pinned
			if checked, err := manager.ValidateWritable(path); err == nil {
				manager.defaultDir = checked
			}
		}
	}
	return manager, nil
}

func (s *storageManager) DefaultDir() string { return s.defaultDir }

func (s *storageManager) pathAllowed(path string) bool {
	if path == "" || path == "/" || storageContains(path, s.home) || storageContains(s.home, path) {
		return false
	}
	for index, component := range strings.Split(strings.TrimPrefix(path, "/"), "/") {
		if index == 0 {
			switch component {
			case "bin", "boot", "dev", "etc", "home", "lib", "lib64", "proc", "root", "run", "sbin", "sys", "usr", "var", "Users", "System", "Library":
				return false
			}
		}
		switch component {
		case ".config", ".ssh", ".gnupg", ".codex":
			return false
		}
	}
	if storageContains("/private/etc", path) || path == "/private/var" {
		return false
	}
	return true
}

func (s *storageManager) kindOf(identity storageIdentity) string {
	if identity.device == s.system.device || identity.device == s.systemRoot.device {
		return "system"
	}
	return "hdd"
}

func (s *storageManager) boundaries() []storageBoundary {
	var boundaries []storageBoundary
	mounts := storageMounts()
	appendBoundary := func(path string, pinned, explicit bool) {
		if !s.pathAllowed(path) {
			return
		}
		root, err := openStoragePath(path)
		if err != nil {
			return
		}
		defer root.Close()
		info, err := root.Stat(".")
		if err != nil {
			return
		}
		if pinned {
			current, err := os.Stat("/proc/self/cwd")
			if err != nil || !os.SameFile(info, current) {
				return
			}
		}
		identity, err := getStorageIdentity(root)
		if err != nil {
			return
		}
		kind := s.kindOf(identity)
		if mount, found := nearestStorageMount(mounts, path); found && embeddedSystemMount(mount) {
			kind = "system"
		}
		if kind == "system" && !explicit {
			return
		}
		for index, candidate := range boundaries {
			if candidate.path == path {
				if pinned {
					boundaries[index].pinned = true
				}
				return
			}
		}
		boundaries = append(boundaries, storageBoundary{path: path, kind: kind, pinned: pinned, identity: identity, info: info})
	}
	if len(s.allowed) > 0 {
		for _, path := range s.allowed {
			appendBoundary(path, s.pinned && s.workspace == path, true)
		}
		if s.pinned && slices.ContainsFunc(boundaries, func(root storageBoundary) bool { return storageContains(root.path, s.workspace) }) {
			appendBoundary(s.workspace, true, true)
		}
	} else {
		for _, mount := range mounts {
			if usableStorageMount(mount) {
				appendBoundary(mount.path, false, false)
			}
		}
		// A Relay-pinned workspace can be a per-app path below a data volume.
		// Check its actual backing volume before granting even this narrow scope.
		if mount, exists := nearestStorageMount(mounts, s.workspace); exists && usableStorageMount(mount) {
			appendBoundary(s.workspace, s.pinned, false)
		}
	}
	slices.SortFunc(boundaries, func(a, b storageBoundary) int { return len(b.path) - len(a.path) })
	return boundaries
}

func (s *storageManager) Disks() ([]diskVolume, error) {
	volumes := []diskVolume{}
	boundaries := s.boundaries()
	for _, boundary := range boundaries {
		if boundary.path == s.workspace && slices.ContainsFunc(boundaries, func(parent storageBoundary) bool {
			return parent.path != boundary.path && storageContains(parent.path, boundary.path)
		}) {
			continue
		}
		root, err := s.openBoundary(boundary)
		if err != nil {
			continue
		}
		volume, err := diskCapacity(root, boundary.path, boundary.kind)
		root.Close()
		if err == nil {
			volumes = append(volumes, volume)
		}
	}
	if home, err := openStoragePath(s.home); err == nil {
		if system, err := diskCapacity(home, "/", "system"); err == nil {
			system.Label, system.Writable = "系统盘 / eMMC", false
			volumes = append(volumes, system)
		}
		home.Close()
	}
	slices.SortStableFunc(volumes, func(a, b diskVolume) int {
		if a.Kind != b.Kind {
			return strings.Compare(a.Kind, b.Kind)
		}
		return strings.Compare(a.Path, b.Path)
	})
	return volumes, nil
}

func (s *storageManager) Browse(path string) (storageBrowse, error) {
	if path == "" {
		return storageBrowse{Folders: []storageFolder{}}, nil
	}
	root, path, boundary, err := s.open(path)
	if err != nil {
		return storageBrowse{}, err
	}
	defer root.Close()
	result := storageBrowse{Path: path, Folders: []storageFolder{}}
	if path != boundary.path {
		result.Parent = filepath.Dir(path)
	} else if parent, parentPath, _, err := s.open(filepath.Dir(path)); err == nil {
		parent.Close()
		result.Parent = parentPath
	}
	file, err := root.Open(".")
	if err != nil {
		return storageBrowse{}, errStorageOffline
	}
	defer file.Close()
	for {
		entries, err := file.ReadDir(128)
		for _, entry := range entries {
			if !entry.IsDir() || !validStorageName(entry.Name()) {
				continue
			}
			child, err := openRootDirectory(root, entry.Name())
			if err == nil {
				child.Close()
				result.Folders = append(result.Folders, storageFolder{Name: entry.Name(), Path: filepath.Join(path, entry.Name())})
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return storageBrowse{}, errStorageOffline
		}
	}
	slices.SortFunc(result.Folders, func(a, b storageFolder) int { return strings.Compare(a.Name, b.Name) })
	return result, nil
}

func (s *storageManager) Mkdir(parent, name string) (string, error) {
	if !validStorageName(name) {
		return "", errStorageName
	}
	root, parent, _, err := s.open(parent)
	if err != nil {
		return "", err
	}
	defer root.Close()
	if err := root.Mkdir(name, 0755); err != nil {
		if errors.Is(err, os.ErrExist) {
			return "", errors.New("已有同名文件或文件夹")
		}
		return "", errStorageReadOnly
	}
	return filepath.Join(parent, name), nil
}

func (s *storageManager) ValidateWritable(path string) (string, error) {
	root, path, _, err := s.open(path)
	if err != nil {
		return "", err
	}
	defer root.Close()
	var random [16]byte
	rand.Read(random[:])
	name := ".camera-viewer-write-" + hex.EncodeToString(random[:])
	file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", errStorageReadOnly
	}
	_, writeErr := file.Write([]byte{0})
	closeErr := file.Close()
	removeErr := root.Remove(name)
	if errors.Join(writeErr, closeErr, removeErr) != nil {
		return "", errStorageReadOnly
	}
	return path, nil
}

func (s *storageManager) Open(path string) (*os.Root, error) {
	root, _, _, err := s.open(path)
	return root, err
}

func (s *storageManager) Capacity(path string) (diskVolume, error) {
	root, path, boundary, err := s.open(path)
	if err != nil {
		return diskVolume{}, err
	}
	defer root.Close()
	return diskCapacity(root, path, boundary.kind)
}

func (s *storageManager) open(path string) (*os.Root, string, storageBoundary, error) {
	cleaned, err := storageArgumentPath(path)
	if err != nil || !s.pathAllowed(cleaned) {
		return nil, "", storageBoundary{}, errStoragePath
	}
	for _, boundary := range s.boundaries() {
		if !storageContains(boundary.path, cleaned) {
			continue
		}
		if s.pinned && storageContains(s.workspace, cleaned) && !boundary.pinned {
			return nil, "", storageBoundary{}, errStorageOffline
		}
		relative, err := filepath.Rel(boundary.path, cleaned)
		if err != nil {
			return nil, "", storageBoundary{}, errStoragePath
		}
		if relative != "." {
			for _, part := range strings.Split(relative, "/") {
				if !validStorageName(part) {
					return nil, "", storageBoundary{}, errStoragePath
				}
			}
		}
		root, err := s.openBoundary(boundary)
		if err != nil {
			return nil, "", storageBoundary{}, errStorageOffline
		}
		if relative == "." {
			return root, cleaned, boundary, nil
		}
		child, err := openRootDirectory(root, relative)
		root.Close()
		if err != nil {
			return nil, "", storageBoundary{}, err
		}
		return child, cleaned, boundary, nil
	}
	return nil, "", storageBoundary{}, errStoragePath
}

func (s *storageManager) openBoundary(boundary storageBoundary) (*os.Root, error) {
	var root *os.Root
	var err error
	if boundary.pinned {
		root, err = os.OpenRoot("/proc/self/cwd")
	} else {
		root, err = openStoragePath(boundary.path)
	}
	if err != nil {
		return nil, errStorageOffline
	}
	current, statErr := root.Stat(".")
	identity, identityErr := getStorageIdentity(root)
	if statErr != nil || identityErr != nil || !os.SameFile(boundary.info, current) || identity != boundary.identity {
		root.Close()
		return nil, errStorageOffline
	}
	return root, nil
}

func storageContains(parent, child string) bool {
	return parent == child || strings.HasPrefix(child, strings.TrimSuffix(parent, "/")+"/")
}

func cleanStoragePath(path string) (string, error) {
	if !filepath.IsAbs(path) || !utf8.ValidString(path) || len(path) > 4096 || strings.ContainsRune(path, '\\') || strings.ContainsFunc(path, unicode.IsControl) {
		return "", errStoragePath
	}
	for _, part := range strings.Split(path, "/") {
		if part == "." || part == ".." {
			return "", errStoragePath
		}
	}
	return filepath.Clean(path), nil
}

func validStorageName(name string) bool {
	return strings.TrimSpace(name) != "" && len(name) <= 180 && utf8.ValidString(name) &&
		!strings.HasPrefix(name, ".") && name != "_cache" && !strings.ContainsAny(name, "/\\") &&
		!strings.ContainsFunc(name, unicode.IsControl)
}

func openStoragePath(path string) (*os.Root, error) {
	root, err := os.OpenRoot("/")
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return walkStorageRoot(root, strings.TrimPrefix(path, "/"), true)
}

// openRootDirectory rejects links and nested mounts, even when they point to a
// directory that would otherwise be reachable under the same root.
func openRootDirectory(root *os.Root, relative string) (*os.Root, error) {
	return walkStorageRoot(root, relative, false)
}

func walkStorageRoot(root *os.Root, relative string, crossMounts bool) (*os.Root, error) {
	current, err := root.OpenRoot(".")
	if err != nil {
		return nil, errStorageOffline
	}
	if relative == "." || relative == "" {
		return current, nil
	}
	var base storageIdentity
	if !crossMounts {
		base, err = getStorageIdentity(current)
		if err != nil {
			current.Close()
			return nil, errStorageOffline
		}
	}
	for _, part := range strings.Split(relative, "/") {
		if part == "" || part == "." || part == ".." || strings.ContainsRune(part, '\\') {
			current.Close()
			return nil, errStoragePath
		}
		child, err := openStorageChild(current, part)
		current.Close()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, errStorageOffline
			}
			return nil, errStoragePath
		}
		if !crossMounts {
			identity, err := getStorageIdentity(child)
			if err != nil || identity != base {
				child.Close()
				return nil, errStoragePath
			}
		}
		current = child
	}
	return current, nil
}

func diskCapacity(root *os.Root, path, kind string) (diskVolume, error) {
	stat, err := getStorageFS(root)
	if err != nil {
		return diskVolume{}, errStorageOffline
	}
	used := stat.total - min(stat.total, stat.free)
	return diskVolume{Path: path, Label: filepath.Base(path), Kind: kind,
		TotalBytes: multiplyBlocks(stat.total, stat.blockSize), FreeBytes: multiplyBlocks(stat.available, stat.blockSize),
		UsedBytes: multiplyBlocks(used, stat.blockSize), Writable: !stat.readOnly && storagePermission(root)}, nil
}

func storagePermission(root *os.Root) bool {
	info, err := root.Stat(".")
	if err != nil {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	mode := info.Mode().Perm()
	if os.Geteuid() == 0 {
		return true
	}
	if uint32(os.Geteuid()) == stat.Uid {
		return mode&0300 == 0300
	}
	groups, _ := os.Getgroups()
	if uint32(os.Getegid()) == stat.Gid || slices.Contains(groups, int(stat.Gid)) {
		return mode&0030 == 0030
	}
	return mode&0003 == 0003
}

func multiplyBlocks(count, size uint64) uint64 {
	if size != 0 && count > math.MaxUint64/size {
		return math.MaxUint64
	}
	return count * size
}

func parseStorageMounts(raw string) []storageMount {
	mounts := []storageMount{}
	for _, line := range strings.Split(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		path, err := cleanStoragePath(decodeMountField(fields[1]))
		if err == nil {
			mounts = append(mounts, storageMount{path: path, source: decodeMountField(fields[0]), fs: fields[2]})
		}
	}
	return mounts
}

func nearestStorageMount(mounts []storageMount, path string) (storageMount, bool) {
	var match storageMount
	for _, mount := range mounts {
		if len(mount.path) >= len(match.path) && storageContains(mount.path, path) {
			match = mount
		}
	}
	return match, match.path != ""
}

func usableStorageMount(mount storageMount) bool {
	if mount.path == "/" || embeddedSystemMount(mount) || strings.HasPrefix(mount.fs, "cgroup") {
		return false
	}
	switch mount.fs {
	case "autofs", "bpf", "configfs", "debugfs", "devpts", "devtmpfs", "efivarfs", "fusectl", "mqueue", "nsfs", "overlay", "proc", "pstore", "ramfs", "securityfs", "squashfs", "sysfs", "tmpfs", "tracefs":
		return false
	}
	return true
}

func embeddedSystemMount(mount storageMount) bool {
	return strings.HasPrefix(filepath.Base(mount.source), "mmcblk")
}

func decodeMountField(text string) string {
	var output strings.Builder
	for index := 0; index < len(text); index++ {
		if text[index] == '\\' && index+3 < len(text) {
			if value, err := strconv.ParseUint(text[index+1:index+4], 8, 8); err == nil {
				output.WriteByte(byte(value))
				index += 3
				continue
			}
		}
		output.WriteByte(text[index])
	}
	return output.String()
}
