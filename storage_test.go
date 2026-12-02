package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestStorageDoesNotOfferSystemDiskByDefault(t *testing.T) {
	home, data := t.TempDir(), t.TempDir()
	storage, err := newStorageManager(home, data, "")
	if err != nil {
		t.Fatal(err)
	}
	if storage.DefaultDir() != "" {
		t.Fatalf("selected system workspace by default: %s", storage.DefaultDir())
	}
	if _, err := storage.ValidateWritable(data); !errors.Is(err, errStoragePath) {
		t.Fatalf("system disk was not rejected: %v", err)
	}
	volumes, err := storage.Disks()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(volumes, func(volume diskVolume) bool {
		return volume.Kind == "system" && volume.Path == "/" && !volume.Writable && volume.TotalBytes > 0
	}) {
		t.Fatalf("missing read-only system capacity: %+v", volumes)
	}
	if result, err := storage.Browse(""); err != nil || result.Path != "" || result.Folders == nil {
		t.Fatalf("disk selection view: %+v, %v", result, err)
	}
	if _, err := storage.Browse(home); !errors.Is(err, errStoragePath) {
		t.Fatalf("application home was browsable: %v", err)
	}
	if _, err := newStorageManager(home, "", filepath.Dir(home)); !errors.Is(err, errStoragePath) {
		t.Fatalf("allowed a root including private home: %v", err)
	}
}

func TestStorageBrowseAndMkdirConfineToAllowedRoot(t *testing.T) {
	home, data, outside := t.TempDir(), t.TempDir(), t.TempDir()
	manager, err := newStorageManager(home, data, data)
	if err != nil {
		t.Fatal(err)
	}
	base, _ := filepath.EvalSymlinks(data)
	if manager.DefaultDir() != base {
		t.Fatalf("default dir: got %s, want %s", manager.DefaultDir(), base)
	}
	if err := os.Mkdir(filepath.Join(data, "普通文件夹"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(data, ".hidden"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(data, "external-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("普通文件夹", filepath.Join(data, "internal-link")); err != nil {
		t.Fatal(err)
	}
	result, err := manager.Browse(data)
	if err != nil || result.Parent != "" || len(result.Folders) != 1 || result.Folders[0].Name != "普通文件夹" {
		t.Fatalf("browse visible directories: %+v, %v", result, err)
	}
	for _, path := range []string{outside, base + "/../outside", base + "/external-link", base + "/internal-link", base + "/.hidden"} {
		if _, err := manager.Browse(path); err == nil {
			t.Fatalf("browsed forbidden path %s", path)
		}
		if _, err := manager.Mkdir(path, "escape"); err == nil {
			t.Fatalf("created directory below forbidden path %s", path)
		}
	}
	for _, name := range []string{"..", ".hidden-2", "a/b", "a\\b", "\x00", "   "} {
		if _, err := manager.Mkdir(data, name); !errors.Is(err, errStorageName) {
			t.Fatalf("accepted directory name %q: %v", name, err)
		}
	}
	created, err := manager.Mkdir(filepath.Join(data, "普通文件夹"), "家庭录像")
	if err != nil || created != filepath.Join(base, "普通文件夹", "家庭录像") {
		t.Fatalf("create directory: %s, %v", created, err)
	}
	if _, err := manager.Mkdir(filepath.Join(data, "普通文件夹"), "家庭录像"); err == nil {
		t.Fatal("accepted a duplicate folder")
	}
	if finalPath, err := manager.ValidateWritable(created); err != nil || finalPath != created {
		t.Fatalf("writable directory: %s, %v", finalPath, err)
	}
	if files, err := os.ReadDir(created); err != nil || len(files) != 0 {
		t.Fatalf("writability left probe files: %v, %v", files, err)
	}
	if children, err := manager.Browse(created); err != nil || children.Parent != filepath.Dir(created) {
		t.Fatalf("child's parent: %+v, %v", children, err)
	}
	if volume, err := manager.Capacity(created); err != nil || !volume.Writable || volume.TotalBytes < volume.FreeBytes || volume.TotalBytes < volume.UsedBytes {
		t.Fatalf("volume capacity: %+v, %v", volume, err)
	}
}

func TestStorageMountParsingAndLabels(t *testing.T) {
	mounts := parseStorageMounts("/dev/mmcblk0p1 / ext4 rw 0 0\n/dev/sda1 /mnt/family\\040disk ext4 rw 0 0\n/dev/sdb1 /mnt/family\\040disk/nested xfs rw 0 0\ntmpfs /mnt/tmp tmpfs rw 0 0\n/dev/mmcblk0p2 /mnt/emmc ext4 rw 0 0\n")
	if len(mounts) != 5 || mounts[1].path != "/mnt/family disk" {
		t.Fatalf("mounts: %+v", mounts)
	}
	nearest, found := nearestStorageMount(mounts, "/mnt/family disk/nested/cameras")
	if !found || nearest.source != "/dev/sdb1" {
		t.Fatalf("nearest mount: %+v", nearest)
	}
	if usableStorageMount(mounts[0]) || usableStorageMount(mounts[3]) || usableStorageMount(mounts[4]) || !usableStorageMount(mounts[1]) {
		t.Fatalf("incorrectly classified data mounts: %+v", mounts)
	}
}

func TestStorageLinuxPinnedWorkspaceCannotFollowReplacement(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Relay pins Linux CWD using procfs")
	}
	home, volume := t.TempDir(), t.TempDir()
	workspace := filepath.Join(volume, "workspace")
	if err := os.Mkdir(workspace, 0755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(workspace)
	manager, err := newStorageManager(home, "/proc/self/cwd", volume)
	if err != nil || manager.DefaultDir() != workspace || strings.Contains(manager.DefaultDir(), "/proc") {
		t.Fatalf("Relay workspace presentation: %+v, %v", manager, err)
	}
	if err := os.Rename(workspace, workspace+"-old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(workspace, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Open(workspace); !errors.Is(err, errStorageOffline) {
		t.Fatalf("replacement directory was accessible: %v", err)
	}
	root, err := os.OpenRoot("/")
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if child, err := openRootDirectory(root, "proc"); err == nil {
		child.Close()
		t.Fatal("followed a nested mount")
	}
}
