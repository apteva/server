package main

import (
	"bytes"
	"context"
	"debug/macho"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sdk "github.com/apteva/app-sdk"
)

func TestManagedRuntimeMacPreflight(t *testing.T) {
	s, m, f, p := packageTestSetup(t, "mac-provider")
	p.Package = nil
	manifest := hostProfileManifest("video-codecs")
	manifest.Runtime.Kind = "source"
	manifest.Runtime.Source = &sdk.SourceSpec{Repo: "github.com/example/app", Ref: "v1.0.0"}
	info := sdk.RuntimeTargetInfo{
		Platform: "darwin-arm64", Formats: []string{"binary"},
		Checks: []sdk.RuntimeTargetCheck{
			{Name: "launchd", Status: "passed"}, {Name: "gateway", Status: "passed"},
			{Name: "capacity", Status: "passed"}, {Name: "deployment", Status: "passed"},
		},
		HostProfiles: map[string]string{"video-codecs": "present", "unrelated": "present"},
	}
	f.mu.Lock()
	f.target = &info
	f.mu.Unlock()
	reg, _ := m.registration(p.Backend)
	if err := m.registerBackend(reg); err != nil {
		t.Fatal(err)
	}
	check := func() []runtimeCompatibilityCheck {
		_, checks := m.preflight(context.Background(), 0, "", manifest, p)
		return checks
	}
	checks := check()
	if err := firstRuntimeBlock(checks); err != nil {
		t.Fatalf("%v: %+v", err, checks)
	}
	requireRuntimeCheck(t, checks, "target_launchd", "passed")
	profiles := checks[len(checks)-1].HostProfiles
	if len(profiles) != 1 || profiles["video-codecs"] != "present" {
		t.Fatalf("unexpected dependency disclosure: %v", profiles)
	}
	f.mu.Lock()
	delete(info.HostProfiles, "video-codecs")
	f.mu.Unlock()
	requireRuntimeCheck(t, check(), "host_setup_required", "blocked")
	f.mu.Lock()
	info.Checks[0].Status = "unknown"
	info.Checks[2].Status = "blocked"
	f.mu.Unlock()
	checks = check()
	requireRuntimeCheck(t, checks, "target_launchd_unknown", "unknown")
	requireRuntimeCheck(t, checks, "target_capacity_blocked", "blocked")
	requireRuntimeCheck(t, checks, "target_gateway", "passed")
	if firstRuntimeBlock(checks) == nil {
		t.Fatal("unverified target accepted")
	}
	id := packageTestInstall(t, s, packageTestSource(t))
	op, err := m.begin(id, "prepare", "blocked-target", p, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := waitPackageOperation(t, m, op); got.Status != "failed" || !strings.Contains(got.Error, "launchd") {
		t.Fatalf("unverified service manager should have stopped preparation, got %s: %s", got.Status, got.Error)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.uploads != 0 || f.validations != 0 {
		t.Fatal("blocked preflight staged a package")
	}
}

func TestRuntimeMacCompatibility(t *testing.T) {
	caps := runtimeBackendCaps{Platforms: []string{"darwin-arm64", "linux-arm64"}, Formats: []string{"binary"}, RuntimeKinds: []string{"source"}}
	reg := runtimeBackendRegistration{Caps: caps, PackageDelivery: &runtimePackageDeliveryCaps{Protocol: runtimePackageProtocol, Formats: []string{"binary"}, VerifiedArchives: true}}
	target := sdk.RuntimeTargetInfo{HostKey: "sample", Platform: "darwin-arm64", Formats: []string{"binary"}}
	manifest := sdk.Manifest{Runtime: sdk.Runtime{Kind: "source", Artifacts: map[string]sdk.BundleSpec{"linux-arm64": {}}}}
	placement := runtimePlacement{Package: &runtimePackageSpec{Platform: "darwin-arm64"}}
	if runtimeReleaseTargetCompatibility(manifest, placement, reg, nil) == nil {
		t.Fatal("accepted explicit Mac without inspection")
	}
	if runtimeReleaseTargetCompatibility(manifest, placement, reg, &target) == nil {
		t.Fatal("accepted Mac without host checks")
	}
	target.Checks = []sdk.RuntimeTargetCheck{{Name: "service_manager", Status: "passed"}, {Name: "capacity", Status: "passed"}, {Name: "gateway", Status: "passed"}}
	if runtimeReleaseTargetCompatibility(manifest, placement, reg, &target) == nil {
		t.Fatal("accepted Linux-only release")
	}
	manifest.Runtime.Artifacts["darwin-arm64"] = sdk.BundleSpec{}
	if err := runtimeReleaseTargetCompatibility(manifest, placement, reg, &target); err != nil {
		t.Fatal(err)
	}
	target.ABI = "gnu"
	if validateRuntimeTargetInfo(target, caps) == nil {
		t.Fatal("accepted Linux ABI on Mac")
	}
	target.ABI = ""
	for _, name := range []string{"systemd", "capacity", "arbitrary_text"} {
		bad := target
		bad.Checks = append(bad.Checks, sdk.RuntimeTargetCheck{Name: name, Status: "passed"})
		if validateRuntimeTargetInfo(bad, caps) == nil {
			t.Fatalf("invalid check accepted: %s", name)
		}
	}
	file := filepath.Join(t.TempDir(), "fake-app")
	if err := os.WriteFile(file, []byte("not a Mach-O"), 0600); err != nil {
		t.Fatal(err)
	}
	if checkRuntimeMachO(file, "arm64") == nil {
		t.Fatal("accepted invalid program")
	}
}

// Mutate disposable copies of the actual compiler output, never the sealed package.
func checkInvalidMacVariants(t *testing.T, filename, platform string) {
	t.Helper()
	data, err := os.ReadFile(filename)
	if err != nil {
		t.Fatal(err)
	}
	binary, err := macho.NewFile(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	_, arch, _ := runtimePackagePlatform(platform)
	invalid := filepath.Join(t.TempDir(), "app")
	reject := func(contents []byte, reason string) {
		t.Helper()
		if err := os.WriteFile(invalid, contents, 0600); err != nil {
			t.Fatal(err)
		}
		if err := checkRuntimeMachO(invalid, arch); err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatalf("expected rejection for %s, got %v", reason, err)
		}
	}
	for _, load := range binary.Loads {
		raw := load.Raw()
		switch binary.ByteOrder.Uint32(raw) {
		case 0x24, 0x32:
			other := bytes.Clone(raw)
			binary.ByteOrder.PutUint32(other, 0x25) // LC_VERSION_MIN_IPHONEOS
			reject(bytes.Replace(data, raw, other, 1), "not macOS")
		case 0xc: // LC_LOAD_DYLIB
			other := bytes.Clone(raw)
			off := binary.ByteOrder.Uint32(raw[8:])
			copy(other[off:], "/tmp/")
			reject(bytes.Replace(data, raw, other, 1), "non-system library")
		}
	}
}
