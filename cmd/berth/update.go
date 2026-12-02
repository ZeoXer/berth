package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// version is set at build time (scripts/release.sh); "dev" for local builds.
var version = "dev"

const releaseRepo = "ZeoXer/berth"

// The executables a release package carries; they are kept side by side.
var releaseFiles = []string{"berth", "berth-mcp", "zbpack-json"}

type ghRelease struct {
	TagName string `json:"tag_name"`
	Assets  []struct {
		Name string `json:"name"`
		URL  string `json:"browser_download_url"`
	} `json:"assets"`
}

// update replaces the executables in this executable's folder with those of
// the latest GitHub release.
func update(args []string) error {
	fs := flag.NewFlagSet("update", flag.ExitOnError)
	check := fs.Bool("check", false, "only tell whether a newer release exists")
	_ = fs.Parse(args)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	rel, err := latestRelease(ctx)
	if err != nil {
		return err
	}
	if rel.TagName == version {
		fmt.Printf("berth %s is the latest release\n", version)
		return nil
	}
	if *check {
		fmt.Printf("berth %s is installed; %s is available (berth update)\n", version, rel.TagName)
		return nil
	}

	ext := ".tar.gz"
	if runtime.GOOS == "windows" {
		ext = ".zip"
	}
	suffix := "-" + runtime.GOOS + "-" + runtime.GOARCH + ext
	var url string
	for _, a := range rel.Assets {
		if strings.HasSuffix(a.Name, suffix) {
			url = a.URL
		}
	}
	if url == "" {
		return fmt.Errorf("release %s has no package for %s/%s", rel.TagName, runtime.GOOS, runtime.GOARCH)
	}
	data, err := download(ctx, url)
	if err != nil {
		return err
	}
	files, err := unpack(data, ext)
	if err != nil {
		return err
	}

	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return err
	}
	dir := filepath.Dir(exe)
	for _, name := range releaseFiles {
		name += exeSuffix()
		b, ok := files[name]
		if !ok {
			return fmt.Errorf("the %s package has no %s", rel.TagName, name)
		}
		if err := replaceFile(filepath.Join(dir, name), b); err != nil {
			return err
		}
	}
	fmt.Printf("updated berth %s -> %s in %s\n", version, rel.TagName, dir)
	fmt.Println("restart the berth MCP server (e.g. /mcp in Claude Code) to use the new berth-mcp")
	return nil
}

func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

func latestRelease(ctx context.Context) (ghRelease, error) {
	var rel ghRelease
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/repos/"+releaseRepo+"/releases/latest", nil)
	if err != nil {
		return rel, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return rel, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return rel, fmt.Errorf("GitHub: latest release of %s: %s", releaseRepo, resp.Status)
	}
	return rel, json.NewDecoder(resp.Body).Decode(&rel)
}

func download(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download %s: %s", url, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 200<<20))
}

// unpack returns the regular files of a release archive by base name.
func unpack(data []byte, ext string) (map[string][]byte, error) {
	out := map[string][]byte{}
	if ext == ".zip" {
		zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return nil, err
		}
		for _, f := range zr.File {
			if f.FileInfo().IsDir() {
				continue
			}
			rc, err := f.Open()
			if err != nil {
				return nil, err
			}
			b, err := io.ReadAll(rc)
			rc.Close()
			if err != nil {
				return nil, err
			}
			out[path.Base(f.Name)] = b
		}
		return out, nil
	}
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			return nil, err
		}
		out[path.Base(h.Name)] = b
	}
}

// replaceFile swaps in a new executable. The old one is renamed first, which
// works even while it runs (Windows will not overwrite a running .exe, but
// lets it be renamed); the renamed copy is removed when possible.
func replaceFile(dst string, b []byte) error {
	tmp := dst + ".new"
	if err := os.WriteFile(tmp, b, 0o755); err != nil {
		return err
	}
	old := dst + ".old"
	_ = os.Remove(old)
	if err := os.Rename(dst, old); err != nil && !errors.Is(err, os.ErrNotExist) {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Rename(old, dst)
		return err
	}
	_ = os.Remove(old) // fails on Windows while it still runs; the next update removes it
	return nil
}
