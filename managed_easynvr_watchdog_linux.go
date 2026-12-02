//go:build linux

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"
	"unsafe"
)

const easyNVRWatchdogArgument = "--internal-easynvr-watchdog"

func init() {
	if len(os.Args) >= 2 && os.Args[1] == easyNVRWatchdogArgument {
		os.Exit(runEasyNVRWatchdog(os.Args[2:]))
	}
}

func watchEasyNVRProcess(executable string, args ...string) (*exec.Cmd, error) {
	// Re-execute the running viewer even if its installed path has been moved.
	watchdogArgs := append([]string{easyNVRWatchdogArgument, executable}, args...)
	command := exec.Command("/proc/self/exe", watchdogArgs...)
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// exec.Cmd retains the write end until Wait. An abrupt viewer exit closes
	// it in the kernel, even if Relay is unable to run its shutdown hooks.
	if _, err := command.StdinPipe(); err != nil {
		return nil, err
	}
	return command, nil
}

func runEasyNVRWatchdog(args []string) int {
	if len(args) == 0 {
		return 1
	}
	if info, err := os.Stdin.Stat(); err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		return 1
	}
	// Keep abandoned descendants reparented to the watchdog instead of
	// relying on the container's init process to reap them.
	const prSetChildSubreaper = 36
	if _, _, err := syscall.Syscall6(syscall.SYS_PRCTL, prSetChildSubreaper, 1, 0, 0, 0, 0); err != 0 {
		return 1
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	parentClosed := make(chan struct{})
	go func() {
		var input [1]byte
		_, _ = os.Stdin.Read(input[:])
		close(parentClosed)
	}()
	select {
	case <-ctx.Done():
		return 0
	case <-parentClosed:
		return 0
	default:
	}

	// The watchdog is outside the isolated worker group, so group escalation
	// cannot interrupt it while the vendor's processes are being collected.
	command := exec.Command(args[0], args[1:]...)
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Stdout, command.Stderr = os.Stdout, os.Stderr
	if err := command.Start(); err != nil {
		return 1
	}
	exited := make(chan struct{})
	go func() {
		waitEasyNVRGroupLeader(command.Process.Pid)
		close(exited)
	}()
	status := 0
	select {
	case <-ctx.Done():
	case <-parentClosed:
	case <-exited:
		status = 1
	}
	group := -command.Process.Pid
	_ = syscall.Kill(group, syscall.SIGTERM)
	// Give the vendor a chance to commit its data, then terminate any worker
	// that did not share its leader's shutdown behavior.
	time.Sleep(1200 * time.Millisecond)
	_ = syscall.Kill(group, syscall.SIGKILL)
	<-exited
	_ = command.Wait()
	reapEasyNVRDescendants()
	return status
}

func waitEasyNVRGroupLeader(pid int) {
	// Keep the leader waitable so Linux cannot recycle the PID before the
	// watchdog finishes signaling its group. siginfo_t is 128 bytes on Linux.
	const pPID = 1
	var info [16]uint64
	for {
		_, _, err := syscall.Syscall6(syscall.SYS_WAITID, pPID, uintptr(pid), uintptr(unsafe.Pointer(&info)),
			syscall.WEXITED|syscall.WNOWAIT, 0, 0)
		if !errors.Is(err, syscall.EINTR) {
			return
		}
	}
}

func reapEasyNVRDescendants() {
	deadline := time.Now().Add(250 * time.Millisecond)
	for {
		pid, err := syscall.Wait4(-1, nil, syscall.WNOHANG, nil)
		if errors.Is(err, syscall.EINTR) || pid > 0 {
			continue
		}
		if err != nil || time.Now().After(deadline) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}
