/*
Copyright © 2026 SUSE LLC
SPDX-License-Identifier: Apache-2.0

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package imagebuild builds the generic image of a release for a provider: the release's
// software (Kubernetes, systemd extensions) and the provider's Ignition platform, no cluster
// configuration. It is what prebuilt deployments boot, and what a marketplace listing holds.
// The image is built by "elemental3 customize" from the Elemental container image, with
// podman.
package imagebuild

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/klauspost/compress/gzip"
	"go.yaml.in/yaml/v3"

	"github.com/suse/elemental/v3/pkg/log"
	elementalversion "github.com/suse/elemental/v3/version"

	"github.com/suse/elemental-deploy/internal/configdir"
	"github.com/suse/elemental-deploy/internal/providers"
	"github.com/suse/elemental-deploy/internal/release"
)

// DefaultElementalImage is the Elemental container image of the version this binary renders
// with: images it builds match what it renders.
func DefaultElementalImage() string {
	tag := "3.1"
	if v, err := semver.NewVersion(elementalversion.Version()); err == nil {
		tag = fmt.Sprintf("%d.%d", v.Major(), v.Minor())
	}
	return "registry.suse.com/elemental/elemental:" + tag
}

// Arches maps the supported architectures (GOARCH names) to the names images use.
var Arches = map[string]string{"amd64": "x86_64", "arm64": "arm64"}

// Target is what an image is built for: a provider, or an image-only target (nico) that
// has no deploy support yet. Every providers.Provider is a Target.
type Target interface {
	Name() string
	IgnitionPlatformID() string
	GenericImage() providers.GenericImage
}

type Options struct {
	Provider Target
	// Catalog is the release, as read from ManifestURI (oci:// or an absolute file://).
	Catalog *release.Catalog
	// Extensions are the systemd extensions of the release to build in.
	Extensions []string
	// Arch is amd64 or arm64.
	Arch string
	// Install is an install.yaml to start from (kernel arguments, crypto policy...); the
	// provider's Ignition platform is added to it.
	Install string
	// DiskSizeGB overrides the provider's default image size.
	DiskSizeGB int
	// KernelArgs are added to the installed system's kernel command line, e.g.
	// ignition.config.url=<url> for platforms whose Ignition config is fetched from a URL.
	KernelArgs []string
	// ISODevice is the disk an installer ISO installs to (install.yaml iso.device). Required
	// for ISO targets.
	ISODevice string
	// NetbootURL is where the built ISO will be served from (install.yaml iso.netbootURL):
	// when set, the build also writes <name>-netboot/ with the kernel and initrd that boot
	// the installer from that URL.
	NetbootURL string
	// ElementalImage runs customize. Default: DefaultElementalImage.
	ElementalImage string
	// OutputDir receives the image and its metadata; it must be visible to podman (on macOS,
	// under the home directory, which podman machine shares).
	OutputDir string
	// Name of the image (file name without extension). Default: derived from the release.
	Name   string
	Logger log.Logger
	// Podman is the podman command. Default: podman.
	Podman string
	// Run runs a command; tests replace it.
	Run func(ctx context.Context, name string, args ...string) error
}

// Metadata describes a built image; it is written next to it as <name>.json.
type Metadata struct {
	Name           string    `json:"name"`
	File           string    `json:"file"`
	Format         string    `json:"format"`
	SHA256         string    `json:"sha256"`
	SizeBytes      int64     `json:"sizeBytes"`
	Provider       string    `json:"provider"`
	PlatformID     string    `json:"ignitionPlatformID"`
	Arch           string    `json:"arch"`
	Release        string    `json:"release"`
	Kubernetes     string    `json:"kubernetes,omitempty"`
	Extensions     []string  `json:"extensions,omitempty"`
	ElementalImage string    `json:"elementalImage"`
	Created        time.Time `json:"created"`
	// KernelArgs were added to the installed system's kernel command line.
	KernelArgs []string `json:"kernelArgs,omitempty"`
	// Netboot describes the network-boot artifacts of an installer ISO.
	Netboot *Netboot `json:"netboot,omitempty"`
	// Uploads are where the image was uploaded (image upload).
	Uploads []providers.UploadedImage `json:"uploads,omitempty"`
}

// Netboot is what network-boots an installer ISO: an iPXE "kernel <Kernel> <Cmdline>" and
// "initrd <Initrd>", with the files served over HTTP. Paths are relative to the output
// directory. Cmdline fetches the ISO from the netboot URL it was built with.
type Netboot struct {
	Dir     string `json:"dir"`
	Kernel  string `json:"kernel"`
	Initrd  string `json:"initrd"`
	Cmdline string `json:"cmdline,omitempty"`
	URL     string `json:"isoURL"`
}

// MetadataPath is the metadata file of an image file (or the metadata file itself).
func MetadataPath(path string) string {
	if strings.HasSuffix(path, ".json") {
		return path
	}
	// Two-part extensions first: names have dots of their own (1.37.2).
	for _, ext := range []string{".tar.gz"} {
		if base, ok := strings.CutSuffix(path, ext); ok {
			return base + ".json"
		}
	}
	return strings.TrimSuffix(path, filepath.Ext(path)) + ".json"
}

// ReadMetadata reads the metadata of an image file.
func ReadMetadata(path string) (*Metadata, error) {
	data, err := os.ReadFile(MetadataPath(path))
	if err != nil {
		return nil, fmt.Errorf("reading the image metadata (written by image build): %w", err)
	}
	var md Metadata
	if err := json.Unmarshal(data, &md); err != nil {
		return nil, fmt.Errorf("%s: %w", MetadataPath(path), err)
	}
	return &md, nil
}

// WriteMetadata writes the metadata of an image file.
func WriteMetadata(path string, md *Metadata) error {
	data, err := json.MarshalIndent(md, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(MetadataPath(path), append(data, '\n'), 0o644)
}

// VerifyChecksum checks the image file against its metadata.
func VerifyChecksum(path string, md *Metadata) error {
	sum, _, err := checksum(path)
	if err != nil {
		return err
	}
	if sum != md.SHA256 {
		return fmt.Errorf("%s does not match its metadata (sha256 %s, expected %s)", path, sum, md.SHA256)
	}
	return nil
}

type Result struct {
	Path         string
	MetadataPath string
	Metadata     Metadata
}

var unsafeChars = regexp.MustCompile(`[^a-z0-9.-]+`)

// DefaultName is elemental-generic-<release>-<provider>-<arch>, e.g.
// elemental-generic-rke2-manifest-1.37.2-aws-x86_64.
func DefaultName(manifestURI, provider, arch string) string {
	ref := manifestURI
	if path, ok := strings.CutPrefix(ref, "file://"); ok {
		ref = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	} else {
		ref = strings.TrimPrefix(ref, "oci://")
		ref = ref[strings.LastIndex(ref, "/")+1:]
	}
	slug := strings.Trim(unsafeChars.ReplaceAllString(strings.ToLower(strings.ReplaceAll(ref, ":", "-")), "-"), "-")
	return fmt.Sprintf("elemental-generic-%s-%s-%s", slug, provider, Arches[arch])
}

// ConfigFiles is the configuration directory customize builds the image from.
func ConfigFiles(o Options) (map[string]string, error) {
	if _, ok := Arches[o.Arch]; !ok {
		return nil, fmt.Errorf("unsupported architecture %q (supported: amd64, arm64)", o.Arch)
	}
	var unknown, charts []string
	for _, e := range o.Extensions {
		switch {
		case slices.ContainsFunc(o.Catalog.Extensions, func(x release.Extension) bool { return x.Name == e }):
		case slices.ContainsFunc(o.Catalog.Charts, func(c release.Chart) bool { return c.Name == e }):
			charts = append(charts, e)
		default:
			unknown = append(unknown, e)
		}
	}
	if len(charts) > 0 {
		return nil, fmt.Errorf("%s: Helm charts are installed from the cluster configuration at boot; only systemd "+
			"extensions go into the image", strings.Join(charts, ", "))
	}
	if len(unknown) > 0 {
		var names []string
		for _, x := range o.Catalog.Extensions {
			names = append(names, x.Name)
		}
		return nil, fmt.Errorf("%s not in the release; its systemd extensions: %v", strings.Join(unknown, ", "), names)
	}

	files := map[string]string{}
	catalog := *o.Catalog
	// customize resolves file:// manifests inside the configuration directory.
	if path, ok := strings.CutPrefix(catalog.URI, "file://"); ok && !strings.HasPrefix(path, "./") {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		files[filepath.Base(path)] = string(data)
		catalog.URI = "file://./" + filepath.Base(path)
	}
	releaseYAML, err := catalog.Generate(o.Extensions)
	if err != nil {
		return nil, err
	}
	files[configdir.ReleasePath] = releaseYAML

	if o.Install != "" {
		files[configdir.InstallPath] = o.Install
	}
	diskSize := o.DiskSizeGB
	if diskSize == 0 {
		diskSize = o.Provider.GenericImage().DiskSizeGB
	}
	install, err := configdir.BuildInstall(files, o.Provider.IgnitionPlatformID(), diskSize)
	if err != nil {
		return nil, err
	}
	install, err = installSettings(install, o)
	if err != nil {
		return nil, err
	}
	files[configdir.InstallPath] = install
	return files, nil
}

// installSettings adds the build's kernel arguments and, for an installer ISO, the install
// device and netboot URL to install.yaml.
func installSettings(install string, o Options) (string, error) {
	iso := o.Provider.GenericImage().Format == "iso"
	switch {
	case iso && o.ISODevice == "":
		return "", fmt.Errorf("%s builds an installer ISO: the install device is required (iso.device)", o.Provider.Name())
	case !iso && (o.ISODevice != "" || o.NetbootURL != ""):
		return "", fmt.Errorf("the install device and netboot URL are only used for installer ISOs, not %s images",
			o.Provider.GenericImage().Format)
	}
	for _, arg := range o.KernelArgs {
		if arg == "" || strings.ContainsAny(arg, " \t\n") {
			return "", fmt.Errorf("invalid kernel argument %q: one argument per value, without spaces", arg)
		}
	}
	if o.NetbootURL != "" {
		u, err := url.Parse(o.NetbootURL)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return "", fmt.Errorf("netboot URL must be an http(s) URL of the ISO, got %q", o.NetbootURL)
		}
	}
	if len(o.KernelArgs) == 0 && !iso {
		return install, nil
	}

	m := map[string]any{}
	if err := yaml.Unmarshal([]byte(install), &m); err != nil {
		return "", err
	}
	if len(o.KernelArgs) > 0 {
		cmdline, _ := m["kernelCmdLine"].(string)
		m["kernelCmdLine"] = strings.TrimSpace(cmdline + " " + strings.Join(o.KernelArgs, " "))
	}
	if iso {
		isoCfg, _ := m["iso"].(map[string]any)
		if isoCfg == nil {
			isoCfg = map[string]any{}
		}
		isoCfg["device"] = o.ISODevice
		if o.NetbootURL != "" {
			isoCfg["netbootURL"] = o.NetbootURL
		}
		m["iso"] = isoCfg
	}
	data, err := yaml.Marshal(m)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// Build builds the image into OutputDir and writes its metadata next to it.
func Build(ctx context.Context, o Options) (*Result, error) {
	o = withDefaults(o)
	files, err := ConfigFiles(o)
	if err != nil {
		return nil, err
	}
	gi := o.Provider.GenericImage()
	out, err := filepath.Abs(o.OutputDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return nil, err
	}
	target := filepath.Join(out, o.Name+"."+gi.Extension)
	if _, err := os.Stat(target); err == nil {
		return nil, fmt.Errorf("%s exists: remove it or choose another --name", target)
	}
	netbootTarget := ""
	if o.NetbootURL != "" {
		netbootTarget = filepath.Join(out, o.Name+"-netboot")
		if _, err := os.Stat(netbootTarget); err == nil {
			return nil, fmt.Errorf("%s exists: remove it or choose another --name", netbootTarget)
		}
	}

	// The work directory is mounted into the customize container: it must be a path podman
	// can share (see workBase), and is preferably inside the output directory, so that the
	// image is moved, not copied, out of it.
	base, err := workBase(out)
	if err != nil {
		return nil, err
	}
	work, err := os.MkdirTemp(base, ".elemental-image-build-")
	if err != nil {
		return nil, err
	}
	defer o.cleanup(ctx, work)
	for path, contents := range files {
		p := filepath.Join(work, path)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(p, []byte(contents), 0o644); err != nil {
			return nil, err
		}
	}

	o.Logger.Info("Building %s with %s (customize --type %s, linux/%s, ignition.platform.id=%s)",
		o.Name, o.ElementalImage, gi.Format, o.Arch, o.Provider.IgnitionPlatformID())
	if err := o.Run(ctx, o.Podman, "run", "--rm", "--security-opt", "label=disable",
		"-v", work+":/config", o.ElementalImage,
		"customize", "--type", gi.Format, "--platform", "linux/"+o.Arch); err != nil {
		return nil, fmt.Errorf("elemental3 customize: %w", err)
	}

	built, err := filepath.Glob(filepath.Join(work, "image-*."+gi.Format))
	if err != nil || len(built) == 0 {
		return nil, fmt.Errorf("customize produced no image-*.%s", gi.Format)
	}
	image := built[0]
	var netboot *Netboot
	if netbootTarget != "" {
		// customize writes the netboot directory next to the ISO, named after it.
		src := strings.TrimSuffix(image, filepath.Ext(image)) + "-netboot"
		if _, err := os.Stat(src); err != nil {
			return nil, fmt.Errorf("customize produced no netboot directory %s: %w", filepath.Base(src), err)
		}
		if err := os.Rename(src, netbootTarget); err != nil {
			if err := os.CopyFS(netbootTarget, os.DirFS(src)); err != nil {
				return nil, fmt.Errorf("moving the netboot directory: %w", err)
			}
		}
		netboot, err = describeNetboot(out, netbootTarget, o.NetbootURL)
		if err != nil {
			return nil, err
		}
	}
	if gi.Convert != "" {
		// qemu-img from the same Elemental container image: nothing to install.
		converted := filepath.Join(work, o.Name+"."+gi.Extension)
		o.Logger.Info("Converting the image to %s (%s)", gi.Convert, gi.ConvertOptions)
		args := []string{"run", "--rm", "--security-opt", "label=disable", "-v", work + ":/config",
			"--entrypoint", "qemu-img", o.ElementalImage, "convert", "-f", gi.Format, "-O", gi.Convert}
		if gi.ConvertOptions != "" {
			args = append(args, "-o", gi.ConvertOptions)
		}
		args = append(args, "/config/"+filepath.Base(image), "/config/"+filepath.Base(converted))
		if err := o.Run(ctx, o.Podman, args...); err != nil {
			return nil, fmt.Errorf("converting the image: %w", err)
		}
		image = converted
	}
	switch gi.Archive {
	case "":
	case "tar.gz":
		archive := filepath.Join(work, o.Name+"."+gi.Extension)
		o.Logger.Info("Packing the image as disk.raw in %s", filepath.Base(archive))
		if err := tarGz(image, archive, "disk.raw"); err != nil {
			return nil, fmt.Errorf("packing the image: %w", err)
		}
		image = archive
	default:
		return nil, fmt.Errorf("unsupported image archive %q", gi.Archive)
	}
	if err := moveFile(image, target); err != nil {
		return nil, err
	}

	sum, size, err := checksum(target)
	if err != nil {
		return nil, err
	}
	var exts []string
	exts = append(exts, o.Extensions...)
	format := gi.Format
	if gi.Convert != "" {
		format = gi.Convert
	}
	if gi.Archive != "" {
		format += "+" + gi.Archive
	}
	md := Metadata{
		Name: o.Name, File: filepath.Base(target), Format: format, SHA256: sum, SizeBytes: size,
		Provider: o.Provider.Name(), PlatformID: o.Provider.IgnitionPlatformID(), Arch: Arches[o.Arch],
		Release: o.Catalog.URI, Kubernetes: o.Catalog.Kubernetes, Extensions: exts,
		ElementalImage: o.ElementalImage, Created: time.Now().UTC().Truncate(time.Second),
		KernelArgs: o.KernelArgs, Netboot: netboot,
	}
	data, err := json.MarshalIndent(md, "", "  ")
	if err != nil {
		return nil, err
	}
	mdPath := filepath.Join(out, o.Name+".json")
	if err := os.WriteFile(mdPath, append(data, '\n'), 0o644); err != nil {
		return nil, err
	}
	return &Result{Path: target, MetadataPath: mdPath, Metadata: md}, nil
}

// podmanMachineShares are the host paths podman machine shares with its VM on macOS by
// default; containers can only mount paths below them.
var podmanMachineShares = []string{"/Users", "/private", "/var/folders"}

// workBase is where the work directory goes: the output directory with symlinks resolved
// (on macOS /tmp is /private/tmp, and only the latter exists in podman's VM), unless that is
// not shared with podman's VM on macOS: then a cache directory in the home directory.
func workBase(out string) (string, error) {
	resolved, err := filepath.EvalSymlinks(out)
	if err != nil {
		return "", err
	}
	if runtime.GOOS != "darwin" || slices.ContainsFunc(podmanMachineShares, func(share string) bool {
		return resolved == share || strings.HasPrefix(resolved, share+"/")
	}) {
		return resolved, nil
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(cache, "elemental-deploy")
	return dir, os.MkdirAll(dir, 0o755)
}

// moveFile renames src to dst, or copies it across file systems.
func moveFile(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Remove(src)
}

func withDefaults(o Options) Options {
	if o.ElementalImage == "" {
		o.ElementalImage = DefaultElementalImage()
	}
	if o.Name == "" {
		o.Name = DefaultName(o.Catalog.URI, o.Provider.Name(), o.Arch)
	}
	if o.OutputDir == "" {
		o.OutputDir = "."
	}
	if o.Podman == "" {
		o.Podman = "podman"
	}
	if o.Logger == nil {
		o.Logger = log.New()
	}
	if o.Run == nil {
		o.Run = func(ctx context.Context, name string, args ...string) error {
			cmd := exec.CommandContext(ctx, name, args...)
			cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
			return cmd.Run()
		}
	}
	return o
}

// cleanup removes the work directory. Files written by rootless podman belong to the user
// namespace's IDs: those need "podman unshare".
func (o Options) cleanup(ctx context.Context, work string) {
	if err := os.RemoveAll(work); err == nil {
		return
	}
	if err := o.Run(ctx, o.Podman, "unshare", "rm", "-rf", work); err != nil {
		o.Logger.Warn("Could not remove %s: %v", work, err)
	}
}

// tarGz writes a gzipped tar at dst holding src as name. GNU format: images are larger than
// the 8 GiB a USTAR header holds, and Compute Engine's import reads GNU tar.
func tarGz(src, dst, name string) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			_ = os.Remove(dst)
		}
	}()
	zw := gzip.NewWriter(out)
	tw := tar.NewWriter(zw)
	if err := tw.WriteHeader(&tar.Header{
		Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: info.Size(),
		ModTime: info.ModTime().Truncate(time.Second), Format: tar.FormatGNU,
	}); err != nil {
		return err
	}
	if _, err := io.Copy(tw, in); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return zw.Close()
}

// describeNetboot finds the kernel, initrd and kernel command line of a netboot directory
// written by customize: boot/vmlinuz, boot/initrd and the "linux" line of boot/grub2/grub.cfg.
func describeNetboot(out, dir, isoURL string) (*Netboot, error) {
	rel := func(p string) string {
		r, err := filepath.Rel(out, p)
		if err != nil {
			return p
		}
		return r
	}
	nb := &Netboot{Dir: rel(dir), URL: isoURL}
	for _, f := range []struct {
		dst  *string
		name string
	}{{&nb.Kernel, "vmlinuz"}, {&nb.Initrd, "initrd"}} {
		p := filepath.Join(dir, "boot", f.name)
		if _, err := os.Stat(p); err != nil {
			return nil, fmt.Errorf("netboot directory lacks boot/%s: %w", f.name, err)
		}
		*f.dst = rel(p)
	}
	cfg, err := os.ReadFile(filepath.Join(dir, "boot", "grub2", "grub.cfg"))
	if err != nil {
		return nb, nil // the command line is a convenience: the files are what matter
	}
	for _, line := range strings.Split(string(cfg), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 2 && fields[0] == "linux" {
			nb.Cmdline = strings.Join(fields[2:], " ")
			break
		}
	}
	return nb, nil
}

func checksum(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// ErrPodman explains how to get podman when it is missing.
var ErrPodman = errors.New("podman is required to run elemental3 customize (on macOS: podman machine)")
