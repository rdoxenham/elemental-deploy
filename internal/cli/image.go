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

package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/urfave/cli/v3"

	"github.com/suse/elemental-deploy/internal/imagebuild"
	"github.com/suse/elemental-deploy/internal/providers"
	"github.com/suse/elemental-deploy/internal/providers/nico"
	"github.com/suse/elemental-deploy/internal/release"
)

func imageCommand() *cli.Command {
	return &cli.Command{
		Name:  "image",
		Usage: "Build generic images for prebuilt deployments",
		Commands: []*cli.Command{{
			Name:  "build",
			Usage: "Build the generic image of a release for a provider, ready to upload",
			UsageText: Name + ` image build --provider <provider> --release <manifest> [options]

   ` + Name + ` image build --provider aws --release registry.suse.com/elemental/rke2/rke2-manifest:1.37.2 --arch arm64`,
			Description: "Runs \"elemental3 customize\" (the Elemental container image, with podman) on the release's " +
				"software only: Kubernetes, the --enable'd systemd extensions and the provider's Ignition platform, no " +
				"cluster configuration. Writes the image in the provider's upload format and <name>.json describing it, " +
				"then prints how to upload it. Official images come from the release build system; this is for " +
				"development and private images.",
			Flags: []cli.Flag{
				&cli.StringFlag{Name: "provider", Usage: "Provider the image is for: " + strings.Join(imageTargetNames(), ", ") + " (the architecture is --arch)", Required: true},
				&cli.StringFlag{Name: "release", Usage: "Release manifest (oci reference, or file:// path); default tag: the newest version", Required: true},
				&cli.StringSliceFlag{Name: "enable", Usage: "Systemd extension of the release to build in (repeatable)"},
				&cli.StringFlag{Name: "arch", Usage: "amd64 or arm64", Value: "amd64"},
				&cli.StringFlag{Name: "install", Usage: "install.yaml to start from (kernel arguments, crypto policy, disk size)"},
				&cli.IntFlag{Name: "disk-size", Usage: "Image disk size in GiB (default: the provider's)"},
				&cli.StringSliceFlag{Name: "kernel-arg", Usage: "Argument added to the installed system's kernel command line (repeatable)"},
				&cli.StringFlag{Name: "config-url", Usage: "nico: URL Ignition fetches the node configuration from, added as ignition.config.url " +
					"(e.g. http://<nico-pxe>:8080" + nico.TenantUserDataPath + ", or " + nico.FMDSUserDataURL + " on hosts with a DPU)"},
				&cli.StringFlag{Name: "install-device", Usage: "nico: disk the installer writes the system to (install.yaml iso.device), e.g. /dev/disk/by-id/..."},
				&cli.StringFlag{Name: "netboot-url", Usage: "nico: http(s) URL the ISO will be served from; also writes <name>-netboot/ (kernel, initrd) to boot the installer from it"},
				&cli.StringFlag{Name: "elemental-image", Usage: "Elemental container image running customize (default: " + imagebuild.DefaultElementalImage() + ")"},
				&cli.StringFlag{Name: "output", Aliases: []string{"o"}, Usage: "Output directory (on macOS, under your home directory for podman machine)", Value: "."},
				&cli.StringFlag{Name: "name", Usage: "Image name (default: elemental-generic-<release>-<provider>-<arch>)"},
				debugFlag(),
			},
			Action: runImageBuild,
		}, imageUploadCommand(), imageDeleteCommand()},
	}
}

func runImageBuild(ctx context.Context, cmd *cli.Command) error {
	logger := newLogger(cmd)
	p, err := imageTarget(cmd.String("provider"))
	if err != nil {
		return err
	}
	kernelArgs := cmd.StringSlice("kernel-arg")
	if u := cmd.String("config-url"); u != "" {
		if p.Name() != nico.Image.Name() {
			return fmt.Errorf("--config-url is for --provider nico; %s delivers the configuration itself", p.Name())
		}
		kernelArgs = append(kernelArgs, "ignition.config.url="+u)
	}
	if _, err := exec.LookPath("podman"); err != nil {
		return imagebuild.ErrPodman
	}

	ref := cmd.String("release")
	if path, ok := strings.CutPrefix(ref, "file://"); ok && !filepath.IsAbs(path) {
		abs, err := filepath.Abs(path)
		if err != nil {
			return err
		}
		ref = "file://" + abs
	}
	uri, err := release.ResolveURI(ctx, ref)
	if err != nil {
		return err
	}
	logger.Info("Reading release manifest %s", uri)
	catalog, err := release.Fetch(ctx, uri)
	if err != nil {
		return err
	}

	var install string
	if path := cmd.String("install"); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		install = string(data)
	}

	res, err := imagebuild.Build(ctx, imagebuild.Options{
		Provider:       p,
		Catalog:        catalog,
		Extensions:     cmd.StringSlice("enable"),
		Arch:           cmd.String("arch"),
		Install:        install,
		DiskSizeGB:     int(cmd.Int("disk-size")),
		KernelArgs:     kernelArgs,
		ISODevice:      cmd.String("install-device"),
		NetbootURL:     cmd.String("netboot-url"),
		ElementalImage: cmd.String("elemental-image"),
		OutputDir:      cmd.String("output"),
		Name:           cmd.String("name"),
		Logger:         logger,
	})
	if err != nil {
		return err
	}
	logger.Info("Image written to %s (%s, sha256 %s), described in %s",
		res.Path, res.Metadata.Format, res.Metadata.SHA256[:12], res.MetadataPath)
	if nb := res.Metadata.Netboot; nb != nil {
		logger.Info("Netboot: serve %s at %s and %s over HTTP, then boot kernel %s and initrd %s with: %s",
			res.Metadata.File, nb.URL, nb.Dir, nb.Kernel, nb.Initrd, nb.Cmdline)
	}
	return nil
}

// imageTarget is the provider an image is built for.
func imageTarget(name string) (imagebuild.Target, error) {
	return providers.Get(name)
}

func imageTargetNames() []string { return providers.Names() }
