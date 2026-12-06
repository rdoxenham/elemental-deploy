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
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/urfave/cli/v3"

	"github.com/suse/elemental-deploy/internal/deploy"
	"github.com/suse/elemental-deploy/internal/imagebuild"
	"github.com/suse/elemental-deploy/internal/providers"
	"github.com/suse/elemental-deploy/internal/spec"
)

func uploadLocationFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{Name: "region", Usage: "aws, oci: region to upload to; gcp: region of the temporary bucket"},
		&cli.StringFlag{Name: "profile", Usage: "aws, oci: credentials profile; gcp: gcloud configuration directory, a name (~/.config/gcloud-<name>) or a path (default: the environment's)"},
		&cli.StringFlag{Name: "project", Usage: "gcp: project to upload to (images are global)"},
		&cli.StringFlag{Name: "compartment", Usage: "oci: compartment OCID of the image"},
		&cli.StringFlag{Name: "libvirt-uri", Usage: "libvirt: libvirt host, e.g. qemu+ssh://user@host/system"},
		&cli.StringFlag{Name: "pool", Usage: "libvirt: storage pool", Value: "default"},
		debugFlag(),
	}
}

func imageUploadCommand() *cli.Command {
	return &cli.Command{
		Name:      "upload",
		Usage:     "Upload an image built by image build, ready for prebuilt deployments",
		UsageText: Name + " image upload <image file> (--region <region> | --project <project> | --libvirt-uri <uri>) [options]",
		Description: "Reads the image's metadata (<name>.json from image build), checks the file's checksum, uploads it " +
			"for its provider and records the result in the metadata. aws: staged in S3 (a temporary bucket unless " +
			"--bucket), imported as a snapshot and registered as a UEFI AMI, with the AWS CLI. gcp: staged in Cloud " +
			"Storage and imported as an image, with gcloud. oci: staged in Object Storage, imported as a custom image " +
			"and set to UEFI, with the OCI CLI. libvirt: uploaded to the storage pool through libvirt. Uploaded images " +
			"belong to no cluster: remove them with image delete.",
		Flags: append(uploadLocationFlags(),
			&cli.StringFlag{Name: "bucket", Usage: "aws, gcp, oci: existing bucket to stage the upload in (default: a temporary bucket)"},
			&cli.StringFlag{Name: "role-name", Usage: "aws: VM Import service role; a role other than the default is used as it is", Value: "elemental-vmimport"},
			&cli.BoolFlag{Name: "create-role", Usage: "aws: create the default VM Import service role (elemental-vmimport) if missing"},
		),
		Action: func(ctx context.Context, cmd *cli.Command) error { return runImageUpload(ctx, cmd, false) },
	}
}

func imageDeleteCommand() *cli.Command {
	return &cli.Command{
		Name:      "delete",
		Usage:     "Delete an image uploaded by image upload",
		UsageText: Name + " image delete <image file or metadata> (--region <region> | --project <project> | --libvirt-uri <uri>) [--yes]",
		Description: "Deletes the upload recorded in the image's metadata for that location (aws: deregisters the AMI " +
			"and deletes its snapshot; gcp, oci: deletes the image; libvirt: deletes the volume). Running clusters keep " +
			"working; new nodes of clusters using it can no longer be created.",
		Flags: append(uploadLocationFlags(),
			&cli.BoolFlag{Name: "yes", Aliases: []string{"y"}, Usage: "Do not ask for confirmation"},
		),
		Action: func(ctx context.Context, cmd *cli.Command) error { return runImageUpload(ctx, cmd, true) },
	}
}

var unsafeLocation = regexp.MustCompile(`[^A-Za-z0-9.-]+`)

func runImageUpload(ctx context.Context, cmd *cli.Command, remove bool) error {
	if cmd.Args().Len() != 1 {
		return errors.New("expected the image file (or its .json metadata) as the only argument")
	}
	path := cmd.Args().First()
	md, err := imagebuild.ReadMetadata(path)
	if err != nil {
		return err
	}
	imagePath := filepath.Join(filepath.Dir(imagebuild.MetadataPath(path)), md.File)
	p, err := providers.Get(md.Provider)
	if err != nil {
		return err
	}
	uploader, ok := p.(providers.ImageUploader)
	if !ok {
		return fmt.Errorf("the %s provider cannot upload images yet", md.Provider)
	}

	// Where an upload is recorded: the region, the project (gcp images are global), the
	// libvirt host.
	locationFlag := map[string]string{"aws": "region", "oci": "region", "gcp": "project", "libvirt": "libvirt-uri"}[p.Name()]
	location := cmd.String(locationFlag)
	if location == "" {
		return fmt.Errorf("the image is for %s: give --%s", md.Provider, locationFlag)
	}
	if p.Name() == "oci" && !remove && cmd.String("compartment") == "" {
		return errors.New("the image is for oci: give --compartment")
	}
	// The credentials, as cloud.profile in deploy.yaml selects them.
	profile := cmd.String("profile")
	if profile != "" {
		if p.Name() == "libvirt" {
			return errors.New("--profile is not used for libvirt")
		}
		if err := profileError(p.Validate(&spec.Spec{Cloud: spec.Cloud{Provider: md.Provider, Profile: profile}})); err != nil {
			return fmt.Errorf("--profile: %w", err)
		}
	}
	stateBase, err := deploy.DefaultStateDir("images")
	if err != nil {
		return err
	}
	logger := newLogger(cmd)
	r := providers.UploadRequest{
		Path: imagePath, Name: md.Name, Arch: md.Arch, Release: md.Release, SHA256: md.SHA256, Format: md.Format,
		Region: cmd.String("region"), Bucket: cmd.String("bucket"), RoleName: cmd.String("role-name"), CreateRole: cmd.Bool("create-role"),
		Project: cmd.String("project"), Compartment: cmd.String("compartment"), Profile: profile,
		LibvirtURI: cmd.String("libvirt-uri"), Pool: cmd.String("pool"),
		StateDir: filepath.Join(stateBase, md.Name, unsafeLocation.ReplaceAllString(location, "_")),
		Logger:   logger, Stdin: os.Stdin, Stdout: os.Stderr, Stderr: os.Stderr,
	}

	if k, ok := p.(providers.SessionKeeper); ok {
		stop, err := k.KeepSession(ctx, &spec.Spec{Cloud: spec.Cloud{Provider: md.Provider, Profile: profile, Region: r.Region}}, logger)
		if err != nil {
			return err
		}
		defer stop()
	}

	i := slices.IndexFunc(md.Uploads, func(u providers.UploadedImage) bool { return u.Location == location })
	if remove {
		var up providers.UploadedImage
		if i >= 0 {
			up = md.Uploads[i]
		} else {
			// Not recorded here (e.g. uploaded from another copy of the image): by name.
			finder, ok := uploader.(providers.ImageFinder)
			if !ok {
				return fmt.Errorf("%s has no upload recorded for %s", md.Name, location)
			}
			found, exists, err := finder.FindUploadedImage(ctx, r)
			if err != nil {
				return err
			}
			if !exists {
				return fmt.Errorf("%s has no upload recorded for %s, and there is no image of that name there", md.Name, location)
			}
			logger.Info("%s has no upload recorded for %s; found %s by its name", md.Name, location, found.ID)
			up = found
		}
		if !cmd.Bool("yes") && !confirm(fmt.Sprintf("Delete %s (%s) in %s? Clusters using it cannot create new nodes. [y/N] ", up.ID, md.Name, location)) {
			return errors.New("not deleted")
		}
		if err := uploader.DeleteImage(ctx, r, up); err != nil {
			return err
		}
		if i >= 0 {
			md.Uploads = slices.Delete(md.Uploads, i, i+1)
			if err := imagebuild.WriteMetadata(path, md); err != nil {
				return err
			}
		}
		if i >= 0 {
			logger.Info("Deleted %s; %s updated", up.ID, imagebuild.MetadataPath(path))
		} else {
			logger.Info("Deleted %s", up.ID)
		}
		return nil
	}

	if i >= 0 {
		return fmt.Errorf("%s is uploaded to %s already as %s", md.Name, location, md.Uploads[i].ID)
	}
	logger.Info("Checking %s against its metadata", imagePath)
	if err := imagebuild.VerifyChecksum(imagePath, md); err != nil {
		return err
	}
	up, err := uploader.UploadImage(ctx, r)
	if err != nil {
		return err
	}
	md.Uploads = append(md.Uploads, up)
	if err := imagebuild.WriteMetadata(path, md); err != nil {
		return err
	}
	logger.Info("Uploaded %s to %s as %s (recorded in %s)", md.Name, location, up.ID, imagebuild.MetadataPath(path))
	return nil
}

// profileError picks the errors about cloud.profile out of a validation of a spec that only
// has a profile.
func profileError(err error) error {
	var errs []error
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		errs = joined.Unwrap()
	} else if err != nil {
		errs = []error{err}
	}
	var out []error
	for _, e := range errs {
		if strings.Contains(e.Error(), "cloud.profile") {
			out = append(out, e)
		}
	}
	return errors.Join(out...)
}

func confirm(prompt string) bool {
	fmt.Fprint(os.Stderr, prompt)
	answer, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	return strings.EqualFold(strings.TrimSpace(answer), "y") || strings.EqualFold(strings.TrimSpace(answer), "yes")
}
