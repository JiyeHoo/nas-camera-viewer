package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
)

func TestExtractEasyNVRPackage(t *testing.T) {
	for _, test := range []struct {
		name    string
		path    string
		kind    byte
		wantErr bool
	}{
		{name: "private executable", path: easyNVRArchiveRoot + "/easynvr", kind: tar.TypeReg},
		{name: "reject escape", path: easyNVRArchiveRoot + "/../escape", kind: tar.TypeReg, wantErr: true},
		{name: "reject foreign root", path: "outside/easynvr", kind: tar.TypeReg, wantErr: true},
		{name: "reject symlinks", path: easyNVRArchiveRoot + "/easynvr", kind: tar.TypeSymlink, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var source bytes.Buffer
			compressed := gzip.NewWriter(&source)
			archive := tar.NewWriter(compressed)
			header := &tar.Header{Name: test.path, Typeflag: test.kind, Mode: 0755}
			if test.kind == tar.TypeSymlink {
				header.Linkname = "/outside"
			}
			if err := archive.WriteHeader(header); err != nil {
				t.Fatal(err)
			}
			if err := archive.Close(); err != nil {
				t.Fatal(err)
			}
			if err := compressed.Close(); err != nil {
				t.Fatal(err)
			}
			destination := t.TempDir()
			err := extractEasyNVRPackage(t.Context(), &source, destination)
			if test.wantErr {
				if err == nil {
					t.Fatal("accepted invalid archive")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(filepath.Join(destination, "easynvr"))
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0700 {
				t.Fatalf("file permissions = %o", info.Mode().Perm())
			}
		})
	}
}
