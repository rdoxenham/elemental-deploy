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
	"fmt"
	"io"
	"net/http"
	"os"

	"github.com/oracle/oci-go-sdk/v65/common"
	"github.com/oracle/oci-go-sdk/v65/core"
	"github.com/oracle/oci-go-sdk/v65/objectstorage"
)

// existingImage is an image found by name.
type existingImage struct {
	ID, State, SHA256 string
}

// api is what elemental3-deploy does with OCI, outside Terraform: image upload and deletion, and
// emptying a build bucket before it is destroyed. Tests replace it.
type api interface {
	// FindImage returns the compartment's first image of that name, nil if none.
	FindImage(ctx context.Context, compartment, name string) (*existingImage, error)
	Namespace(ctx context.Context) (string, error)
	CreateBucket(ctx context.Context, compartment, namespace, bucket string) error
	// EmptyBucket deletes a bucket's objects and pre-authenticated requests.
	EmptyBucket(ctx context.Context, namespace, bucket string) error
	DeleteBucket(ctx context.Context, namespace, bucket string) error
	Upload(ctx context.Context, namespace, bucket, object, path string, report func(done int64)) error
	DeleteObject(ctx context.Context, namespace, bucket, object string) error
	// ImportImage starts importing a QCOW2 object as a custom image and returns its ID.
	ImportImage(ctx context.Context, compartment, namespace, bucket, object, name string, tags map[string]string) (string, error)
	ImageState(ctx context.Context, id string) (string, error)
	HasCapabilitySchema(ctx context.Context, compartment, image string) (bool, error)
	// SetUEFI gives an image a capability schema with UEFI firmware.
	SetUEFI(ctx context.Context, compartment, image, name string) error
	AddShapeCompatibility(ctx context.Context, image, shape string) error
	// DeleteImage succeeds when there is nothing to delete.
	DeleteImage(ctx context.Context, id string) error
}

// configProvider is the SDK's configuration for a profile of the OCI configuration: an API key
// or a session token (see AuthMethod).
func configProvider(profile string) common.ConfigurationProvider {
	if profile == "" {
		profile = DefaultProfile
	}
	if AuthMethod(profile) == AuthSecurityToken {
		return common.CustomProfileSessionTokenConfigProvider(configFile(), profile)
	}
	return common.CustomProfileConfigProvider(configFile(), profile)
}

// newAPI connects to OCI in region with a profile of the OCI configuration (empty: DEFAULT).
// Tests replace it.
var newAPI = func(_ context.Context, region, profile string) (api, error) {
	p := configProvider(profile)
	compute, err := core.NewComputeClientWithConfigurationProvider(p)
	if err != nil {
		return nil, fmt.Errorf("OCI credentials (profile %s of %s): %w", profileName(profile), configFile(), err)
	}
	storage, err := objectstorage.NewObjectStorageClientWithConfigurationProvider(p)
	if err != nil {
		return nil, fmt.Errorf("OCI credentials (profile %s of %s): %w", profileName(profile), configFile(), err)
	}
	compute.SetRegion(region)
	storage.SetRegion(region)
	return sdk{compute: compute, storage: storage}, nil
}

func profileName(profile string) string {
	if profile == "" {
		return DefaultProfile
	}
	return profile
}

type sdk struct {
	compute core.ComputeClient
	storage objectstorage.ObjectStorageClient
}

func notFound(err error) bool {
	f, ok := common.IsServiceError(err)
	return ok && f.GetHTTPStatusCode() == http.StatusNotFound
}

func (a sdk) FindImage(ctx context.Context, compartment, name string) (*existingImage, error) {
	out, err := a.compute.ListImages(ctx, core.ListImagesRequest{CompartmentId: &compartment, DisplayName: &name})
	if err != nil || len(out.Items) == 0 {
		return nil, err
	}
	i := out.Items[0]
	return &existingImage{ID: *i.Id, State: string(i.LifecycleState), SHA256: i.FreeformTags["elemental-sha256"]}, nil
}

func (a sdk) Namespace(ctx context.Context) (string, error) {
	out, err := a.storage.GetNamespace(ctx, objectstorage.GetNamespaceRequest{})
	if err != nil {
		return "", err
	}
	return *out.Value, nil
}

func (a sdk) CreateBucket(ctx context.Context, compartment, namespace, bucket string) error {
	_, err := a.storage.CreateBucket(ctx, objectstorage.CreateBucketRequest{
		NamespaceName: &namespace,
		CreateBucketDetails: objectstorage.CreateBucketDetails{
			Name: &bucket, CompartmentId: &compartment,
			PublicAccessType: objectstorage.CreateBucketDetailsPublicAccessTypeNopublicaccess,
		},
	})
	return err
}

func (a sdk) EmptyBucket(ctx context.Context, namespace, bucket string) error {
	var page *string
	for {
		pars, err := a.storage.ListPreauthenticatedRequests(ctx, objectstorage.ListPreauthenticatedRequestsRequest{
			NamespaceName: &namespace, BucketName: &bucket, Page: page,
		})
		if notFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, p := range pars.Items {
			if _, err := a.storage.DeletePreauthenticatedRequest(ctx, objectstorage.DeletePreauthenticatedRequestRequest{
				NamespaceName: &namespace, BucketName: &bucket, ParId: p.Id,
			}); err != nil && !notFound(err) {
				return err
			}
		}
		if page = pars.OpcNextPage; page == nil {
			break
		}
	}
	var start *string
	for {
		objs, err := a.storage.ListObjects(ctx, objectstorage.ListObjectsRequest{NamespaceName: &namespace, BucketName: &bucket, Start: start})
		if err != nil {
			return err
		}
		for _, o := range objs.Objects {
			if err := a.DeleteObject(ctx, namespace, bucket, *o.Name); err != nil {
				return err
			}
		}
		if start = objs.NextStartWith; start == nil {
			return nil
		}
	}
}

func (a sdk) DeleteBucket(ctx context.Context, namespace, bucket string) error {
	if err := a.EmptyBucket(ctx, namespace, bucket); err != nil {
		return err
	}
	_, err := a.storage.DeleteBucket(ctx, objectstorage.DeleteBucketRequest{NamespaceName: &namespace, BucketName: &bucket})
	if notFound(err) {
		return nil
	}
	return err
}

// countingFile reports the bytes read; seeking (the SDK rewinds to retry) restarts the count.
type countingFile struct {
	f      *os.File
	report func(done int64)
	done   int64
}

func (c *countingFile) Read(p []byte) (int, error) {
	n, err := c.f.Read(p)
	c.done += int64(n)
	if n > 0 {
		c.report(c.done)
	}
	return n, err
}

func (c *countingFile) Seek(offset int64, whence int) (int64, error) {
	pos, err := c.f.Seek(offset, whence)
	c.done = pos
	return pos, err
}

func (c *countingFile) Close() error { return c.f.Close() }

// Upload uploads a file in one request (Object Storage takes up to 50 GiB that way).
func (a sdk) Upload(ctx context.Context, namespace, bucket, object, path string, report func(done int64)) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	size := info.Size()
	body := &countingFile{f: f, report: report}
	defer func() { _ = body.Close() }()
	_, err = a.storage.PutObject(ctx, objectstorage.PutObjectRequest{
		NamespaceName: &namespace, BucketName: &bucket, ObjectName: &object, ContentLength: &size, PutObjectBody: body,
	})
	return err
}

var _ io.ReadSeekCloser = (*countingFile)(nil)

func (a sdk) DeleteObject(ctx context.Context, namespace, bucket, object string) error {
	_, err := a.storage.DeleteObject(ctx, objectstorage.DeleteObjectRequest{NamespaceName: &namespace, BucketName: &bucket, ObjectName: &object})
	if notFound(err) {
		return nil
	}
	return err
}

func (a sdk) ImportImage(ctx context.Context, compartment, namespace, bucket, object, name string, tags map[string]string) (string, error) {
	out, err := a.compute.CreateImage(ctx, core.CreateImageRequest{CreateImageDetails: core.CreateImageDetails{
		CompartmentId: &compartment,
		DisplayName:   &name,
		LaunchMode:    core.CreateImageDetailsLaunchModeParavirtualized,
		FreeformTags:  tags,
		ImageSourceDetails: core.ImageSourceViaObjectStorageTupleDetails{
			NamespaceName: &namespace, BucketName: &bucket, ObjectName: &object,
			SourceImageType: core.ImageSourceDetailsSourceImageTypeQcow2,
		},
	}})
	if err != nil {
		return "", err
	}
	return *out.Id, nil
}

func (a sdk) ImageState(ctx context.Context, id string) (string, error) {
	out, err := a.compute.GetImage(ctx, core.GetImageRequest{ImageId: &id})
	if err != nil {
		return "", err
	}
	return string(out.LifecycleState), nil
}

func (a sdk) HasCapabilitySchema(ctx context.Context, compartment, image string) (bool, error) {
	out, err := a.compute.ListComputeImageCapabilitySchemas(ctx, core.ListComputeImageCapabilitySchemasRequest{CompartmentId: &compartment, ImageId: &image})
	if err != nil {
		return false, err
	}
	return len(out.Items) > 0, nil
}

func (a sdk) SetUEFI(ctx context.Context, compartment, image, name string) error {
	global, err := a.compute.ListComputeGlobalImageCapabilitySchemas(ctx, core.ListComputeGlobalImageCapabilitySchemasRequest{})
	if err != nil {
		return err
	}
	if len(global.Items) == 0 || global.Items[0].CurrentVersionName == nil {
		return fmt.Errorf("OCI lists no global image capability schema")
	}
	_, err = a.compute.CreateComputeImageCapabilitySchema(ctx, core.CreateComputeImageCapabilitySchemaRequest{
		CreateComputeImageCapabilitySchemaDetails: core.CreateComputeImageCapabilitySchemaDetails{
			CompartmentId: &compartment,
			ImageId:       &image,
			DisplayName:   &name,
			ComputeGlobalImageCapabilitySchemaVersionName: global.Items[0].CurrentVersionName,
			SchemaData: map[string]core.ImageCapabilitySchemaDescriptor{
				"Compute.Firmware": core.EnumStringImageCapabilitySchemaDescriptor{
					Source: core.ImageCapabilitySchemaDescriptorSourceImage, Values: []string{"UEFI_64"}, DefaultValue: common.String("UEFI_64"),
				},
			},
		},
	})
	return err
}

func (a sdk) AddShapeCompatibility(ctx context.Context, image, shape string) error {
	_, err := a.compute.AddImageShapeCompatibilityEntry(ctx, core.AddImageShapeCompatibilityEntryRequest{ImageId: &image, ShapeName: &shape})
	return err
}

func (a sdk) DeleteImage(ctx context.Context, id string) error {
	_, err := a.compute.DeleteImage(ctx, core.DeleteImageRequest{ImageId: &id})
	if notFound(err) {
		return nil
	}
	return err
}
