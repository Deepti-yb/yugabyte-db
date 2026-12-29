// Copyright (c) YugabyteDB, Inc.

package task

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"io/fs"
	pb "node-agent/generated/service"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

const (
	testOtelManifestVersion = "0.165.1-1-fips"
	testOtelReportedVersion = "0.165.1-1"
	testOtelPackage         = "otelcol-unified_0.165.1-1-fips_linux_amd64.tar.gz"
)

// skipWithoutGnuMvT skips on hosts like macOS, whose mv has no -T. Nodes run GNU coreutils.
func skipWithoutGnuMvT(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "a")
	if err := os.WriteFile(src, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("mv", "-fT", src, filepath.Join(dir, "b")).Run(); err != nil {
		t.Skip("mv -T is not supported on this host")
	}
}

// newReleaseTestHandler returns a handler for pkgName with the test manifest, and the
// otel-collector dir.
func newReleaseTestHandler(t *testing.T, pkgName string) (*InstallOtelCollector, string) {
	t.Helper()
	skipWithoutGnuMvT(t)
	currentUser, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(t.TempDir(), "manifest.yml")
	content := "schema_version: 1\nbinaries:\n  otelcol:\n" +
		"    version: " + testOtelManifestVersion + "\n" +
		"    reported_version: " + testOtelReportedVersion + "\n" +
		"    packages:\n" +
		"      linux-amd64: " + testOtelPackage + "\n" +
		"      linux-arm64: otelcol-unified_0.165.1-1-fips_linux_arm64.tar.gz\n"
	if err := os.WriteFile(manifest, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	oldPath := otelCollectorManifestPath
	otelCollectorManifestPath = func() string { return manifest }
	t.Cleanup(func() { otelCollectorManifestPath = oldPath })
	ybHome := t.TempDir()
	handler := NewInstallOtelCollectorHandler(&pb.InstallOtelCollectorInput{
		YbHomeDir:          ybHome,
		RemoteTmp:          t.TempDir(),
		OtelColPackagePath: "/opt/yugabyte/" + pkgName,
		MountPoints:        []string{t.TempDir()},
		StopRootCollector:  true,
	}, currentUser.Username)
	return handler, otelCollectorDir(ybHome)
}

// fakeOtelBinary is a shell script that prints version for --version, or fails if version
// is empty. The content tells copies apart.
func fakeOtelBinary(version string) string {
	if version == "" {
		return "#!/bin/sh\nexit 1\n"
	}
	return "#!/bin/sh\necho \"otelcol-contrib version " + version + "\"\n"
}

func writeTestFile(t *testing.T, path, content string, mode fs.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

// stageTestPackage puts what the setup steps unpack into the staging dir.
func stageTestPackage(t *testing.T, root, version string) {
	t.Helper()
	staging := filepath.Join(root, "releases", otelCollectorStagingDir)
	writeTestFile(t, filepath.Join(staging, otelCollectorInstalledBinary),
		fakeOtelBinary(version), 0o755)
}

// writeFlatCollector creates the layout of an install before the versioned layout.
func writeFlatCollector(t *testing.T, root, version string) {
	t.Helper()
	writeTestFile(t, filepath.Join(root, otelCollectorInstalledBinary),
		fakeOtelBinary(version), 0o755)
	writeTestFile(t, filepath.Join(root, otelCollectorConfigName), "flat config", 0o644)
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func wantLink(t *testing.T, root, name, version string) {
	t.Helper()
	target, err := os.Readlink(filepath.Join(root, name))
	if version == "" {
		if !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("want no %s, got %q (err %v)", name, target, err)
		}
		return
	}
	if err != nil || target != filepath.Join("releases", version) {
		t.Fatalf("want %s -> releases/%s, got %q (err %v)", name, version, target, err)
	}
}

func wantFileContent(t *testing.T, path, want string) {
	t.Helper()
	if got := readTestFile(t, path); got != want {
		t.Fatalf("%s: got %q, want %q", path, got, want)
	}
}

func wantNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("want no %s, got err %v", path, err)
	}
}

// A new node gets the package as releases/<manifest version> with pkg pointing at it.
func TestPrepareOtelCollectorReleaseNewNode(t *testing.T) {
	handler, root := newReleaseTestHandler(t, testOtelPackage)
	stageTestPackage(t, root, testOtelReportedVersion)
	release, err := handler.prepareOtelCollectorRelease(context.Background(),
		handler.param.GetYbHomeDir())
	if err != nil {
		t.Fatal(err)
	}
	if release.version != testOtelManifestVersion {
		t.Fatalf("want version %s, got %+v", testOtelManifestVersion, release)
	}
	wantLink(t, root, "pkg", testOtelManifestVersion)
	wantLink(t, root, "prev", "")
	wantNotExist(t, filepath.Join(root, "releases", otelCollectorStagingDir))
	wantNotExist(t, filepath.Join(release.dir, otelCollectorConfigName))
}

// A flat node that runs the package build keeps its config with the package binary.
func TestPrepareOtelCollectorReleaseFlatSameVersion(t *testing.T) {
	handler, root := newReleaseTestHandler(t, testOtelPackage)
	// The flat binary prints the reported version, which maps to the manifest version.
	writeFlatCollector(t, root, testOtelReportedVersion)
	stageTestPackage(t, root, testOtelReportedVersion)
	if _, err := handler.prepareOtelCollectorRelease(context.Background(),
		handler.param.GetYbHomeDir()); err != nil {
		t.Fatal(err)
	}
	wantLink(t, root, "pkg", testOtelManifestVersion)
	wantLink(t, root, "prev", "")
	wantNotExist(t, filepath.Join(root, "releases", testOtelReportedVersion))
	wantFileContent(t, filepath.Join(root, "pkg", otelCollectorConfigName), "flat config")
	// The unit can still run the flat files until the swap.
	readTestFile(t, filepath.Join(root, otelCollectorInstalledBinary))
}

// A flat build with the same reported version but other bytes, such as non-FIPS, keeps its
// own label, so it stays the rollback target.
func TestPrepareOtelCollectorReleaseFlatOtherBuild(t *testing.T) {
	handler, root := newReleaseTestHandler(t, testOtelPackage)
	writeFlatCollector(t, root, testOtelReportedVersion)
	writeTestFile(t, filepath.Join(root, "releases", otelCollectorStagingDir,
		otelCollectorInstalledBinary), fakeOtelBinary(testOtelReportedVersion)+"# fips\n", 0o755)
	release, err := handler.prepareOtelCollectorRelease(context.Background(),
		handler.param.GetYbHomeDir())
	if err != nil {
		t.Fatal(err)
	}
	wantLink(t, root, "pkg", testOtelReportedVersion)
	wantFileContent(t, filepath.Join(root, "pkg", otelCollectorInstalledBinary),
		fakeOtelBinary(testOtelReportedVersion))
	if release.version != testOtelManifestVersion {
		t.Fatalf("want version %s, got %s", testOtelManifestVersion, release.version)
	}
}

// A flat node with another version gets it as releases/<flat version>, which becomes prev.
// This runs the setup steps too, from a real package.
func TestPrepareOtelCollectorReleaseFlatOtherVersion(t *testing.T) {
	handler, root := newReleaseTestHandler(t, testOtelPackage)
	ybHome := handler.param.GetYbHomeDir()
	writeFlatCollector(t, root, "0.145.0")
	writeTestPackage(t, filepath.Join(handler.param.GetRemoteTmp(), testOtelPackage),
		fakeOtelBinary(testOtelReportedVersion))
	ctx := context.Background()
	if err := handler.execOtelCollectorSetupSteps(ctx, ybHome); err != nil {
		t.Fatal(err)
	}
	release, err := handler.prepareOtelCollectorRelease(ctx, ybHome)
	if err != nil {
		t.Fatal(err)
	}
	wantLink(t, root, "pkg", "0.145.0")
	flatRelease := filepath.Join(root, "releases", "0.145.0")
	wantFileContent(t, filepath.Join(flatRelease, otelCollectorInstalledBinary),
		fakeOtelBinary("0.145.0"))
	wantFileContent(t, filepath.Join(flatRelease, otelCollectorConfigName), "flat config")
	wantFileContent(t, filepath.Join(release.dir, otelCollectorInstalledBinary),
		fakeOtelBinary(testOtelReportedVersion))
	if err := release.layout.Activate(ctx, release.version); err != nil {
		t.Fatal(err)
	}
	wantLink(t, root, "pkg", testOtelManifestVersion)
	wantLink(t, root, "prev", "0.145.0")
	wantNotExist(t, filepath.Join(root, "releases", otelCollectorFlatStagingDir))
	wantNotExist(t, filepath.Join(handler.param.GetRemoteTmp(), testOtelPackage))
}

// An install on a migrated node with the same version keeps the release config and pkg, and
// puts in the new binary.
func TestPrepareOtelCollectorReleaseSecondRun(t *testing.T) {
	handler, root := newReleaseTestHandler(t, testOtelPackage)
	ctx := context.Background()
	ybHome := handler.param.GetYbHomeDir()
	stageTestPackage(t, root, testOtelReportedVersion)
	first, err := handler.prepareOtelCollectorRelease(ctx, ybHome)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(first.dir, otelCollectorConfigName), "live config", 0o644)
	rebuilt := fakeOtelBinary(testOtelReportedVersion) + "# rebuilt\n"
	writeTestFile(t, filepath.Join(root, "releases", otelCollectorStagingDir,
		otelCollectorInstalledBinary), rebuilt, 0o755)
	second, err := handler.prepareOtelCollectorRelease(ctx, ybHome)
	if err != nil {
		t.Fatal(err)
	}
	if second.dir != first.dir {
		t.Fatalf("want the same release, got %+v", second)
	}
	wantFileContent(t, filepath.Join(root, "pkg", otelCollectorInstalledBinary), rebuilt)
	wantFileContent(t, filepath.Join(root, "pkg", otelCollectorConfigName), "live config")
	wantLink(t, root, "prev", "")
	wantNotExist(t, filepath.Join(root, "releases", otelCollectorStagingDir))
}

// If the flat version cannot be read or is not a valid label, the install goes on with the flat
// config and no prev.
func TestPrepareOtelCollectorReleaseFlatVersionFails(t *testing.T) {
	for name, script := range map[string]string{
		"fails":           fakeOtelBinary(""),
		"prints nothing":  "#!/bin/sh\necho\n",
		"invalid version": "#!/bin/sh\necho 'otelcol-contrib version (dev)'\n",
	} {
		t.Run(name, func(t *testing.T) {
			handler, root := newReleaseTestHandler(t, testOtelPackage)
			writeFlatCollector(t, root, testOtelReportedVersion)
			writeTestFile(t, filepath.Join(root, otelCollectorInstalledBinary), script, 0o755)
			stageTestPackage(t, root, testOtelReportedVersion)
			if _, err := handler.prepareOtelCollectorRelease(context.Background(),
				handler.param.GetYbHomeDir()); err != nil {
				t.Fatal(err)
			}
			wantLink(t, root, "pkg", testOtelManifestVersion)
			wantLink(t, root, "prev", "")
			wantFileContent(t, filepath.Join(root, "pkg", otelCollectorConfigName), "flat config")
			if out := handler.logOut.String(); !strings.Contains(out, "not kept") {
				t.Fatalf("want a rollback warning, got %q", out)
			}
		})
	}
}

// Flat files that a root unit kept after the migration are not migrated again.
func TestPrepareOtelCollectorReleaseMigratedWithFlatFiles(t *testing.T) {
	handler, root := newReleaseTestHandler(t, testOtelPackage)
	ctx := context.Background()
	ybHome := handler.param.GetYbHomeDir()
	stageTestPackage(t, root, testOtelReportedVersion)
	if _, err := handler.prepareOtelCollectorRelease(ctx, ybHome); err != nil {
		t.Fatal(err)
	}
	writeFlatCollector(t, root, "0.145.0")
	stageTestPackage(t, root, testOtelReportedVersion)
	if _, err := handler.prepareOtelCollectorRelease(ctx, ybHome); err != nil {
		t.Fatal(err)
	}
	wantLink(t, root, "pkg", testOtelManifestVersion)
	wantLink(t, root, "prev", "")
	wantNotExist(t, filepath.Join(root, "releases", "0.145.0"))
}

// A package that the manifest does not list gets the version that its binary prints, without
// the manifest suffix.
func TestPrepareOtelCollectorReleasePackageNotInManifest(t *testing.T) {
	handler, root := newReleaseTestHandler(t, "otelcol-unified_0.165.1-1_linux_amd64.tar.gz")
	stageTestPackage(t, root, testOtelReportedVersion)
	release, err := handler.prepareOtelCollectorRelease(context.Background(),
		handler.param.GetYbHomeDir())
	if err != nil {
		t.Fatal(err)
	}
	if release.version != testOtelReportedVersion {
		t.Fatalf("want version %s, got %s", testOtelReportedVersion, release.version)
	}
	wantLink(t, root, "pkg", testOtelReportedVersion)
}

// A root unit that may still run gets the new files at the flat paths. Else they go.
func TestSyncFlatOtelCollector(t *testing.T) {
	for _, tc := range []struct {
		name       string
		rootMayRun bool
		flat       bool
	}{
		{name: "root may run", rootMayRun: true, flat: true},
		{name: "root stopped", flat: true},
		{name: "no flat files", rootMayRun: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler, root := newReleaseTestHandler(t, testOtelPackage)
			if tc.flat {
				writeFlatCollector(t, root, "0.145.0")
			}
			releaseDir := filepath.Join(root, "releases", testOtelManifestVersion)
			writeTestFile(t, filepath.Join(releaseDir, otelCollectorInstalledBinary),
				"new binary", 0o755)
			writeTestFile(t, filepath.Join(releaseDir, otelCollectorConfigName), "new config",
				0o644)
			handler.syncFlatOtelCollector(context.Background(), handler.param.GetYbHomeDir(),
				releaseDir, tc.rootMayRun)
			flatBinary := filepath.Join(root, otelCollectorInstalledBinary)
			flatConfig := filepath.Join(root, otelCollectorConfigName)
			if !tc.flat || !tc.rootMayRun {
				wantNotExist(t, flatBinary)
				wantNotExist(t, flatConfig)
				return
			}
			wantFileContent(t, flatBinary, "new binary")
			wantFileContent(t, flatConfig, "new config")
			wantNotExist(t, flatBinary+".tmp")
		})
	}
}

// writeTestPackage writes a tar.gz that holds the collector under its package name.
func writeTestPackage(t *testing.T, path, binary string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{Name: otelCollectorPackagedBinary, Mode: 0o755, Size: int64(len(binary))}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(binary)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
}
