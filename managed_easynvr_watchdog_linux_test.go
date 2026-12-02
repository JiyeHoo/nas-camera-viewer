//go:build linux

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const easyNVRWatchdogWorkerFixture = `
sh -c 'trap "echo term > \"$2\"; exit 0" TERM; echo $$ > "$1"; while :; do sleep 1; done' sh "$1/cooperative" "$1/term" &
sh -c 'trap "" TERM; echo $$ > "$1"; while :; do sleep 30; done' sh "$1/stubborn" &
wait
`

func TestEasyNVRWatchdogDrainsAndReapsGroup(t *testing.T) {
	dir := t.TempDir()
	watchdog, err := watchEasyNVRProcess("/bin/sh", "-c", easyNVRWatchdogWorkerFixture, "sh", dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := watchdog.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- watchdog.Wait() }()
	t.Cleanup(func() { _ = watchdog.Process.Signal(syscall.SIGTERM) })
	worker := waitEasyNVRFixturePID(t, filepath.Join(dir, "stubborn"))
	_ = waitEasyNVRFixturePID(t, filepath.Join(dir, "cooperative"))
	if err := watchdog.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-exited:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("watchdog did not exit")
	}
	if data, err := os.ReadFile(filepath.Join(dir, "term")); err != nil || string(data) != "term\n" {
		t.Fatalf("cooperative worker did not receive TERM: %v", err)
	}
	waitEasyNVRFixtureExit(t, worker)
}

func TestEasyNVRWatchdogCleansUpKilledViewer(t *testing.T) {
	dir := t.TempDir()
	viewer := exec.Command("/proc/self/exe", "-test.run", "^TestEasyNVRWatchdogViewerFixture$")
	viewer.Env = append(os.Environ(), "EASYNVR_WATCHDOG_FIXTURE_DIR="+dir)
	if err := viewer.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = viewer.Process.Kill()
		_ = viewer.Wait()
	}()
	worker := waitEasyNVRFixturePID(t, filepath.Join(dir, "stubborn"))
	_ = waitEasyNVRFixturePID(t, filepath.Join(dir, "cooperative"))
	if err := viewer.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	waitEasyNVRFixtureExit(t, worker)
	if data, err := os.ReadFile(filepath.Join(dir, "term")); err != nil || string(data) != "term\n" {
		t.Fatalf("watchdog did not drain the vendor after viewer death: %v", err)
	}
}

func TestEasyNVRWatchdogViewerFixture(t *testing.T) {
	dir := os.Getenv("EASYNVR_WATCHDOG_FIXTURE_DIR")
	if dir == "" {
		t.Skip("helper process")
	}
	watchdog, err := watchEasyNVRProcess("/bin/sh", "-c", easyNVRWatchdogWorkerFixture, "sh", dir)
	if err != nil {
		t.Fatal(err)
	}
	err = watchdog.Run()
	if err != nil {
		t.Fatal(err)
	}
}

func waitEasyNVRFixturePID(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err == nil {
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("worker did not start: %s", filepath.Base(path))
	return 0
}

func waitEasyNVRFixtureExit(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatal("worker remained after its watchdog exited")
}
