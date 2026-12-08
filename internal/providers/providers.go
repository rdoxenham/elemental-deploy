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

// Package providers defines what a cloud provider contributes to a deployment: two
// Terraform root modules and the glue between them and the rendered configuration.
//
// A deployment runs in three steps:
//
//  1. the infra module creates everything nodes depend on (network, load balancers,
//     firewall) and outputs the cluster's endpoints;
//  2. the configuration is rendered as Ignition with those endpoints;
//  3. the nodes module creates the machines with the rendered user data. It reads the
//     infra outputs from the infra state.
package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"sort"
	"time"

	"github.com/suse/elemental/v3/pkg/log"

	"github.com/suse/elemental-deploy/internal/configdir"
	"github.com/suse/elemental-deploy/internal/spec"
)

// Infra is what the infrastructure provides to rendering.
type Infra struct {
	Endpoints configdir.Endpoints
	// Platform of the control-plane nodes, e.g. linux/arm64. It selects the variant of the
	// release manifest image; the rendered configuration does not depend on it.
	Platform string
	// ClusterConfigURL is where nodes fetch the shared cluster configuration when it does
	// not fit their user data (an URL Ignition reads, e.g. s3://...). Empty: not supported.
	ClusterConfigURL string
	// ServerFiles are written on every control-plane node through its own Ignition config,
	// in both image modes, for what the platform needs on the nodes behind its load
	// balancers (e.g. local routes for their addresses). Keyed by absolute path.
	ServerFiles map[string]NodeFile
}

// NodeFile is a file written on a node at first boot.
type NodeFile struct {
	Contents string
	// Mode defaults to 0644 when zero.
	Mode int
}

// Platform is what a provider adds to every rendered configuration, so that the cluster
// works with the infrastructure it creates.
type Platform struct {
	// ServerDefaults are RKE2 server settings used unless server.yaml sets them.
	ServerDefaults map[string]any
	// Files are added to the configuration directory unless it has the same path.
	Files map[string]string
	// PrivateNodes is true when nodes cannot be reached from outside the platform's network.
	PrivateNodes bool
	// FiltersSources is true when network.apiCIDRs and network.ingressCIDRs are enforced.
	FiltersSources bool
	// ImageDiskSizeGB is the disk size of a built image (install.yaml raw.diskSize unless
	// set there). Zero: the largest node disk, for platforms whose node disks keep the
	// image's size.
	ImageDiskSizeGB int
}

// GenericImage describes the generic image file a provider imports: what
// "elemental3 customize" builds for it (elemental3-deploy image build).
type GenericImage struct {
	// Format is the customize --type: raw or qcow2.
	Format string
	// Convert is the qemu-img format the image is converted to after customize (e.g. vmdk),
	// with ConvertOptions (qemu-img -o); empty: uploaded as built.
	Convert        string
	ConvertOptions string
	// Archive packs the (converted) image for upload: "tar.gz" is a gzipped tar holding it as
	// disk.raw, as Google Compute Engine imports images. Empty: uploaded as it is.
	Archive string
	// Extension of the file, e.g. raw.
	Extension string
	// DiskSizeGB is the default disk size (install.yaml raw.diskSize).
	DiskSizeGB int
}

// ImageUploader is implemented by providers that upload generic images (image upload) and
// delete what they uploaded (image delete). Uploaded images belong to no cluster: destroy
// never touches them.
type ImageUploader interface {
	UploadImage(ctx context.Context, r UploadRequest) (UploadedImage, error)
	DeleteImage(ctx context.Context, r UploadRequest, img UploadedImage) error
}

// ImageFinder is implemented by uploaders that can find an uploaded image by its name, for
// image delete when the upload is not recorded in the image's metadata (e.g. made from another
// copy of the image). found is false when there is no such image.
type ImageFinder interface {
	FindUploadedImage(ctx context.Context, r UploadRequest) (img UploadedImage, found bool, err error)
}

// UploadRequest is an image upload or deletion. The location fields depend on the provider.
type UploadRequest struct {
	// Path, Name, Arch, Release and Format (raw, vmdk, qcow2) describe the image (from its
	// metadata).
	Path, Name, Arch, Release, SHA256, Format string

	// aws: the region, an existing bucket to stage the upload in (default: a temporary one),
	// and the VM Import service role (default vmimport; CreateRole creates it if missing).
	// gcp: the project, and the region of the temporary bucket (Bucket: an existing one).
	// oci: the region, the compartment of the image, and Bucket (default: a temporary one).
	Region, Bucket, RoleName string
	CreateRole               bool
	Project, Compartment     string

	// Profile selects the credentials, as cloud.profile does (aws, oci: a profile; gcp: a
	// gcloud configuration directory). Empty: the environment's.
	Profile string

	// libvirt: the libvirt host and its storage pool. StateDir keeps the upload's state.
	LibvirtURI, Pool, StateDir string

	Logger log.Logger
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// UploadedImage is an uploaded image, recorded in the image's metadata.
type UploadedImage struct {
	Provider string `json:"provider"`
	// Location is where it was uploaded: a region (aws, oci), a project (gcp), a libvirt URI.
	Location string `json:"location"`
	// ID is what deploy.yaml's image.id takes: an AMI ID, an image name (gcp), an image
	// OCID, volume:<name>.
	ID string `json:"id"`
	// Snapshot backs an AMI.
	Snapshot string    `json:"snapshot,omitempty"`
	Created  time.Time `json:"created"`
}

// Build is the input of an image build with "elemental3 customize".
type Build struct {
	// Bundle is the prepared configuration directory as a gzipped tar.
	Bundle []byte
	// ElementalImage is the container image that runs customize.
	ElementalImage string
	// Platform of the image, e.g. linux/amd64.
	Platform string
	// Hash identifies the build inputs: a new hash builds a new image.
	Hash string
}

type Provider interface {
	Name() string
	// Validate checks the provider-specific parts of deploy.yaml.
	Validate(s *spec.Spec) error
	// IgnitionPlatformID is the ignition.platform.id of images for this provider.
	IgnitionPlatformID() string
	// ImageVars returns the variables of the image root module, or nil when there is no
	// image step (a prebuilt image the nodes module finds itself). build is nil for
	// prebuilt images. The module outputs image_id, passed on as the nodes' image ID.
	ImageVars(s *spec.Spec, image spec.Image, build *Build) (map[string]any, error)
	// Modules holds the infra/ and nodes/ root modules, and image/ if the provider has an
	// image step.
	Modules() fs.FS
	InfraVars(s *spec.Spec) map[string]any
	// Infra reads the infra module outputs.
	Infra(outputs map[string]json.RawMessage) (Infra, error)
	// PlaceholderInfra stands in for Infra before the infra module was applied, to check
	// the configuration and the user data size.
	PlaceholderInfra(s *spec.Spec) Infra
	// NoFileCompression renders file contents uncompressed, for providers that compress
	// the user data as a whole.
	NoFileCompression() bool
	// EncodeUserData turns a node's Ignition config into the user data value of the nodes
	// module, and fails when the platform's limit is exceeded. size is what counts
	// against the limit.
	EncodeUserData(ignition []byte) (encoded string, size int, err error)
	UserDataLimit() int
	// NodesVars are the nodes module's variables. clusterConfig is the shared configuration
	// to upload to Infra.ClusterConfigURL, nil when everything fits the user data.
	NodesVars(s *spec.Spec, image spec.Image, userData map[string]string, clusterConfig []byte) map[string]any
	Platform(s *spec.Spec) (Platform, error)
	// SpecTemplate is the deploy.yaml written by "init", a text/template with .Name and
	// .Region.
	SpecTemplate() string
	// Environment is what the commands run for this cluster (Terraform, CLIs) need in their
	// environment, e.g. the credentials profile.
	Environment(s *spec.Spec) []string
	// GenericImage is the image file this provider imports for prebuilt mode.
	GenericImage() GenericImage
}

// ImageBuildWaiter is implemented by providers whose image module builds the image on a build
// host. The image root is applied twice: first the build host (the module's ready_build
// variable is not the build's ID, and its image_id output is null), then, once WaitForBuild
// returned, with ready_build set to the build ID, which makes the image from the build's
// result. outputs are the image root's after the first apply; their build_id output is the
// build's ID. WaitForBuild shows the build's progress and fails when the build failed.
type ImageBuildWaiter interface {
	WaitForBuild(ctx context.Context, s *spec.Spec, outputs map[string]json.RawMessage, logger log.Logger) error
}

// ImageCleaner is implemented by providers whose image root holds what Terraform cannot delete
// by itself (e.g. objects a build host wrote to a bucket). BeforeImageDestroy runs before the
// image root is destroyed, with its outputs.
type ImageCleaner interface {
	BeforeImageDestroy(ctx context.Context, s *spec.Spec, outputs map[string]json.RawMessage, logger log.Logger) error
}

// NodesManager is implemented by providers whose nodes are existing machines that are
// provisioned and deprovisioned rather than created and deleted (metal3: BareMetalHosts an
// admin enrolled). They have no nodes root module.
type NodesManager interface {
	// ApplyNodes provisions the nodes not provisioned yet with image and their user data, and
	// waits until they are. Provisioned nodes are left as they are: Ignition only runs once.
	ApplyNodes(ctx context.Context, s *spec.Spec, image spec.Image, userData map[string]string, logger log.Logger) error
	// DestroyNodes deprovisions every node of the cluster and waits until they are.
	DestroyNodes(ctx context.Context, s *spec.Spec, logger log.Logger) error
	// NodesExist reports whether any node of the cluster is provisioned or being provisioned.
	NodesExist(ctx context.Context, s *spec.Spec) (bool, error)
	// CheckNodes checks that the nodes can be provisioned, changing nothing (plan).
	CheckNodes(ctx context.Context, s *spec.Spec) error
}

// ClusterConfigUploader is implemented by NodesManager providers whose Infra has a
// ClusterConfigURL: there is no nodes root module to upload the shared configuration, so the
// provider does it before the nodes are provisioned. Destroying the nodes removes it.
type ClusterConfigUploader interface {
	UploadClusterConfig(ctx context.Context, s *spec.Spec, config []byte, logger log.Logger) error
}

// HostFieldErrors are the errors for deploy.yaml fields that only providers of existing machines
// (metal3) use, for providers that create machines.
func HostFieldErrors(s *spec.Spec) []error {
	var errs []error
	if s.UsesHosts() {
		errs = append(errs, fmt.Errorf("controlPlane.hosts and pools[].hosts are only used by the metal3 provider: %s creates its machines (count, instanceType)", s.Cloud.Provider))
	}
	if s.Cloud.Metal3 != nil {
		errs = append(errs, errors.New("cloud.metal3 is only used by the metal3 provider"))
	}
	if s.Cloud.NICo != nil {
		errs = append(errs, errors.New("cloud.nico is only used by the nico provider"))
	}
	if s.Cloud.CAPI != nil {
		errs = append(errs, errors.New("cloud.capi is only used by the capi provider"))
	}
	if s.Network.APIVIP != "" || s.Network.IngressVIP != "" {
		errs = append(errs, fmt.Errorf("network.apiVIP and network.ingressVIP are only set for the metal3 provider: %s provides its own", s.Cloud.Provider))
	}
	if s.Image.Checksum != "" {
		errs = append(errs, errors.New("image.checksum is only used by the metal3 provider"))
	}
	return errs
}

// SessionKeeper is implemented by providers whose credentials can expire during a long run
// (e.g. an image build). KeepSession checks the credentials before the run and keeps them
// valid until stop is called.
type SessionKeeper interface {
	KeepSession(ctx context.Context, s *spec.Spec, logger log.Logger) (stop func(), err error)
}

var registry = map[string]Provider{}

func Register(p Provider) { registry[p.Name()] = p }

func Get(name string) (Provider, error) {
	p, ok := registry[name]
	if !ok {
		return nil, fmt.Errorf("unsupported cloud provider %q (supported: %v)", name, Names())
	}
	return p, nil
}

func Names() []string {
	names := make([]string, 0, len(registry))
	for n := range registry {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// PlatformForArch maps a cloud architecture name to an OCI platform.
func PlatformForArch(arch string) (string, error) {
	switch arch {
	case "x86_64", "amd64":
		return "linux/amd64", nil
	case "arm64", "aarch64":
		return "linux/arm64", nil
	}
	return "", fmt.Errorf("unsupported architecture %q", arch)
}

// ManifestInput is the input to a ManifestProvider.
type ManifestInput struct {
	Spec              *spec.Spec
	PreparedFiles     map[string]string
	KubernetesVersion string
	Image             spec.Image
	Endpoints         configdir.Endpoints
	Logger            log.Logger
}

// ManifestProvider is implemented by providers that synthesize and apply declarative Kubernetes
// / Cluster API manifests against a management cluster instead of running Terraform modules.
type ManifestProvider interface {
	// RenderManifests converts the prepared Elemental configuration directory into multi-document
	// YAML manifests ready for kubectl or server-side apply.
	RenderManifests(ctx context.Context, in ManifestInput) ([]byte, error)
	// CheckManagementCluster verifies CRDs and connectivity on the management cluster.
	CheckManagementCluster(ctx context.Context, s *spec.Spec, logger log.Logger) error
	// ApplyManifests server-side applies the rendered manifests to the management cluster.
	ApplyManifests(ctx context.Context, s *spec.Spec, manifests []byte, logger log.Logger) error
	// DestroyCluster deletes the cluster from the management cluster and waits until it is gone.
	DestroyCluster(ctx context.Context, s *spec.Spec, logger log.Logger) error
	// ClusterExists reports whether the cluster exists on the management cluster.
	ClusterExists(ctx context.Context, s *spec.Spec) (bool, error)
	// FetchKubeconfig retrieves the admin kubeconfig for the workload cluster from the management cluster.
	FetchKubeconfig(ctx context.Context, s *spec.Spec) ([]byte, error)
	// WaitMachines waits until every machine the spec asks for (control planes and pools) is
	// running with a node, and returns the nodes' names.
	WaitMachines(ctx context.Context, s *spec.Spec, logger log.Logger) ([]string, error)
}
