//go:build linux

package main

func init() {
	managedGo2RTCCommand = watchEasyNVRProcess
}
