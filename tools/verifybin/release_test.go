package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"debug/buildinfo"
	"debug/elf"
	"debug/macho"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func read(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func write(t *testing.T, name string, b []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, b, 0644); err != nil {
		t.Fatal(err)
	}
}

// Exercise the real release script with local tags, never the developer's git state.
func TestRelease(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Run("bash", func(t *testing.T) { testRelease(t, "scripts/build-release.sh") })
	}
	if _, err := exec.LookPath("pwsh"); err == nil || runtime.GOOS == "windows" {
		t.Run("pwsh", func(t *testing.T) { testRelease(t, "scripts/build-release.ps1") })
	}
}

func testRelease(t *testing.T, script string) {
	root := t.TempDir()
	for _, file := range []string{script, "go.mod", "internal/buildinfo/buildinfo.go"} {
		write(t, filepath.Join(root, file), read(t, filepath.Join("../..", file)))
	}
	write(t, filepath.Join(root, "cmd/ghc-proxy-go/main.go"), []byte(`package main
import "github.com/CapSOSkw/ghc-proxy-go/internal/buildinfo"
func main() { println(buildinfo.Version, buildinfo.Commit) }
`))
	run := func(wantErr, command string, args ...string) string {
		t.Helper()
		cmd := exec.Command(command, args...)
		cmd.Dir = root
		// Exclude automatic VCS metadata so only the -X flags can embed the SHA.
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-buildvcs=false", "CGO_ENABLED=1")
		out, err := cmd.CombinedOutput()
		if (err != nil) != (wantErr != "") || !strings.Contains(string(out), wantErr) {
			t.Fatalf("%s %v: expected error %q, got %v\n%s", command, args, wantErr, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("", "git", "init", "-q")
	run("", "git", "add", ".")
	run("", "git", "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "--no-gpg-sign", "-qm", "fixture")
	sha := run("", "git", "rev-parse", "HEAD")
	const version = "v1.8.7"
	build := func(wantErr string, testDir ...string) {
		t.Helper()
		if strings.HasSuffix(script, ".sh") {
			args := []string{script, version}
			if len(testDir) > 0 {
				args = []string{script, "--allow-dirty", version, testDir[0]}
			}
			run(wantErr, "bash", args...)
			return
		}
		args := []string{"-NoProfile", "-File", script, "-Version", version}
		if len(testDir) > 0 {
			args = append(args, "-AllowDirty", "-OutDir", testDir[0])
		}
		run(wantErr, "pwsh", args...)
	}
	build("Missing tag")
	run("", "git", "tag", "--no-sign", "v1.8.6")
	build("Missing tag")
	run("", "git", "tag", "--no-sign", version)
	dirty := filepath.Join(root, "untracked")
	write(t, dirty, nil)
	build("Dirty working tree")
	if err := os.Remove(dirty); err != nil {
		t.Fatal(err)
	}
	// A clean tag also appears in Go's module metadata, even without -X.
	unstamped := filepath.Join(t.TempDir(), "unstamped")
	cmd := exec.Command("go", "build", "-buildvcs=true", "-trimpath", "-ldflags=-s -w", "-o", unstamped, "./cmd/ghc-proxy-go")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=", "GOOS=darwin", "GOARCH=arm64", "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build without -X: %v\n%s", err, out)
	}
	build("")
	dir := filepath.Join(root, "dist")
	if err := verify(dir, version); err != nil {
		t.Fatal(err)
	}
	run("", "git", "tag", "-d", version)
	testDir := filepath.Join(t.TempDir(), "test release")
	build("", testDir)
	build("Output directory must be empty", testDir)
	if err := verify(testDir, ""); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"darwin_arm64.tar.gz", "windows_amd64.zip", "linux_amd64.tar.gz", "linux_arm64.tar.gz"} {
		name := filepath.Join(dir, "ghc-proxy-go_"+version+"_"+target)
		raw := read(t, name)
		bin, err := unpack(raw, strings.HasSuffix(target, ".zip"))
		if err != nil {
			t.Fatal(err)
		}
		info, err := buildinfo.Read(bytes.NewReader(bin))
		if err != nil {
			t.Fatal(err)
		}
		settings := map[string]string{}
		for _, s := range info.Settings {
			settings[s.Key] = s.Value
		}
		if settings["CGO_ENABLED"] != "0" || settings["-trimpath"] != "true" ||
			!bytes.Contains(bin, []byte(version)) || !bytes.Contains(bin, []byte(sha)) {
			t.Fatalf("%s: missing build flags or version/commit", target)
		}
		platform, _, _ := strings.Cut(target, ".")
		t.Run(platform, func(t *testing.T) { checkMutations(t, platform, version, bin) })
	}
	t.Run("manifest", func(t *testing.T) {
		file := filepath.Join(dir, manifest)
		sums := string(read(t, file))
		first, rest, _ := strings.Cut(sums, "\n")
		for name, invalid := range map[string]string{
			"missing":   rest,
			"duplicate": sums + first + "\n",
			"wrong":     strings.Repeat("0", 64) + sums[64:],
			"CRLF":      strings.ReplaceAll(sums, "\n", "\r\n"),
			"bare CR":   strings.TrimSuffix(sums, "\n") + "\r",
			"BOM":       "\ufeff" + sums,
		} {
			write(t, file, []byte(invalid))
			if err := verify(dir, version); err == nil {
				t.Errorf("accepted %s in manifest", name)
			}
		}
		write(t, file, []byte(sums))
	})
	repack := func(t *testing.T, mode int64, bin []byte, want string) {
		t.Helper()
		name := "ghc-proxy-go_" + version + "_darwin_arm64.tar.gz"
		file := filepath.Join(dir, name)
		orig := read(t, file)
		defer write(t, file, orig)
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		if err := tw.WriteHeader(&tar.Header{Name: "ghc-proxy-go", Mode: mode, Size: int64(len(bin))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(bin); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		write(t, file, buf.Bytes())
		sumFile := filepath.Join(dir, manifest)
		sums := read(t, sumFile)
		defer write(t, sumFile, sums)
		hash := func(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }
		write(t, sumFile, []byte(strings.Replace(string(sums), hash(orig), hash(buf.Bytes()), 1)))
		if err := verify(dir, version); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("expected %q after rehashing, got %v", want, err)
		}
	}
	t.Run("rehashed-non-executable", func(t *testing.T) {
		bin, err := unpack(read(t, filepath.Join(dir, "ghc-proxy-go_"+version+"_darwin_arm64.tar.gz")), false)
		if err != nil {
			t.Fatal(err)
		}
		repack(t, 0644, bin, "0755")
	})
	t.Run("tagged-without-X", func(t *testing.T) {
		bin := read(t, unstamped)
		info, err := buildinfo.Read(bytes.NewReader(bin))
		if err != nil || info.Main.Version != version {
			t.Fatalf("expected %s in module metadata, got %v (error %v)", version, info, err)
		}
		repack(t, 0755, bin, "embedded version")
	})
}

func TestOptionalLDFlags(t *testing.T) {
	settings := map[string]string{"GOOS": "linux", "GOARCH": "amd64", "CGO_ENABLED": "0", "-trimpath": "true"}
	const stamp = "-X github.com/CapSOSkw/ghc-proxy-go/internal/buildinfo.Version=v1.0.0"
	if err := checkSettings(settings, "linux_amd64", "v1.0.0"); err != nil {
		t.Fatal(err)
	}
	for flags, valid := range map[string]bool{
		"-s -w " + stamp + " -X main.Commit=test": true,
		"":                        false,
		"-X main.Version=v1.0.0":  false,
		stamp + "1":               false,
		stamp + " " + stamp + "1": false,
	} {
		settings["-ldflags"] = flags
		if err := checkSettings(settings, "linux_amd64", "v1.0.0"); (err == nil) != valid {
			t.Errorf("-ldflags %q: got %v", flags, err)
		}
	}
}

func TestHostUnstampedVersion(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	write(t, src, []byte(`package main
import "os"
var version = "dev"
func main() {
	if len(os.Args) == 2 && os.Args[1] == "version" { println(version); return }
	println("v1.0.0\x00")
}
`))
	exe := filepath.Join(dir, "fixture.exe")
	cmd := exec.Command("go", "build", "-trimpath", "-o", exe, src)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOFLAGS=", "GOWORK=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build host fixture: %v\n%s", err, out)
	}
	bin := read(t, exe)
	if !bytes.Contains(bin, []byte("v1.0.0\x00")) {
		t.Fatal("missing decoy version string")
	}
	if err := checkHostVersion(bin, "v1.0.0"); err == nil || !strings.Contains(err.Error(), "host version output") {
		t.Fatalf("expected rejection of unstamped %s/%s binary, got %v", runtime.GOOS, runtime.GOARCH, err)
	}
}

func checkMutations(t *testing.T, platform, version string, bin []byte) {
	reject := func(name string, offset int, replacement []byte) {
		t.Helper()
		bad := bytes.Clone(bin)
		copy(bad[offset:], replacement)
		if err := checkBinary(bad, platform, version); err == nil {
			t.Errorf("accepted %s", name)
		}
	}
	le := binary.LittleEndian
	goos, arch, _ := strings.Cut(platform, "_")
	for _, setting := range []string{"GOOS=" + goos, "GOARCH=" + arch, "CGO_ENABLED=0", "-trimpath=true"} {
		field := []byte("build\t" + setting + "\n")
		for _, pos := range []int{len("build\t"), len(field) - 2} {
			bad := bytes.Clone(field)
			bad[pos] = '1'
			// Go also embeds a copy for runtime/debug.ReadBuildInfo.
			if err := checkBinary(bytes.ReplaceAll(bin, field, bad), platform, version); err == nil {
				t.Errorf("accepted altered build setting %q", bad)
			}
		}
	}
	switch platform {
	case "darwin_arm64":
		reject("wrong magic", 0, []byte{0})
		reject("wrong CPU", 4, []byte{7})
		reject("non-executable", 12, []byte{1})
		lib := bytes.Index(bin, []byte("/usr/lib/libSystem"))
		if lib < 0 {
			t.Fatal("no libSystem dependency in fixture")
		}
		reject("external dylib", lib, []byte("/tmp"))
		reject("unclean system path", lib, []byte("/usr/lib/../"))
		// The Mach-O 64 header is followed by ncmds variable-length load commands.
		off := 32
		for range le.Uint32(bin[16:]) {
			if le.Uint32(bin[off:]) == 0x1d {
				reject("missing LC_CODE_SIGNATURE", off, []byte{0})
				reject("empty signature", off+12, make([]byte, 4))
				reject("truncated SuperBlob header", off+12, le.AppendUint32(nil, 11))
				reject("wrong SuperBlob magic", int(le.Uint32(bin[off+8:])), []byte{0})
				return
			}
			off += int(le.Uint32(bin[off+4:]))
		}
		t.Fatal("no LC_CODE_SIGNATURE in fixture")
	case "windows_amd64":
		pe := int(le.Uint32(bin[0x3c:]))
		reject("wrong machine", pe+4, []byte{0})
		reject("GUI subsystem", pe+24+68, []byte{2})
	case "linux_amd64", "linux_arm64":
		reject("FreeBSD OSABI", elf.EI_OSABI, []byte{byte(elf.ELFOSABI_FREEBSD)})
		for _, abi := range []elf.OSABI{elf.ELFOSABI_NONE, elf.ELFOSABI_LINUX} {
			bin[elf.EI_OSABI] = byte(abi)
			if err := checkBinary(bin, platform, version); err != nil {
				t.Errorf("rejected %s: %v", abi, err)
			}
		}
		reject("wrong architecture", 18, []byte{0})
		reject("dynamic ELF", int(le.Uint64(bin[32:])), []byte{3}) // PT_INTERP
	}
}

func TestMachOByteOrderAndImports(t *testing.T) {
	// Encode all fields consistently so the big-endian control remains parseable.
	fixture := func(order binary.AppendByteOrder, dylib uint32) *bytes.Reader {
		var b bytes.Buffer
		for _, word := range []uint32{
			macho.Magic64, uint32(macho.CpuArm64), 0, uint32(macho.TypeExec), 2, 64, 0, 0,
			dylib, 48, 24, 0, 0, 0,
		} {
			b.Write(order.AppendUint32(nil, word))
		}
		var path [24]byte
		copy(path[:], "/usr/lib/libSystem.B")
		b.Write(path[:])
		for _, word := range []uint32{0x1d, 16, 96, 12} {
			b.Write(order.AppendUint32(nil, word))
		}
		b.Write([]byte{0xfa, 0xde, 0x0c, 0xc0, 0, 0, 0, 12, 0, 0, 0, 0})
		return bytes.NewReader(b.Bytes())
	}
	const load = uint32(macho.LoadCmdDylib)
	if err := checkMachO(fixture(binary.LittleEndian, load)); err != nil {
		t.Fatal(err)
	}
	if err := checkMachO(fixture(binary.BigEndian, load)); err == nil {
		t.Error("accepted big-endian ARM64")
	}
	if err := checkMachO(fixture(binary.LittleEndian, 0)); err == nil {
		t.Error("accepted Mach-O without imported libraries")
	}
}

func TestReleaseRunbook(t *testing.T) {
	doc := string(read(t, "../../docs/RELEASE.md"))
	_, steps, ok := strings.Cut(doc, "## 正式发布")
	if !ok || strings.Contains(steps, "-AllowDirty") {
		t.Fatal("missing formal release steps or found test override there")
	}
	for _, step := range []string{
		"T 集成测试", "独立审查", "item 467 e5198", "scripts/Test-OperatorGate.ps1", "原始来源",
		"git switch main", "scripts/check.ps1", "git tag v0.1.0", "scripts/build-release.ps1 -Version v0.1.0",
		"go run ./tools/verifybin -version v0.1.0 dist", "not verified; waiting for Keyuan's manual test",
		"gh release create v0.1.0", "--notes-file", "gh release download v0.1.0", "Get-FileHash dist/SHA256SUMS.txt",
		"go run ./tools/verifybin -version v0.1.0 $download", "## 回滚", "gh release delete v0.1.0 --yes --cleanup-tag",
		"gh release create", "git push origin :refs/tags/vX.Y.Z",
		"git revert -m 1", "补丁版本", "不改写",
	} {
		_, steps, ok = strings.Cut(steps, step)
		if !ok {
			t.Fatalf("missing or out-of-order runbook step %q", step)
		}
	}
}
