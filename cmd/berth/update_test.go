package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
)

func TestUnpack(t *testing.T) {
	var zb bytes.Buffer
	zw := zip.NewWriter(&zb)
	_, _ = zw.Create("berth-v1-windows-amd64/")
	w, _ := zw.Create("berth-v1-windows-amd64/berth.exe")
	_, _ = w.Write([]byte("exe"))
	_ = zw.Close()
	if got, err := unpack(zb.Bytes(), ".zip"); err != nil || string(got["berth.exe"]) != "exe" || len(got) != 1 {
		t.Fatalf("zip: %v %v", got, err)
	}

	var tb bytes.Buffer
	gz := gzip.NewWriter(&tb)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "berth-v1-linux-amd64/", Typeflag: tar.TypeDir, Mode: 0o755})
	_ = tw.WriteHeader(&tar.Header{Name: "berth-v1-linux-amd64/berth-mcp", Typeflag: tar.TypeReg, Mode: 0o755, Size: 3})
	_, _ = tw.Write([]byte("bin"))
	_ = tw.Close()
	_ = gz.Close()
	if got, err := unpack(tb.Bytes(), ".tar.gz"); err != nil || string(got["berth-mcp"]) != "bin" || len(got) != 1 {
		t.Fatalf("tar: %v %v", got, err)
	}
}

func TestReplaceFile(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "berth")
	if err := os.WriteFile(dst, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := replaceFile(dst, []byte("new")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "new" {
		t.Fatalf("content %q", b)
	}
	for _, leftover := range []string{dst + ".old", dst + ".new"} {
		if _, err := os.Stat(leftover); err == nil {
			t.Fatalf("%s left behind", leftover)
		}
	}
}
