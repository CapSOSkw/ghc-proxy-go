package main

import (
	"bytes"
	"debug/buildinfo"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"encoding/binary"
	"fmt"
	"path"
	"strings"
)

func checkBinary(bin []byte, platform, version string) error {
	r := bytes.NewReader(bin)
	switch platform {
	case "darwin_arm64":
		if err := checkMachO(r); err != nil {
			return err
		}
	case "windows_amd64":
		f, err := pe.NewFile(r)
		if err != nil {
			return err
		}
		h, ok := f.OptionalHeader.(*pe.OptionalHeader64)
		if f.Machine != pe.IMAGE_FILE_MACHINE_AMD64 || !ok || h.Subsystem != pe.IMAGE_SUBSYSTEM_WINDOWS_CUI ||
			f.Characteristics&(pe.IMAGE_FILE_EXECUTABLE_IMAGE|pe.IMAGE_FILE_DLL) != pe.IMAGE_FILE_EXECUTABLE_IMAGE {
			return fmt.Errorf("expected PE AMD64 console executable")
		}
		fmt.Println("PE AMD64 console executable")
	case "linux_amd64", "linux_arm64":
		f, err := elf.NewFile(r)
		if err != nil {
			return err
		}
		want := elf.EM_X86_64
		if platform == "linux_arm64" {
			want = elf.EM_AARCH64
		}
		if f.Machine != want || f.Type != elf.ET_EXEC || f.Class != elf.ELFCLASS64 || f.Data != elf.ELFDATA2LSB {
			return fmt.Errorf("expected 64-bit little-endian ELF executable for %s", want)
		}
		if f.OSABI != elf.ELFOSABI_NONE && f.OSABI != elf.ELFOSABI_LINUX {
			return fmt.Errorf("unexpected ELF OSABI %s", f.OSABI)
		}
		for _, p := range f.Progs {
			if p.Type == elf.PT_INTERP || p.Type == elf.PT_DYNAMIC {
				return fmt.Errorf("expected static ELF, found %s", p.Type)
			}
		}
		if f.SectionByType(elf.SHT_DYNAMIC) != nil {
			return fmt.Errorf("unexpected ELF dynamic section")
		}
		fmt.Printf("ELF %s static\n", f.Machine)
	default:
		return fmt.Errorf("unknown platform %q", platform)
	}
	info, err := buildinfo.Read(r)
	if err != nil {
		return fmt.Errorf("read Go build info: %w", err)
	}
	settings := make(map[string]string)
	for _, s := range info.Settings {
		settings[s.Key] = s.Value
	}
	if err := checkSettings(settings, platform, version); err != nil {
		return err
	}
	// Go's linker NUL-terminates -X values. A Git tag in module metadata alone must not count.
	if !bytes.Contains(bin, []byte(version+"\x00")) {
		return fmt.Errorf("missing embedded version %s", version)
	}
	return nil
}

func checkSettings(settings map[string]string, platform, version string) error {
	goos, arch, _ := strings.Cut(platform, "_")
	for key, want := range map[string]string{"GOOS": goos, "GOARCH": arch, "CGO_ENABLED": "0", "-trimpath": "true"} {
		if settings[key] != want {
			return fmt.Errorf("expected %s=%s, got %q", key, want, settings[key])
		}
	}
	// Go 1.27 omits -ldflags from build info when -trimpath is set.
	if flags, ok := settings["-ldflags"]; ok {
		const key = "github.com/CapSOSkw/ghc-proxy-go/internal/buildinfo.Version="
		args := strings.Fields(flags)
		found := false
		for i, arg := range args {
			if arg == "-X" && i+1 < len(args) && strings.HasPrefix(args[i+1], key) {
				found = args[i+1] == key+version
			}
		}
		if !found {
			return fmt.Errorf("expected -ldflags to set -X %s%s", key, version)
		}
	}
	return nil
}

func checkMachO(r *bytes.Reader) error {
	f, err := macho.NewFile(r)
	if err != nil {
		return err
	}
	if f.Magic != macho.Magic64 || f.Cpu != macho.CpuArm64 || f.Type != macho.TypeExec || f.ByteOrder != binary.LittleEndian {
		return fmt.Errorf("expected little-endian Mach-O 64-bit ARM64 executable")
	}
	signed := false
	var libs []string
	for _, load := range f.Loads {
		raw := load.Raw()
		switch f.ByteOrder.Uint32(raw) {
		case 0x1d: // LC_CODE_SIGNATURE
			if len(raw) != 16 {
				return fmt.Errorf("invalid LC_CODE_SIGNATURE")
			}
			offset := int64(f.ByteOrder.Uint32(raw[8:]))
			size := int64(f.ByteOrder.Uint32(raw[12:]))
			var magic [4]byte
			if size < 12 || offset+size > r.Size() { // SuperBlob header: magic, length, count
				return fmt.Errorf("invalid LC_CODE_SIGNATURE range")
			}
			// The signature blob uses network byte order even on ARM64.
			if _, err := r.ReadAt(magic[:], offset); err != nil || binary.BigEndian.Uint32(magic[:]) != 0xfade0cc0 {
				return fmt.Errorf("invalid LC_CODE_SIGNATURE SuperBlob magic")
			}
			signed = true
		case 0x80000018, 0x8000001f, 0x20, 0x80000023:
			// debug/macho only decodes LC_LOAD_DYLIB. Go builds need no weak, re-export, lazy or upward loads.
			return fmt.Errorf("unexpected dylib load command %#x", f.ByteOrder.Uint32(raw))
		}
		if d, ok := load.(*macho.Dylib); ok {
			if path.Clean(d.Name) != d.Name || !(strings.HasPrefix(d.Name, "/usr/lib/") || strings.HasPrefix(d.Name, "/System/Library/")) {
				return fmt.Errorf("non-system dependency %q", d.Name)
			}
			libs = append(libs, d.Name)
		}
	}
	if !signed {
		return fmt.Errorf("missing LC_CODE_SIGNATURE")
	}
	if len(libs) == 0 {
		return fmt.Errorf("missing Mach-O library imports")
	}
	fmt.Printf("Mach-O magic=%#x cpu=%s MH_EXECUTE LC_CODE_SIGNATURE=true libraries=%v\n", f.Magic, f.Cpu, libs)
	return nil
}
