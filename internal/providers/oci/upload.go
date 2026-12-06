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

package oci

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/suse/elemental-deploy/internal/progress"
	"github.com/suse/elemental-deploy/internal/providers"
)

// importPollInterval is how often an import is checked. Tests shorten it.
var importPollInterval = 20 * time.Second

// armShapes are the Ampere shapes an arm64 image is made compatible with.
var armShapes = []string{"VM.Standard.A1.Flex", "VM.Standard.A2.Flex", "VM.Standard.A4.Flex"}

// UploadImage imports a qcow2 as a custom image: staged in Object Storage (a temporary bucket
// unless one is given), imported, and set to UEFI.
func (provider) UploadImage(ctx context.Context, r providers.UploadRequest) (img providers.UploadedImage, err error) {
	if r.Region == "" || r.Compartment == "" {
		return img, errors.New("--region and --compartment are required for oci")
	}
	if !compartmentRe.MatchString(r.Compartment) {
		return img, fmt.Errorf("--compartment must be a compartment OCID (ocid1.compartment...), got %s", r.Compartment)
	}
	a, err := newAPI(ctx, r.Region, r.Profile)
	if err != nil {
		return img, err
	}

	// Display names are not unique on OCI: refuse a second image of the same name, unless it is
	// this image file, imported by an upload that failed afterwards: then it is finished.
	existing, err := a.FindImage(ctx, r.Compartment, r.Name)
	if err != nil {
		return img, err
	}
	if existing != nil {
		if existing.State == "AVAILABLE" && existing.SHA256 == r.SHA256 {
			r.Logger.Info("%s is imported already (%s): finishing it", r.Name, existing.ID)
			return finishImage(ctx, a, existing.ID, r)
		}
		return img, fmt.Errorf("an image named %s exists in %s already (%s): delete it first (image delete), or rebuild with another --name",
			r.Name, r.Region, existing.ID)
	}

	namespace, err := a.Namespace(ctx)
	if err != nil {
		return img, err
	}
	bucket := r.Bucket
	if bucket == "" {
		suffix := make([]byte, 3)
		_, _ = rand.Read(suffix)
		bucket = "elemental-upload-" + hex.EncodeToString(suffix)
		r.Logger.Info("Creating the temporary bucket %s", bucket)
		if err := a.CreateBucket(ctx, r.Compartment, namespace, bucket); err != nil {
			return img, err
		}
		defer func() {
			r.Logger.Info("Deleting the temporary bucket %s", bucket)
			if err := a.DeleteBucket(context.WithoutCancel(ctx), namespace, bucket); err != nil {
				r.Logger.Warn("Could not delete the temporary bucket %s: %v", bucket, err)
			}
		}()
	}

	object := filepath.Base(r.Path)
	r.Logger.Info("Uploading %s to %s/%s", r.Path, bucket, object)
	info, err := os.Stat(r.Path)
	if err != nil {
		return img, err
	}
	spinner := progress.Start(r.Logger, "upload: starting")
	err = a.Upload(ctx, namespace, bucket, object, r.Path, spinner.Bytes("upload", info.Size()))
	spinner.Stop()
	if err != nil {
		return img, err
	}
	if r.Bucket != "" {
		defer func() {
			if err := a.DeleteObject(context.WithoutCancel(ctx), namespace, bucket, object); err != nil {
				r.Logger.Warn("Could not delete %s/%s: %v", bucket, object, err)
			}
		}()
	}

	id, err := a.ImportImage(ctx, r.Compartment, namespace, bucket, object, r.Name,
		map[string]string{"elemental-image": r.Name, "elemental-sha256": r.SHA256})
	if err != nil {
		return img, err
	}
	r.Logger.Info("Importing the image (%s)", id)
	if err := waitForImport(ctx, a, id, r); err != nil {
		return img, err
	}
	return finishImage(ctx, a, id, r)
}

// finishImage sets an imported image to UEFI, and makes arm64 images compatible with the Ampere
// shapes. Running it again on a finished image changes nothing.
func finishImage(ctx context.Context, a api, id string, r providers.UploadRequest) (img providers.UploadedImage, err error) {
	has, err := a.HasCapabilitySchema(ctx, r.Compartment, id)
	if err != nil {
		return img, err
	}
	if !has {
		r.Logger.Info("Setting the image's firmware to UEFI")
		if err := a.SetUEFI(ctx, r.Compartment, id, r.Name); err != nil {
			return img, fmt.Errorf("setting %s to UEFI (rerun image upload to retry): %w", id, err)
		}
	}
	if r.Arch == "arm64" {
		for _, shape := range armShapes {
			if err := a.AddShapeCompatibility(ctx, id, shape); err != nil {
				r.Logger.Warn("Could not make %s compatible with %s: %v", id, shape, err)
			}
		}
	}
	return providers.UploadedImage{Provider: "oci", Location: r.Region, ID: id, Created: time.Now().UTC().Truncate(time.Second)}, nil
}

// FindUploadedImage finds the compartment's image of the image's name in the region.
func (provider) FindUploadedImage(ctx context.Context, r providers.UploadRequest) (providers.UploadedImage, bool, error) {
	if !compartmentRe.MatchString(r.Compartment) {
		return providers.UploadedImage{}, false, errors.New("--compartment (a compartment OCID) is needed to find the image")
	}
	a, err := newAPI(ctx, r.Region, r.Profile)
	if err != nil {
		return providers.UploadedImage{}, false, err
	}
	existing, err := a.FindImage(ctx, r.Compartment, r.Name)
	if err != nil || existing == nil {
		return providers.UploadedImage{}, false, err
	}
	return providers.UploadedImage{Provider: "oci", Location: r.Region, ID: existing.ID}, true, nil
}

// DeleteImage deletes the custom image.
func (provider) DeleteImage(ctx context.Context, r providers.UploadRequest, img providers.UploadedImage) error {
	region := r.Region
	if region == "" {
		region = img.Location
	}
	a, err := newAPI(ctx, region, r.Profile)
	if err != nil {
		return err
	}
	r.Logger.Info("Deleting %s in %s", img.ID, img.Location)
	return a.DeleteImage(ctx, img.ID)
}

// waitForImport polls the image until it is available.
func waitForImport(ctx context.Context, a api, id string, r providers.UploadRequest) error {
	spinner := progress.Start(r.Logger, "import: IMPORTING")
	defer spinner.Stop()
	for {
		state, err := a.ImageState(ctx, id)
		if err != nil {
			return err
		}
		switch state {
		case "AVAILABLE":
			return nil
		case "DELETED", "DISABLED":
			return fmt.Errorf("the image import failed: %s is %s (see its work request in the console)", id, state)
		}
		spinner.Status("import: " + state)
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for the import of %s: %w", id, ctx.Err())
		case <-time.After(importPollInterval):
		}
	}
}
