package main

import (
	"bytes"
	"debug/macho"
	"encoding/binary"
	"fmt"
	"os"
	"path"
	"strings"
)

// Each archive is for one platform. Inspect it without executing it or
// relying on a host toolchain (the controller may itself run on Linux).
func checkRuntimeMachO(filename, arch string) error {
	file, err := os.Open(filename)
	if err != nil {
		return err
	}
	defer file.Close()
	stat, err := file.Stat()
	if err != nil {
		return err
	}
	if !stat.Mode().IsRegular() || stat.Size() > runtimePackageFileLimit {
		return fmt.Errorf("invalid Mach-O executable size or type")
	}
	f, err := macho.NewFile(file)
	if err != nil {
		return fmt.Errorf("expected a single-architecture Mach-O executable: %w", err)
	}
	var want macho.Cpu
	switch arch {
	case "arm64":
		want = macho.CpuArm64
	case "amd64":
		want = macho.CpuAmd64
	default:
		return fmt.Errorf("unsupported macOS architecture")
	}
	if f.Magic != macho.Magic64 || f.ByteOrder != binary.LittleEndian || f.Type != macho.TypeExec || f.Cpu != want {
		return fmt.Errorf("Mach-O executable does not match darwin-%s", arch)
	}
	text := f.Section("__text")
	if text == nil || text.Seg != "__TEXT" || text.Size == 0 || uint64(text.Offset) >= uint64(stat.Size()) || text.Size > uint64(stat.Size())-uint64(text.Offset) {
		return fmt.Errorf("invalid Mach-O executable text section")
	}
	// arm64 iOS binaries share the CPU and container with macOS binaries.
	const (
		versionMinMacOS = 0x24
		buildVersion    = 0x32
		platformMacOS   = 1
	)
	macOS := false
	for _, load := range f.Loads {
		raw := load.Raw()
		switch f.ByteOrder.Uint32(raw) {
		case versionMinMacOS:
			if len(raw) < 16 {
				return fmt.Errorf("invalid macOS version command")
			}
			macOS = true
		case buildVersion:
			if len(raw) < 24 || f.ByteOrder.Uint32(raw[8:]) != platformMacOS {
				return fmt.Errorf("Mach-O build platform is not macOS")
			}
			macOS = true
		case 0x25, 0x2f, 0x30: // LC_VERSION_MIN_IPHONEOS, TVOS, WATCHOS
			return fmt.Errorf("Mach-O build platform is not macOS")
		}
		// debug/macho only decodes ordinary LC_LOAD_DYLIB imports.
		// Apply the same restrictions to weak, re-exported, lazy and
		// upward imports. Paths such as @rpath cannot be verified remotely.
		switch f.ByteOrder.Uint32(raw) {
		case 0xc, 0x80000018, 0x8000001f, 0x20, 0x80000023:
			if len(raw) < 24 {
				return fmt.Errorf("invalid Mach-O library command")
			}
			off := f.ByteOrder.Uint32(raw[8:])
			if off < 24 || off >= uint32(len(raw)) {
				return fmt.Errorf("invalid Mach-O library offset")
			}
			name, _, terminated := bytes.Cut(raw[off:], []byte{0})
			lib := string(name)
			if !terminated || path.Clean(lib) != lib || !(strings.HasPrefix(lib, "/usr/lib/") || strings.HasPrefix(lib, "/System/Library/")) {
				return fmt.Errorf("Mach-O requires a non-system library that cannot be verified")
			}
		}
	}
	if !macOS {
		return fmt.Errorf("Mach-O executable has no macOS platform declaration")
	}
	return nil
}
