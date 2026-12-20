// Command verifybin checks trusted release assets and runs the host binary's version command.
package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
)

func main() {
	version := flag.String("version", "", "require this release tag (default: infer from SHA256SUMS.txt)")
	flag.Parse()
	dir := "dist"
	if flag.NArg() == 1 {
		dir = flag.Arg(0)
	} else if flag.NArg() > 1 {
		log.Fatal("usage: verifybin [-version vX.Y.Z] [directory]")
	}
	if err := verify(dir, *version); err != nil {
		log.Fatal(err)
	}
	fmt.Println("Verified all four binaries and SHA256SUMS.txt")
}

const manifest = "SHA256SUMS.txt"

var sumLine = regexp.MustCompile("^([0-9a-f]{64})  ghc-proxy-go_(v[0-9]+[.][0-9]+[.][0-9]+)_([a-z0-9_.]+)$")
var targets = []string{"darwin_arm64.tar.gz", "windows_amd64.zip", "linux_amd64.tar.gz", "linux_arm64.tar.gz"}

func verify(dir, version string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if len(entries) != len(targets)+1 {
		return fmt.Errorf("expected exactly four archives and %s in %s", manifest, dir)
	}
	for _, e := range entries {
		if !e.Type().IsRegular() {
			return fmt.Errorf("unexpected non-regular file %s", e.Name())
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, manifest))
	if err != nil {
		return err
	}
	if bytes.ContainsRune(data, '\r') || bytes.HasPrefix(data, []byte("\ufeff")) {
		return fmt.Errorf("%s must use LF without a BOM", manifest)
	}
	sums := make(map[string]string)
	for line := range strings.Lines(string(data)) {
		m := sumLine.FindStringSubmatch(strings.TrimSuffix(line, "\n"))
		if m == nil {
			return fmt.Errorf("invalid line in %s", manifest)
		}
		if version == "" {
			version = m[2]
		}
		if m[2] != version || sums[m[3]] != "" {
			return fmt.Errorf("wrong version or duplicate archive in %s: %s", manifest, m[0])
		}
		sums[m[3]] = m[1]
	}
	if len(sums) != len(targets) {
		return fmt.Errorf("incomplete %s", manifest)
	}
	var host []byte
	for _, target := range targets {
		name := "ghc-proxy-go_" + version + "_" + target
		archive, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		if fmt.Sprintf("%x", sha256.Sum256(archive)) != sums[target] {
			return fmt.Errorf("SHA256 mismatch for %s", name)
		}
		platform, _, _ := strings.Cut(target, ".")
		bin, err := unpack(archive, platform == "windows_amd64")
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if err := checkBinary(bin, platform, version); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if platform == runtime.GOOS+"_"+runtime.GOARCH {
			host = bin
		}
		fmt.Printf("OK %s SHA256 %s\n", name, sums[target])
	}
	// A non-host binary can pass on an unrelated "v1.0.0\x00". The host run catches
	// missing -X flags because both release scripts use the same flags for all four targets.
	if host != nil {
		return checkHostVersion(host, version)
	}
	return nil
}

func checkHostVersion(bin []byte, version string) error {
	dir, err := os.MkdirTemp("", "verifybin-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	exe := filepath.Join(dir, "ghc-proxy-go")
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	if err := os.WriteFile(exe, bin, 0700); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "version")
	cmd.Dir = dir
	cmd.Env = []string{}
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return fmt.Errorf("host version command: %w", ctx.Err())
	}
	if err != nil {
		return fmt.Errorf("host version command: %w", err)
	}
	if !slices.Contains(strings.Fields(string(out)), version) {
		return fmt.Errorf("host version output missing %s", version)
	}
	fmt.Printf("OK host %s/%s version %s\n", runtime.GOOS, runtime.GOARCH, version)
	return nil
}

func unpack(archive []byte, windows bool) ([]byte, error) {
	r := bytes.NewReader(archive)
	const maxSize = 128 << 20
	if windows {
		z, err := zip.NewReader(r, r.Size())
		if err != nil {
			return nil, err
		}
		if len(z.File) != 1 || z.File[0].Name != "ghc-proxy-go.exe" || !z.File[0].Mode().IsRegular() || z.File[0].UncompressedSize64 > maxSize {
			return nil, fmt.Errorf("expected one ghc-proxy-go.exe (max 128 MiB)")
		}
		f, err := z.File[0].Open()
		if err != nil {
			return nil, err
		}
		defer f.Close()
		return io.ReadAll(f)
	}

	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	h, err := tr.Next()
	if err != nil {
		return nil, err
	}
	if h.Name != "ghc-proxy-go" || h.Typeflag != tar.TypeReg || h.Mode != 0755 || h.Size > maxSize {
		return nil, fmt.Errorf("expected regular ghc-proxy-go mode 0755 (max 128 MiB), got %q mode %#o", h.Name, h.Mode)
	}
	bin, err := io.ReadAll(tr)
	if err != nil {
		return nil, err
	}
	if _, err := tr.Next(); err != io.EOF {
		return nil, fmt.Errorf("expected a single tar member, got extra or invalid data")
	}
	// Read through the gzip trailer to check its CRC.
	if _, err := io.CopyN(io.Discard, gz, 1); err != io.EOF {
		return nil, fmt.Errorf("unexpected data or invalid gzip trailer")
	}
	return bin, nil
}
