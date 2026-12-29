// Copyright (c) YugabyteDB, Inc.

package task

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"node-agent/app/binlayout"
	"node-agent/app/managedbinary"
	"node-agent/app/task/module"
	"node-agent/util"
	"os"
	"path/filepath"
	"strings"
)

const (
	otelCollectorManifestName = "otelcol"
	otelCollectorConfigName   = "config.yml"
	// The package is unpacked here and renamed to releases/<version>, so a partly unpacked
	// package never looks like a release. binlayout leaves dot-named dirs alone.
	otelCollectorStagingDir     = ".staging"
	otelCollectorFlatStagingDir = ".staging-flat"
)

// otelCollectorManifestPath is a var so that tests can use their own manifest.
var otelCollectorManifestPath = func() string {
	return filepath.Join(util.ScriptsDir(), "ynp", "manifest.yml")
}

func otelCollectorDir(ybHome string) string {
	return filepath.Join(ybHome, "otel-collector")
}

// otelCollectorRelease is the version that an install activates.
type otelCollectorRelease struct {
	layout  *binlayout.Layout
	version string
	dir     string
}

// prepareOtelCollectorRelease makes releases/<version> from the unpacked package. On a flat
// node it first moves the running version into the layout, so the first swap can roll back.
func (h *InstallOtelCollector) prepareOtelCollectorRelease(
	ctx context.Context,
	ybHome string,
) (*otelCollectorRelease, error) {
	root := otelCollectorDir(ybHome)
	layout := binlayout.New(root, h.username, h.logOut)
	staging := filepath.Join(root, "releases", otelCollectorStagingDir)
	manifest := otelCollectorManifest(ctx)
	version, err := h.otelCollectorPackageVersion(ctx, manifest, staging)
	if err != nil {
		return nil, err
	}
	flat, err := isFlatOtelCollector(layout, root)
	if err != nil {
		return nil, err
	}
	// The live config goes with the flat version, so a restart before the config swap uses it.
	stagingConfig := ""
	if flat {
		flatBinary := filepath.Join(root, otelCollectorInstalledBinary)
		flatConfig := filepath.Join(root, otelCollectorConfigName)
		flatVersion, err := h.flatOtelCollectorVersion(ctx, layout, manifest, flatBinary,
			filepath.Join(staging, otelCollectorInstalledBinary))
		switch {
		case err != nil:
			// The flat flow overwrote a broken binary, so it must not block every install.
			msg := fmt.Sprintf("The flat otel-collector version is unknown, so it is not kept"+
				" as a rollback target: %s", err)
			util.FileLogger().Warnf(ctx, "%s", msg)
			h.logOut.WriteLine("%s", msg)
			stagingConfig = flatConfig
		case flatVersion == version:
			stagingConfig = flatConfig
		default:
			err := h.moveFlatOtelCollector(ctx, layout, root, flatVersion)
			if err != nil {
				return nil, err
			}
		}
	}
	dir, err := h.installOtelCollectorRelease(ctx, layout, staging, version, stagingConfig)
	if err != nil {
		return nil, err
	}
	active, err := layout.ActiveVersion()
	if err != nil {
		return nil, err
	}
	// The unit is about to run pkg, so pkg must exist. Nothing runs through it yet.
	if active == "" {
		if err := layout.Activate(ctx, version); err != nil {
			return nil, err
		}
	}
	return &otelCollectorRelease{layout: layout, version: version, dir: dir}, nil
}

// isFlatOtelCollector reports whether the node runs the collector from <root>/otelcol-contrib.
// A root unit can keep the flat files after the migration, so a pkg link means migrated.
func isFlatOtelCollector(layout *binlayout.Layout, root string) (bool, error) {
	flat, err := isRegularFile(filepath.Join(root, otelCollectorInstalledBinary))
	if err != nil || !flat {
		return false, err
	}
	active, err := layout.ActiveVersion()
	return active == "", err
}

func isRegularFile(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil && info.Mode().IsRegular(), err
}

// flatOtelCollectorVersion returns the release label of the flat binary. It gets the manifest
// version only if it is the package build, so a non-FIPS build stays a separate release.
func (h *InstallOtelCollector) flatOtelCollectorVersion(
	ctx context.Context,
	layout *binlayout.Layout,
	manifest *managedbinary.Binary,
	flatBinary, stagedBinary string,
) (string, error) {
	version, err := h.otelCollectorBinaryVersion(ctx, flatBinary)
	if err != nil {
		return "", err
	}
	if manifest != nil && version == manifest.ReportedVersion {
		same, err := sameFileContent(flatBinary, stagedBinary)
		if err != nil {
			return "", err
		}
		if same {
			return manifest.Version, nil
		}
	}
	if _, err := layout.ReleaseDir(version); err != nil {
		return "", err
	}
	return version, nil
}

// sameFileContent compares two files in chunks, as a collector binary is large.
func sameFileContent(a, b string) (bool, error) {
	fa, err := os.Open(a)
	if err != nil {
		return false, err
	}
	defer fa.Close()
	fb, err := os.Open(b)
	if err != nil {
		return false, err
	}
	defer fb.Close()
	ia, err := fa.Stat()
	if err != nil {
		return false, err
	}
	ib, err := fb.Stat()
	if err != nil || ia.Size() != ib.Size() {
		return false, err
	}
	bufA, bufB := make([]byte, 64<<10), make([]byte, 64<<10)
	for {
		na, errA := io.ReadFull(fa, bufA)
		nb, errB := io.ReadFull(fb, bufB)
		if !bytes.Equal(bufA[:na], bufB[:nb]) {
			return false, nil
		}
		if errA == io.EOF || errA == io.ErrUnexpectedEOF {
			return true, nil
		}
		if errA != nil || errB != nil {
			return false, errors.Join(errA, errB)
		}
	}
}

// moveFlatOtelCollector puts the flat binary and config into releases/<version> and points pkg
// at it, so that activating the new version makes it prev.
func (h *InstallOtelCollector) moveFlatOtelCollector(
	ctx context.Context,
	layout *binlayout.Layout,
	root, version string,
) error {
	staging := filepath.Join(root, "releases", otelCollectorFlatStagingDir)
	cmd := fmt.Sprintf("rm -rf %s && mkdir -p %s && %s",
		shellSingleQuote(staging), shellSingleQuote(staging),
		linkOrCopyCmd(filepath.Join(root, otelCollectorInstalledBinary),
			filepath.Join(staging, otelCollectorInstalledBinary)))
	if _, err := module.RunShellCmd(
		ctx, h.username, "stage-flat-otel-collector", cmd, h.logOut,
	); err != nil {
		return err
	}
	config := filepath.Join(root, otelCollectorConfigName)
	if _, err := h.installOtelCollectorRelease(ctx, layout, staging, version, config); err != nil {
		return err
	}
	return layout.Activate(ctx, version)
}

// linkOrCopyCmd hard-links src to dst, as the binary is large, and copies it if that fails.
// Nothing writes a collector binary in place, so the names cannot drift. dst must not exist, or
// cp writes into the inode it shares.
func linkOrCopyCmd(src, dst string) string {
	return fmt.Sprintf("{ ln -f %s %s || cp -p %s %s; }", shellSingleQuote(src),
		shellSingleQuote(dst), shellSingleQuote(src), shellSingleQuote(dst))
}

// installOtelCollectorRelease renames staging to releases/<version> with a copy of config, if
// config exists. A release dir that exists keeps its config and gets the staged binary.
func (h *InstallOtelCollector) installOtelCollectorRelease(
	ctx context.Context,
	layout *binlayout.Layout,
	staging, version, config string,
) (string, error) {
	dir, err := layout.ReleaseDir(version)
	if err != nil {
		return "", err
	}
	_, err = os.Lstat(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	cmd := ""
	if err == nil {
		// The same label can name another build. mv replaces a running binary safely.
		cmd = fmt.Sprintf("mv -f %s %s && rm -rf %s",
			shellSingleQuote(filepath.Join(staging, otelCollectorInstalledBinary)),
			shellSingleQuote(filepath.Join(dir, otelCollectorInstalledBinary)),
			shellSingleQuote(staging))
	} else {
		if config != "" {
			cmd = fmt.Sprintf("if [ -f %s ]; then cp -p %s %s; fi && ",
				shellSingleQuote(config), shellSingleQuote(config),
				shellSingleQuote(filepath.Join(staging, otelCollectorConfigName)))
		}
		cmd += fmt.Sprintf("mv -T %s %s", shellSingleQuote(staging), shellSingleQuote(dir))
	}
	if _, err := module.RunShellCmd(
		ctx, h.username, "install-otel-collector-release-"+version, cmd, h.logOut,
	); err != nil {
		return "", err
	}
	return dir, nil
}

// otelCollectorManifest returns the collector entry of the bundled manifest, or nil if it
// cannot be read. Then the versions come from --version.
func otelCollectorManifest(ctx context.Context) *managedbinary.Binary {
	m, err := managedbinary.Load(otelCollectorManifestPath())
	if err == nil {
		var b managedbinary.Binary
		if b, err = m.Binary(otelCollectorManifestName); err == nil {
			return &b
		}
	}
	util.FileLogger().Warnf(ctx, "Using --version for the otel-collector versions: %s", err)
	return nil
}

// otelCollectorPackageVersion returns the manifest version of the sent package. For a package
// that the manifest does not list, it returns what the unpacked binary prints for --version.
func (h *InstallOtelCollector) otelCollectorPackageVersion(
	ctx context.Context,
	manifest *managedbinary.Binary,
	staging string,
) (string, error) {
	pkgName := filepath.Base(h.param.GetOtelColPackagePath())
	if manifest != nil {
		for _, p := range manifest.Packages {
			if p == pkgName {
				return manifest.Version, nil
			}
		}
	}
	// The -fips suffix of the manifest version is true only for its package.
	return h.otelCollectorBinaryVersion(ctx, filepath.Join(staging, otelCollectorInstalledBinary))
}

// otelCollectorBinaryVersion returns the last word of the first --version line.
func (h *InstallOtelCollector) otelCollectorBinaryVersion(
	ctx context.Context,
	binary string,
) (string, error) {
	cmdInfo, err := module.RunShellCmd(
		ctx, h.username, "get-otel-collector-version", shellSingleQuote(binary)+" --version",
		h.logOut)
	if err != nil {
		return "", fmt.Errorf("%s --version failed: %w", binary, err)
	}
	firstLine, _, _ := strings.Cut(strings.TrimSpace(cmdInfo.StdOut.String()), "\n")
	fields := strings.Fields(firstLine)
	if len(fields) == 0 {
		return "", fmt.Errorf("%s --version printed no version", binary)
	}
	return fields[len(fields)-1], nil
}

// syncFlatOtelCollector updates or removes the flat files after the swap. A root unit that
// may still run gets the new binary and config there, as before the versioned layout. This ends
// when YBA always stops the root unit.
func (h *InstallOtelCollector) syncFlatOtelCollector(
	ctx context.Context,
	ybHome, releaseDir string,
	rootMayRun bool,
) {
	root := otelCollectorDir(ybHome)
	flatBinary := filepath.Join(root, otelCollectorInstalledBinary)
	flatConfig := filepath.Join(root, otelCollectorConfigName)
	if flat, _ := isRegularFile(flatBinary); !flat {
		return
	}
	desc := "remove-flat-otel-collector"
	cmd := fmt.Sprintf("rm -f %s %s", shellSingleQuote(flatBinary), shellSingleQuote(flatConfig))
	if rootMayRun {
		desc = "update-flat-otel-collector"
		tmp := flatBinary + ".tmp"
		config := filepath.Join(releaseDir, otelCollectorConfigName)
		cmd = fmt.Sprintf("rm -f %s && %s && mv -f %s %s && "+
			"if [ -f %s ]; then cp -p %s %s; else rm -f %s; fi",
			shellSingleQuote(tmp),
			linkOrCopyCmd(filepath.Join(releaseDir, otelCollectorInstalledBinary), tmp),
			shellSingleQuote(tmp), shellSingleQuote(flatBinary),
			shellSingleQuote(config), shellSingleQuote(config), shellSingleQuote(flatConfig),
			shellSingleQuote(flatConfig))
	}
	// The user unit runs pkg, and the next install tries again, so a failure only warns.
	if _, err := module.RunShellCmd(ctx, h.username, desc, cmd, h.logOut); err != nil {
		util.FileLogger().Warnf(ctx, "Failed to %s: %s", desc, err)
	}
}
