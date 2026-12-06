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

package gcp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/api/compute/v1"

	"github.com/suse/elemental-deploy/internal/progress"
	"github.com/suse/elemental-deploy/internal/providers"
)

// UploadImage imports an image (a tar.gz holding disk.raw) as a Compute Engine image: staged in
// Cloud Storage (a temporary bucket unless one is given), imported, with the guest OS features
// Elemental needs (UEFI, gVNIC). Images are global: the location is the project.
func (provider) UploadImage(ctx context.Context, r providers.UploadRequest) (img providers.UploadedImage, err error) {
	if r.Project == "" {
		return img, errors.New("--project is required for gcp")
	}
	if !strings.HasSuffix(r.Path, ".tar.gz") {
		return img, fmt.Errorf("%s is not a tar.gz from image build --provider gcp", r.Path)
	}
	if r.Bucket == "" && r.Region == "" {
		return img, errors.New("--region is required for the temporary bucket (or give --bucket)")
	}
	a, err := newAPI(ctx, r.Project, r.Profile)
	if err != nil {
		return img, err
	}
	name := ImageName(r.Name)

	// An image name is unique per project: fail before uploading anything.
	if exists, err := a.ImageExists(ctx, name); err != nil {
		return img, err
	} else if exists {
		return img, fmt.Errorf("an image named %s exists in %s already: delete it first (image delete), or rebuild with another --name", name, r.Project)
	}

	bucket := r.Bucket
	if bucket == "" {
		if r.Region == "" {
			return img, errors.New("--region is required for the temporary bucket (or give --bucket)")
		}
		suffix := make([]byte, 4)
		_, _ = rand.Read(suffix)
		bucket = fmt.Sprintf("elemental-upload-%s-%s", r.Project, hex.EncodeToString(suffix))
		if len(bucket) > 63 {
			bucket = "elemental-upload-" + hex.EncodeToString(suffix)
		}
		r.Logger.Info("Creating the temporary bucket gs://%s", bucket)
		if err := a.CreateBucket(ctx, bucket, r.Region); err != nil {
			return img, err
		}
		defer func() {
			r.Logger.Info("Deleting the temporary bucket gs://%s", bucket)
			if err := a.DeleteBucket(context.WithoutCancel(ctx), bucket); err != nil {
				r.Logger.Warn("Could not delete the temporary bucket gs://%s: %v", bucket, err)
			}
		}()
	}

	object := filepath.Base(r.Path)
	r.Logger.Info("Uploading %s to gs://%s/%s", r.Path, bucket, object)
	info, err := os.Stat(r.Path)
	if err != nil {
		return img, err
	}
	spinner := progress.Start(r.Logger, "upload: starting")
	err = a.Upload(ctx, bucket, object, r.Path, spinner.Bytes("upload", info.Size()))
	spinner.Stop()
	if err != nil {
		return img, err
	}
	if r.Bucket != "" {
		defer func() {
			if err := a.DeleteObject(context.WithoutCancel(ctx), bucket, object); err != nil {
				r.Logger.Warn("Could not delete gs://%s/%s: %v", bucket, object, err)
			}
		}()
	}

	arch := "X86_64"
	if r.Arch == "arm64" {
		arch = "ARM64"
	}
	r.Logger.Info("Importing the image %s", name)
	spinner = progress.Start(r.Logger, "import: running")
	err = a.CreateImage(ctx, &compute.Image{
		Name:         name,
		Description:  "Elemental generic image: " + r.Release,
		Architecture: arch,
		RawDisk:      &compute.ImageRawDisk{Source: fmt.Sprintf("https://storage.googleapis.com/%s/%s", bucket, object)},
		GuestOsFeatures: []*compute.GuestOsFeature{
			{Type: "UEFI_COMPATIBLE"}, {Type: "GVNIC"}, {Type: "VIRTIO_SCSI_MULTIQUEUE"},
		},
		Labels: map[string]string{"elemental-image": "true", "elemental-sha256": r.SHA256[:min(len(r.SHA256), 63)]},
	})
	spinner.Stop()
	if err != nil {
		return img, fmt.Errorf("importing the image: %w", err)
	}
	return providers.UploadedImage{
		Provider: "gcp", Location: r.Project, ID: fmt.Sprintf("projects/%s/global/images/%s", r.Project, name),
		Created: time.Now().UTC().Truncate(time.Second),
	}, nil
}

// FindUploadedImage finds the project's image of the image's name.
func (provider) FindUploadedImage(ctx context.Context, r providers.UploadRequest) (providers.UploadedImage, bool, error) {
	a, err := newAPI(ctx, r.Project, r.Profile)
	if err != nil {
		return providers.UploadedImage{}, false, err
	}
	name := ImageName(r.Name)
	exists, err := a.ImageExists(ctx, name)
	if err != nil || !exists {
		return providers.UploadedImage{}, false, err
	}
	return providers.UploadedImage{Provider: "gcp", Location: r.Project, ID: fmt.Sprintf("projects/%s/global/images/%s", r.Project, name)}, true, nil
}

// DeleteImage deletes the image.
func (provider) DeleteImage(ctx context.Context, r providers.UploadRequest, img providers.UploadedImage) error {
	project := r.Project
	if project == "" {
		project = img.Location
	}
	a, err := newAPI(ctx, project, r.Profile)
	if err != nil {
		return err
	}
	r.Logger.Info("Deleting %s", img.ID)
	return a.DeleteImage(ctx, img.ID[strings.LastIndex(img.ID, "/")+1:])
}
