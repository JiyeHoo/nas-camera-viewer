//go:build linux

package main

import (
	"archive/tar"
	"bytes"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestManagedEasyNVRNetworkKeepsOnePrivateIngress(t *testing.T) {
	args := easyNVRNetworkArgs(netip.MustParseAddr("192.168.5.2"), 14005, 13091, "/tmp/fixture/easynvr")
	want := []string{
		"-f", "--config-net", "--no-map-gw", "--dns-forward", "192.168.5.2", "-t", "127.0.0.1/13091:14005",
		"-u", "none", "-T", "none", "-U", "none", "--", "/tmp/fixture/easynvr",
	}
	if !slices.Equal(args, want) {
		t.Fatalf("wanted %q, got %q", want, args)
	}
}

func TestManagedEasyNVRNetworkFindsPhysicalResolver(t *testing.T) {
	resolver, err := easyNVRResolver([]byte("# example\nsearch Home\nnameserver fd00::53\n nameserver 192.168.5.2 # primary\n"))
	if err != nil || resolver.String() != "192.168.5.2" {
		t.Fatalf("resolver %v, %v", resolver, err)
	}
	if _, err := easyNVRResolver([]byte("nameserver 127.0.0.11\nnameserver 192.168.5.2\n")); !errors.Is(err, errEasyNVRResolver) {
		t.Fatalf("loopback proxy was accepted: %v", err)
	}
	if _, err := easyNVRResolver([]byte("nameserver ::1\n")); !errors.Is(err, errEasyNVRResolver) {
		t.Fatalf("IPv6-only DNS was accepted: %v", err)
	}
}

func TestManagedEasyNVRNetworkRejectsUnexpectedBundledPasta(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pasta")
	target := filepath.Join(dir, "external")
	if err := os.WriteFile(target, []byte("external"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if _, err := findEasyNVRPasta(dir); !errors.Is(err, errEasyNVRPasta) {
		t.Fatalf("unexpected symlink handling: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("fixture"), 0700); err != nil {
		t.Fatal(err)
	}
	if chosen, err := findEasyNVRPasta(dir); err != nil || chosen != path {
		t.Fatalf("bundle selection %q, %v", chosen, err)
	}
}

func TestManagedEasyNVRNetworkEnvironmentExcludesCredentials(t *testing.T) {
	got := easyNVRNetworkEnvironment([]string{
		"HOME=/foreign", "PATH=/bin", "LC_ALL=C", "TZ=Asia/Shanghai",
		"SERVER_HTTP_PORT=22", "MI_HOME_TOKEN=sensitive", "HTTP_PROXY=http://private", "LD_PRELOAD=other.so",
	}, "/private/provider", 14005)
	want := []string{"HOME=/private/provider", "SERVER_HTTP_PORT=14005", "PATH=/bin", "LC_ALL=C", "TZ=Asia/Shanghai"}
	if !slices.Equal(got, want) {
		t.Fatalf("environment %q, want %q", got, want)
	}
}

func TestManagedEasyNVRNetworkReadsOnlyRegularProviderBinary(t *testing.T) {
	makeArchive := func(flag byte) []byte {
		t.Helper()
		var output bytes.Buffer
		writer := tar.NewWriter(&output)
		entry := &tar.Header{Name: "./usr/bin/passt", Typeflag: flag, Mode: 0755}
		if flag == tar.TypeReg {
			entry.Size = 5
		} else {
			entry.Linkname = "another"
		}
		if err := writer.WriteHeader(entry); err != nil {
			t.Fatal(err)
		}
		if flag == tar.TypeReg {
			if _, err := writer.Write([]byte("bytes")); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		return output.Bytes()
	}
	if data, err := readEasyNVRPasta(makeArchive(tar.TypeReg)); err != nil || string(data) != "bytes" {
		t.Fatalf("regular provider entry %q: %v", data, err)
	}
	if _, err := readEasyNVRPasta(makeArchive(tar.TypeSymlink)); !errors.Is(err, errEasyNVRPasta) {
		t.Fatalf("symlink was not rejected: %v", err)
	}
}
