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

package aws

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

	"github.com/suse/elemental-deploy/internal/progress"
	"github.com/suse/elemental-deploy/internal/providers"
)

// Upload and deletion use the AWS SDK (see api).

// importPollInterval is how often the import, and a build, are checked. Tests shorten it.
var importPollInterval = 15 * time.Second

// DefaultVMImportRole is the VM Import service role image upload manages: its own, so that a
// vmimport role made for other uploads is never relied on or changed.
const DefaultVMImportRole = "elemental-vmimport"

// UploadImage imports an image (VMDK, or raw from older builds) as an AMI: staged in S3 (a
// temporary bucket unless one is given), imported as an EBS snapshot by VM Import, registered
// as a UEFI AMI, tagged.
func (provider) UploadImage(ctx context.Context, r providers.UploadRequest) (img providers.UploadedImage, err error) {
	if r.Region == "" {
		return img, errors.New("--region is required for aws")
	}
	a, err := newAPI(ctx, r.Region, r.Profile)
	if err != nil {
		return img, err
	}
	role := r.RoleName
	if role == "" {
		role = DefaultVMImportRole
	}

	// An AMI name is unique per account and region: fail before uploading anything.
	if existing, _, err := a.FindImage(ctx, r.Name); err != nil {
		return img, err
	} else if existing != "" {
		return img, fmt.Errorf("an AMI named %s exists in %s already (%s): delete it first (image delete), or rebuild with another --name",
			r.Name, r.Region, existing)
	}

	account, err := a.AccountID(ctx)
	if err != nil {
		return img, err
	}

	// The role must be able to read the staged image: checked before uploading anything.
	if err := ensureVMImportRole(ctx, a, role, r.CreateRole, r); err != nil {
		return img, err
	}

	bucket := r.Bucket
	uploaded := false
	if bucket == "" {
		suffix := make([]byte, 3)
		_, _ = rand.Read(suffix)
		bucket = fmt.Sprintf("elemental-upload-%s-%s-%s", account, r.Region, hex.EncodeToString(suffix))
		r.Logger.Info("Creating the temporary bucket %s", bucket)
		if err := a.CreateBucket(ctx, bucket); err != nil {
			return img, err
		}
		defer func() {
			// After an upload, a failure keeps the bucket: retrying with --bucket reuses it.
			if err != nil && uploaded {
				r.Logger.Warn("Keeping s3://%s with the uploaded image: retry with --bucket %s, or delete the bucket in the S3 console",
					bucket, bucket)
				return
			}
			r.Logger.Info("Deleting the temporary bucket %s", bucket)
			if err := a.DeleteBucket(context.WithoutCancel(ctx), bucket); err != nil {
				r.Logger.Warn("Could not delete the temporary bucket %s: %v", bucket, err)
			}
		}()
	}

	key := filepath.Base(r.Path)
	if r.Bucket != "" && sameSizeObject(ctx, a, bucket, key, r.Path) {
		r.Logger.Info("s3://%s/%s is uploaded already (same size): reusing it", bucket, key)
	} else {
		r.Logger.Info("Uploading %s to s3://%s/%s", r.Path, bucket, key)
		if err := upload(ctx, a, bucket, key, r); err != nil {
			return img, err
		}
	}
	uploaded = true
	if r.Bucket != "" {
		defer func() {
			if err != nil {
				return // kept for a retry
			}
			if err := a.DeleteObject(context.WithoutCancel(ctx), bucket, key); err != nil {
				r.Logger.Warn("Could not delete s3://%s/%s: %v", bucket, key, err)
			}
		}()
	}

	format := strings.ToUpper(r.Format)
	if format == "" {
		format = "RAW"
	}
	task, err := a.ImportSnapshot(ctx, role, r.Name, format, bucket, key)
	if err != nil {
		return img, err
	}
	r.Logger.Info("Importing the snapshot (%s)", task)
	snapshot, err := waitForImport(ctx, a, task, r)
	if err != nil {
		return img, err
	}

	r.Logger.Info("Registering the AMI %s", r.Name)
	ami, err := a.RegisterImage(ctx, r.Name, "Elemental generic image: "+r.Release, r.Arch, snapshot)
	if err != nil {
		return img, fmt.Errorf("registering the AMI (snapshot %s is kept): %w", snapshot, err)
	}
	if err := a.CreateTags(ctx, []string{ami, snapshot}, [][2]string{
		{"Name", r.Name}, {"elemental-image", r.Name}, {"elemental-sha256", r.SHA256}, {"elemental-release", tagValue(r.Release)},
	}); err != nil {
		r.Logger.Warn("Could not tag %s: %v", ami, err)
	}
	return providers.UploadedImage{Provider: "aws", Location: r.Region, ID: ami, Snapshot: snapshot, Created: time.Now().UTC().Truncate(time.Second)}, nil
}

// upload uploads the image file with its progress in a spinner.
func upload(ctx context.Context, a api, bucket, key string, r providers.UploadRequest) error {
	info, err := os.Stat(r.Path)
	if err != nil {
		return err
	}
	spinner := progress.Start(r.Logger, "upload: starting")
	defer spinner.Stop()
	return a.Upload(ctx, bucket, key, r.Path, spinner.Bytes("upload", info.Size()))
}

// FindUploadedImage finds the account's AMI of the image's name in the region.
func (provider) FindUploadedImage(ctx context.Context, r providers.UploadRequest) (providers.UploadedImage, bool, error) {
	a, err := newAPI(ctx, r.Region, r.Profile)
	if err != nil {
		return providers.UploadedImage{}, false, err
	}
	id, snapshots, err := a.FindImage(ctx, r.Name)
	if err != nil || id == "" {
		return providers.UploadedImage{}, false, err
	}
	img := providers.UploadedImage{Provider: "aws", Location: r.Region, ID: id}
	if len(snapshots) > 0 {
		img.Snapshot = snapshots[0]
	}
	return img, true, nil
}

// DeleteImage deregisters the AMI and deletes its snapshot.
func (provider) DeleteImage(ctx context.Context, r providers.UploadRequest, img providers.UploadedImage) error {
	region := r.Region
	if region == "" {
		region = img.Location
	}
	a, err := newAPI(ctx, region, r.Profile)
	if err != nil {
		return err
	}
	r.Logger.Info("Deregistering %s in %s", img.ID, img.Location)
	if err := a.DeregisterImage(ctx, img.ID); err != nil {
		return err
	}
	if img.Snapshot != "" {
		r.Logger.Info("Deleting the snapshot %s", img.Snapshot)
		if err := a.DeleteSnapshot(ctx, img.Snapshot); err != nil {
			return err
		}
	}
	return nil
}

// ensureVMImportRole makes sure VM Import can read the staged image. Its own role
// (DefaultVMImportRole) gets the upload policy (refreshed if it exists, created with
// createRole); a role named by the user is used as it is.
func ensureVMImportRole(ctx context.Context, a api, role string, create bool, r providers.UploadRequest) error {
	exists, err := a.RoleExists(ctx, role)
	if err != nil {
		return err
	}
	if role != DefaultVMImportRole {
		if !exists {
			return fmt.Errorf("the VM Import service role %q does not exist", role)
		}
		r.Logger.Warn("Using the existing role %s as it is: it must allow s3:GetObject on the upload bucket "+
			"(elemental-upload-*, or --bucket)", role)
		return nil
	}
	if !exists && !create {
		return fmt.Errorf("the VM Import service role %q does not exist: rerun with --create-role, or create it as described in docs/image-build.md", role)
	}
	if !exists {
		r.Logger.Info("Creating the VM Import service role %s", role)
	}
	trust := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"vmie.amazonaws.com"},` +
		`"Action":"sts:AssumeRole","Condition":{"StringEquals":{"sts:Externalid":"vmimport"}}}]}`
	buckets := `"arn:aws:s3:::elemental-upload-*","arn:aws:s3:::elemental-upload-*/*"`
	if r.Bucket != "" && !strings.HasPrefix(r.Bucket, "elemental-upload-") {
		buckets += fmt.Sprintf(`,"arn:aws:s3:::%[1]s","arn:aws:s3:::%[1]s/*"`, r.Bucket)
	}
	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:GetBucketLocation","s3:GetObject","s3:ListBucket"],` +
		`"Resource":[` + buckets + `]},{"Effect":"Allow","Action":["ec2:ModifySnapshotAttribute","ec2:CopySnapshot",` +
		`"ec2:RegisterImage","ec2:Describe*"],"Resource":"*"}]}`
	if !exists {
		if err := a.CreateRole(ctx, role, trust); err != nil {
			return err
		}
	}
	return a.PutRolePolicy(ctx, role, "elemental-image-upload", policy)
}

// sameSizeObject reports whether bucket has key with the size of the file at path.
func sameSizeObject(ctx context.Context, a api, bucket, key, path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	size, found, err := a.ObjectSize(ctx, bucket, key)
	return err == nil && found && size == info.Size()
}

// waitForImport polls the import task until it completes, and returns its snapshot.
func waitForImport(ctx context.Context, a api, task string, r providers.UploadRequest) (string, error) {
	var last string
	spinner := progress.Start(r.Logger, "import: pending")
	defer spinner.Stop()
	for {
		status, percent, snapshot, message, err := a.ImportStatus(ctx, task)
		if err != nil {
			return "", err
		}
		switch status {
		case "completed":
			return snapshot, nil
		case "deleted", "deleting", "error":
			return "", fmt.Errorf("the snapshot import failed: %s %s", status, message)
		}
		if line := importStatus(status, percent, message); line != last {
			spinner.Status("import: " + line)
			spinner.Log(func() { r.Logger.Info("  import: %s", line) })
			last = line
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("waiting for the snapshot import %s: %w", task, ctx.Err())
		case <-time.After(importPollInterval):
		}
	}
}

// importStatus is "active", "active 19%", "active 19% downloading/converting".
func importStatus(status, progress, message string) string {
	parts := []string{status}
	if progress != "" && progress != "None" {
		parts = append(parts, progress+"%")
	}
	if message != "" && message != "None" {
		parts = append(parts, message)
	}
	return strings.Join(parts, " ")
}

// tagValue fits a tag value (at most 256 characters).
func tagValue(s string) string {
	if len(s) > 256 {
		return s[:256]
	}
	return s
}
