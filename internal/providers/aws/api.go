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
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"

	"github.com/suse/elemental-deploy/internal/progress"
)

// api is what elemental3-deploy does with AWS, outside Terraform: image upload and deletion,
// and following image builds. Tests replace it.
type api interface {
	// FindImage returns the ID of the account's AMI of that name in the region, "" if none, and
	// the snapshots it is made of.
	FindImage(ctx context.Context, name string) (id string, snapshots []string, err error)
	AccountID(ctx context.Context) (string, error)
	RoleExists(ctx context.Context, name string) (bool, error)
	CreateRole(ctx context.Context, name, trustPolicy string) error
	PutRolePolicy(ctx context.Context, role, policyName, policy string) error
	// CreateBucket creates a private bucket in the region.
	CreateBucket(ctx context.Context, bucket string) error
	// DeleteBucket deletes a bucket and what it holds.
	DeleteBucket(ctx context.Context, bucket string) error
	// ObjectSize returns the size of an object; found is false when it does not exist.
	ObjectSize(ctx context.Context, bucket, key string) (size int64, found bool, err error)
	GetObject(ctx context.Context, bucket, key string) ([]byte, error)
	Upload(ctx context.Context, bucket, key, path string, report func(done int64)) error
	DeleteObject(ctx context.Context, bucket, key string) error
	ImportSnapshot(ctx context.Context, role, description, format, bucket, key string) (task string, err error)
	ImportStatus(ctx context.Context, task string) (status, percent, snapshot, message string, err error)
	RegisterImage(ctx context.Context, name, description, arch, snapshot string) (string, error)
	CreateTags(ctx context.Context, resources []string, tags [][2]string) error
	// DeregisterImage and DeleteSnapshot succeed when there is nothing to delete.
	DeregisterImage(ctx context.Context, id string) error
	DeleteSnapshot(ctx context.Context, id string) error
	// ConsoleOutput is the latest serial console output of an instance.
	ConsoleOutput(ctx context.Context, instance string) (string, error)
	InstanceState(ctx context.Context, instance string) (string, error)
}

// newAPI connects to AWS in region with the credentials of profile (empty: the environment's,
// as the AWS CLI would). Tests replace it.
var newAPI = func(ctx context.Context, region, profile string) (api, error) {
	opts := []func(*config.LoadOptions) error{config.WithRegion(region)}
	if profile != "" {
		opts = append(opts, config.WithSharedConfigProfile(profile))
	}
	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("AWS credentials: %w", err)
	}
	return sdk{region: region, ec2: ec2.NewFromConfig(cfg), s3: s3.NewFromConfig(cfg), iam: iam.NewFromConfig(cfg), sts: sts.NewFromConfig(cfg)}, nil
}

type sdk struct {
	region string
	ec2    *ec2.Client
	s3     *s3.Client
	iam    *iam.Client
	sts    *sts.Client
}

// errorCode is the AWS error code of err, e.g. InvalidAMIID.NotFound.
func errorCode(err error) string {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		return ae.ErrorCode()
	}
	return ""
}

func notFound(err error) bool {
	var re *awshttp.ResponseError
	return errors.As(err, &re) && re.HTTPStatusCode() == http.StatusNotFound
}

func (a sdk) FindImage(ctx context.Context, name string) (string, []string, error) {
	out, err := a.ec2.DescribeImages(ctx, &ec2.DescribeImagesInput{
		Owners:  []string{"self"},
		Filters: []ec2types.Filter{{Name: aws.String("name"), Values: []string{name}}},
	})
	if err != nil || len(out.Images) == 0 {
		return "", nil, err
	}
	var snapshots []string
	for _, m := range out.Images[0].BlockDeviceMappings {
		if m.Ebs != nil && m.Ebs.SnapshotId != nil {
			snapshots = append(snapshots, *m.Ebs.SnapshotId)
		}
	}
	return aws.ToString(out.Images[0].ImageId), snapshots, nil
}

func (a sdk) AccountID(ctx context.Context) (string, error) {
	out, err := a.sts.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return "", err
	}
	return aws.ToString(out.Account), nil
}

func (a sdk) RoleExists(ctx context.Context, name string) (bool, error) {
	_, err := a.iam.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(name)})
	var nse *iamtypes.NoSuchEntityException
	if errors.As(err, &nse) {
		return false, nil
	}
	return err == nil, err
}

func (a sdk) CreateRole(ctx context.Context, name, trustPolicy string) error {
	_, err := a.iam.CreateRole(ctx, &iam.CreateRoleInput{RoleName: aws.String(name), AssumeRolePolicyDocument: aws.String(trustPolicy)})
	return err
}

func (a sdk) PutRolePolicy(ctx context.Context, role, policyName, policy string) error {
	_, err := a.iam.PutRolePolicy(ctx, &iam.PutRolePolicyInput{RoleName: aws.String(role), PolicyName: aws.String(policyName), PolicyDocument: aws.String(policy)})
	return err
}

func (a sdk) CreateBucket(ctx context.Context, bucket string) error {
	in := &s3.CreateBucketInput{Bucket: aws.String(bucket)}
	if a.region != "us-east-1" {
		in.CreateBucketConfiguration = &s3types.CreateBucketConfiguration{LocationConstraint: s3types.BucketLocationConstraint(a.region)}
	}
	if _, err := a.s3.CreateBucket(ctx, in); err != nil {
		return err
	}
	_, err := a.s3.PutPublicAccessBlock(ctx, &s3.PutPublicAccessBlockInput{
		Bucket: aws.String(bucket),
		PublicAccessBlockConfiguration: &s3types.PublicAccessBlockConfiguration{
			BlockPublicAcls: aws.Bool(true), IgnorePublicAcls: aws.Bool(true), BlockPublicPolicy: aws.Bool(true), RestrictPublicBuckets: aws.Bool(true),
		},
	})
	return err
}

func (a sdk) DeleteBucket(ctx context.Context, bucket string) error {
	pages := s3.NewListObjectsV2Paginator(a.s3, &s3.ListObjectsV2Input{Bucket: aws.String(bucket)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return err
		}
		if len(page.Contents) == 0 {
			continue
		}
		var ids []s3types.ObjectIdentifier
		for _, o := range page.Contents {
			ids = append(ids, s3types.ObjectIdentifier{Key: o.Key})
		}
		if _, err := a.s3.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: aws.String(bucket), Delete: &s3types.Delete{Objects: ids, Quiet: aws.Bool(true)}}); err != nil {
			return err
		}
	}
	_, err := a.s3.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String(bucket)})
	return err
}

func (a sdk) ObjectSize(ctx context.Context, bucket, key string) (int64, bool, error) {
	out, err := a.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if notFound(err) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return aws.ToInt64(out.ContentLength), true, nil
}

func (a sdk) GetObject(ctx context.Context, bucket, key string) ([]byte, error) {
	out, err := a.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		return nil, err
	}
	defer func() { _ = out.Body.Close() }()
	return io.ReadAll(out.Body)
}

// Upload uploads a file in parts (an image is several GiB, beyond a single PutObject).
func (a sdk) Upload(ctx context.Context, bucket, key, path string, report func(done int64)) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	uploader := manager.NewUploader(a.s3, func(u *manager.Uploader) { //nolint:staticcheck // works; transfermanager is still new
		u.PartSize = 64 << 20
		u.Concurrency = 4
	})
	_, err = uploader.Upload(ctx, &s3.PutObjectInput{ //nolint:staticcheck
		Bucket: aws.String(bucket), Key: aws.String(key), Body: &progress.CountingReader{R: f, Report: report},
	})
	return err
}

func (a sdk) DeleteObject(ctx context.Context, bucket, key string) error {
	_, err := a.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	return err
}

func (a sdk) ImportSnapshot(ctx context.Context, role, description, format, bucket, key string) (string, error) {
	out, err := a.ec2.ImportSnapshot(ctx, &ec2.ImportSnapshotInput{
		Description: aws.String(description),
		RoleName:    aws.String(role),
		DiskContainer: &ec2types.SnapshotDiskContainer{
			Format:     aws.String(format),
			UserBucket: &ec2types.UserBucket{S3Bucket: aws.String(bucket), S3Key: aws.String(key)},
		},
	})
	if err != nil {
		return "", err
	}
	return aws.ToString(out.ImportTaskId), nil
}

func (a sdk) ImportStatus(ctx context.Context, task string) (string, string, string, string, error) {
	out, err := a.ec2.DescribeImportSnapshotTasks(ctx, &ec2.DescribeImportSnapshotTasksInput{ImportTaskIds: []string{task}})
	if err != nil {
		return "", "", "", "", err
	}
	if len(out.ImportSnapshotTasks) == 0 || out.ImportSnapshotTasks[0].SnapshotTaskDetail == nil {
		return "pending", "", "", "", nil
	}
	d := out.ImportSnapshotTasks[0].SnapshotTaskDetail
	return aws.ToString(d.Status), aws.ToString(d.Progress), aws.ToString(d.SnapshotId), aws.ToString(d.StatusMessage), nil
}

func (a sdk) RegisterImage(ctx context.Context, name, description, arch, snapshot string) (string, error) {
	out, err := a.ec2.RegisterImage(ctx, &ec2.RegisterImageInput{
		Name:               aws.String(name),
		Description:        aws.String(description),
		Architecture:       ec2types.ArchitectureValues(arch),
		VirtualizationType: aws.String("hvm"),
		BootMode:           ec2types.BootModeValuesUefi,
		EnaSupport:         aws.Bool(true),
		ImdsSupport:        ec2types.ImdsSupportValuesV20,
		RootDeviceName:     aws.String("/dev/xvda"),
		BlockDeviceMappings: []ec2types.BlockDeviceMapping{{
			DeviceName: aws.String("/dev/xvda"),
			Ebs:        &ec2types.EbsBlockDevice{SnapshotId: aws.String(snapshot), VolumeType: ec2types.VolumeTypeGp3, DeleteOnTermination: aws.Bool(true)},
		}},
	})
	if err != nil {
		return "", err
	}
	return aws.ToString(out.ImageId), nil
}

func (a sdk) CreateTags(ctx context.Context, resources []string, tags [][2]string) error {
	in := &ec2.CreateTagsInput{Resources: resources}
	for _, t := range tags {
		in.Tags = append(in.Tags, ec2types.Tag{Key: aws.String(t[0]), Value: aws.String(t[1])})
	}
	_, err := a.ec2.CreateTags(ctx, in)
	return err
}

func (a sdk) DeregisterImage(ctx context.Context, id string) error {
	_, err := a.ec2.DeregisterImage(ctx, &ec2.DeregisterImageInput{ImageId: aws.String(id)})
	if c := errorCode(err); c == "InvalidAMIID.NotFound" || c == "InvalidAMIID.Unavailable" {
		return nil
	}
	return err
}

func (a sdk) DeleteSnapshot(ctx context.Context, id string) error {
	_, err := a.ec2.DeleteSnapshot(ctx, &ec2.DeleteSnapshotInput{SnapshotId: aws.String(id)})
	if errorCode(err) == "InvalidSnapshot.NotFound" {
		return nil
	}
	return err
}

func (a sdk) ConsoleOutput(ctx context.Context, instance string) (string, error) {
	out, err := a.ec2.GetConsoleOutput(ctx, &ec2.GetConsoleOutputInput{InstanceId: aws.String(instance), Latest: aws.Bool(true)})
	if err != nil {
		return "", err
	}
	data, err := base64.StdEncoding.DecodeString(aws.ToString(out.Output))
	return string(data), err
}

func (a sdk) InstanceState(ctx context.Context, instance string) (string, error) {
	out, err := a.ec2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{instance}})
	if err != nil {
		return "", err
	}
	for _, r := range out.Reservations {
		for _, i := range r.Instances {
			if i.State != nil {
				return string(i.State.Name), nil
			}
		}
	}
	return "", nil
}
