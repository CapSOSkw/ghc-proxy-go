package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const maxBinary = 128 << 20

var errArchive = errors.New("invalid release archive")

// Only copy a single, regular executable. Never use a supplied path on disk.
func unpack(data []byte, windows bool, dest io.Writer) error {
	var src io.Reader
	var size int64
	var tr *tar.Reader
	if windows {
		z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil || len(z.File) != 1 {
			return errArchive
		}
		f := z.File[0]
		if f.Name != "ghc-proxy-go.exe" || !f.Mode().IsRegular() {
			return errArchive
		}
		rc, err := f.Open()
		if err != nil {
			return errArchive
		}
		defer rc.Close()
		src, size = rc, int64(f.UncompressedSize64)
	} else {
		gz, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return errArchive
		}
		defer gz.Close()
		tr = tar.NewReader(gz)
		h, err := tr.Next()
		if err != nil || h.Name != "ghc-proxy-go" || h.Typeflag != tar.TypeReg {
			return errArchive
		}
		src, size = tr, h.Size
	}
	if size <= 0 || size > maxBinary {
		return errArchive
	}
	if n, err := io.Copy(dest, io.LimitReader(src, size+1)); err != nil || n != size {
		return errArchive
	}
	if tr != nil {
		if _, err := tr.Next(); err != io.EOF {
			return errArchive
		}
	}
	return nil
}

// Install verifies the download and runs its version command before replacing
// the current executable. A nil restart function means the build is current.
func Install(ctx context.Context, hc *http.Client, current string) (string, func() error, error) {
	token, err := repositoryToken(ctx)
	if err != nil {
		return "", nil, err
	}
	tag, data, err := (client{hc, token}).fetch(ctx, current)
	if err != nil || data == nil {
		return tag, nil, err
	}
	exe, err := os.Executable()
	if err != nil {
		return "", nil, errors.New("cannot locate running executable")
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return "", nil, errors.New("cannot resolve executable path")
	}
	if err := install(ctx, exe, tag, data); err != nil {
		return "", nil, err
	}
	return tag, func() error {
		if err := restart(exe); err != nil {
			if restore := os.Rename(exe+".previous", exe); restore != nil {
				return errors.Join(err, restore)
			}
			return restart(exe)
		}
		return nil
	}, nil
}

func install(ctx context.Context, exe, tag string, data []byte) error {
	dir, err := os.MkdirTemp(filepath.Dir(exe), ".ghc-update-")
	if err != nil {
		return errors.New("cannot write to the executable directory")
	}
	defer os.RemoveAll(dir)
	name := "ghc-proxy-go"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	staged := filepath.Join(dir, name)
	f, err := os.OpenFile(staged, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0755)
	if err != nil {
		return errors.New("cannot create staged executable")
	}
	err = unpack(data, runtime.GOOS == "windows", f)
	if closeErr := f.Close(); err != nil || closeErr != nil {
		return errors.New("cannot extract release executable")
	}
	check, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(check, staged, "version").Output()
	if err != nil || !strings.HasPrefix(string(out), "ghc-proxy-go "+tag+" (") {
		return errors.New("downloaded executable failed its version check")
	}
	if ctx.Err() != nil {
		return errors.New("update cancelled")
	}
	return replace(exe, staged)
}

func replace(exe, staged string) error {
	previous := exe + ".previous"
	if runtime.GOOS == "windows" {
		// A running .exe may be renamed, but cannot be overwritten in place.
		if err := os.Rename(exe, previous); err != nil {
			return errors.New("cannot back up executable")
		}
	} else {
		backup := filepath.Join(filepath.Dir(staged), "previous")
		if os.Link(exe, backup) != nil || os.Rename(backup, previous) != nil {
			return errors.New("cannot back up executable")
		}
	}
	if err := os.Rename(staged, exe); err != nil {
		if runtime.GOOS == "windows" && os.Rename(previous, exe) != nil {
			return errors.New("restore the .previous backup before restarting")
		}
		return errors.New("cannot replace executable")
	}
	return nil
}
