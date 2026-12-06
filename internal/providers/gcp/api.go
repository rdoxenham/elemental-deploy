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
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"

	"google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	"google.golang.org/api/storage/v1"
)

// api is what elemental3-deploy does with Google Cloud, outside Terraform: image upload and
// deletion, and following image builds. Tests replace it.
type api interface {
	ImageExists(ctx context.Context, name string) (bool, error)
	// CreateImage creates an image and waits until it is ready.
	CreateImage(ctx context.Context, image *compute.Image) error
	// DeleteImage succeeds when there is nothing to delete.
	DeleteImage(ctx context.Context, name string) error
	// CreateBucket creates a private bucket in location.
	CreateBucket(ctx context.Context, bucket, location string) error
	// DeleteBucket deletes a bucket and what it holds.
	DeleteBucket(ctx context.Context, bucket string) error
	Upload(ctx context.Context, bucket, object, path string, report func(done int64)) error
	DeleteObject(ctx context.Context, bucket, object string) error
	// SerialOutput returns an instance's serial console output from offset start, and the
	// offset to read from next.
	SerialOutput(ctx context.Context, zone, instance string, start int64) (string, int64, error)
	InstanceStatus(ctx context.Context, zone, instance string) (string, error)
}

// newAPI connects to Google Cloud for project with the Application Default Credentials of
// profile (a gcloud configuration directory, see ConfigDir; empty: the environment's). Tests
// replace it.
var newAPI = func(ctx context.Context, project, profile string) (api, error) {
	var opts []option.ClientOption
	if profile != "" {
		dir, err := ConfigDir(profile)
		if err != nil {
			return nil, err
		}
		opts = append(opts, option.WithCredentialsFile(filepath.Join(dir, adcFile))) //nolint:staticcheck // ADC files of gcloud
	}
	c, err := compute.NewService(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("Google Cloud credentials: %w", err)
	}
	s, err := storage.NewService(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("Google Cloud credentials: %w", err)
	}
	creds := "the default Application Default Credentials (no profile)"
	if profile != "" {
		creds = "the Application Default Credentials of profile " + profile
	}
	return sdk{project: project, compute: c, storage: s, creds: creds}, nil
}

type sdk struct {
	project string
	compute *compute.Service
	storage *storage.Service
	// creds says which credentials are used, for permission errors.
	creds string
}

// explain adds which credentials were refused, and the project, to a permission error: with
// several Google accounts, the wrong one is the usual cause.
func (a sdk) explain(err error) error {
	var ge *googleapi.Error
	if errors.As(err, &ge) && (ge.Code == http.StatusForbidden || ge.Code == http.StatusUnauthorized) {
		return fmt.Errorf("%w (with %s, in project %s: another account? see --profile / cloud.profile)", err, a.creds, a.project)
	}
	return err
}

func notFound(err error) bool {
	var ge *googleapi.Error
	return errors.As(err, &ge) && ge.Code == http.StatusNotFound
}

func (a sdk) ImageExists(ctx context.Context, name string) (bool, error) {
	_, err := a.compute.Images.Get(a.project, name).Context(ctx).Do()
	if notFound(err) {
		return false, nil
	}
	return err == nil, a.explain(err)
}

// waitGlobal waits for a global operation to finish.
func (a sdk) waitGlobal(ctx context.Context, op *compute.Operation) error {
	for op.Status != "DONE" {
		var err error
		if op, err = a.compute.GlobalOperations.Wait(a.project, op.Name).Context(ctx).Do(); err != nil {
			return err
		}
	}
	if op.Error != nil && len(op.Error.Errors) > 0 {
		e := op.Error.Errors[0]
		return fmt.Errorf("%s: %s", e.Code, e.Message)
	}
	return nil
}

func (a sdk) CreateImage(ctx context.Context, image *compute.Image) error {
	op, err := a.compute.Images.Insert(a.project, image).Context(ctx).Do()
	if err != nil {
		return a.explain(err)
	}
	return a.waitGlobal(ctx, op)
}

func (a sdk) DeleteImage(ctx context.Context, name string) error {
	op, err := a.compute.Images.Delete(a.project, name).Context(ctx).Do()
	if notFound(err) {
		return nil
	}
	if err != nil {
		return a.explain(err)
	}
	return a.waitGlobal(ctx, op)
}

func (a sdk) CreateBucket(ctx context.Context, bucket, location string) error {
	_, err := a.storage.Buckets.Insert(a.project, &storage.Bucket{
		Name:     bucket,
		Location: location,
		IamConfiguration: &storage.BucketIamConfiguration{
			UniformBucketLevelAccess: &storage.BucketIamConfigurationUniformBucketLevelAccess{Enabled: true},
			PublicAccessPrevention:   "enforced",
		},
	}).Context(ctx).Do()
	return a.explain(err)
}

func (a sdk) DeleteBucket(ctx context.Context, bucket string) error {
	err := a.storage.Objects.List(bucket).Pages(ctx, func(objs *storage.Objects) error {
		for _, o := range objs.Items {
			if err := a.storage.Objects.Delete(bucket, o.Name).Context(ctx).Do(); err != nil && !notFound(err) {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return a.storage.Buckets.Delete(bucket).Context(ctx).Do()
}

// Upload uploads a file in resumable chunks.
func (a sdk) Upload(ctx context.Context, bucket, object, path string, report func(done int64)) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	_, err = a.storage.Objects.Insert(bucket, &storage.Object{Name: object}).
		Media(f, googleapi.ChunkSize(32<<20)).
		ProgressUpdater(func(current, _ int64) { report(current) }).
		Context(ctx).Do()
	return err
}

func (a sdk) DeleteObject(ctx context.Context, bucket, object string) error {
	err := a.storage.Objects.Delete(bucket, object).Context(ctx).Do()
	if notFound(err) {
		return nil
	}
	return err
}

func (a sdk) SerialOutput(ctx context.Context, zone, instance string, start int64) (string, int64, error) {
	out, err := a.compute.Instances.GetSerialPortOutput(a.project, zone, instance).Port(1).Start(start).Context(ctx).Do()
	if err != nil {
		return "", start, a.explain(err)
	}
	return out.Contents, out.Next, nil
}

func (a sdk) InstanceStatus(ctx context.Context, zone, instance string) (string, error) {
	i, err := a.compute.Instances.Get(a.project, zone, instance).Context(ctx).Do()
	if err != nil {
		return "", err
	}
	return i.Status, nil
}
