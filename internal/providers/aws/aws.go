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

// Package aws deploys on Amazon EC2: a VPC with private nodes behind an internal Network
// Load Balancer (the cluster's apiVIP) and a public one for ingress and kubectl.
package aws

import (
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"strings"
	"text/template"

	"github.com/suse/elemental-deploy/internal/configdir"
	"github.com/suse/elemental-deploy/internal/providers"
	"github.com/suse/elemental-deploy/internal/spec"
)

// EC2 limits user data to 16 KiB before base64 encoding. Ignition on EC2 does not unzip user
// data, but config sources may be gzipped: the user data is a small config whose
// ignition.config.replace source is the real config, gzipped, as a data URL. Compressing
// the whole config is much smaller than compressing each file.
const userDataLimit = 16 * 1024

//go:embed modules
var modules embed.FS

func init() { providers.Register(provider{}) }

type provider struct{}

func (provider) Name() string { return "aws" }

func (provider) Modules() fs.FS {
	sub, err := fs.Sub(modules, "modules")
	if err != nil {
		panic(err)
	}
	return sub
}

func (provider) Validate(s *spec.Spec) error {
	var errs []error
	if s.Cloud.Region == "" {
		errs = append(errs, errors.New("cloud.region is required"))
	}
	if s.Cloud.Libvirt != nil {
		errs = append(errs, errors.New("cloud.libvirt is only used by the libvirt provider"))
	}
	if s.Cloud.Project != "" || s.Cloud.Compartment != "" {
		errs = append(errs, errors.New("cloud.project (gcp) and cloud.compartment (oci) are not used on aws"))
	}
	errs = append(errs, providers.HostFieldErrors(s)...)
	if p, err := netip.ParsePrefix(s.Network.VPCCIDR); err == nil && p.Bits() > 20 {
		errs = append(errs, fmt.Errorf("network.vpcCIDR must be /20 or larger on aws, got %s", s.Network.VPCCIDR))
	}
	return errors.Join(errs...)
}

func (provider) IgnitionPlatformID() string { return "aws" }

// Environment selects cloud.profile for Terraform and the AWS CLI. Credentials given as
// environment variables (e.g. in CI) still take precedence over a profile, as AWS defines.
func (provider) Environment(s *spec.Spec) []string {
	if s.Cloud.Profile == "" {
		return nil
	}
	return []string{"AWS_PROFILE=" + s.Cloud.Profile}
}

// ImageVars: a built image is made by the image module (build host, S3, snapshot import,
// AMI). Prebuilt AMIs are looked up by the nodes module: no image step.
func (provider) ImageVars(s *spec.Spec, _ spec.Image, build *providers.Build) (map[string]any, error) {
	if build == nil {
		return nil, nil
	}
	return map[string]any{
		"cluster_name": s.Cluster.Name,
		"region":       s.Cloud.Region,
		"build": map[string]any{
			"bundle_base64":   base64.StdEncoding.EncodeToString(build.Bundle),
			"elemental_image": build.ElementalImage,
			"platform":        build.Platform,
			"hash":            build.Hash,
		},
	}, nil
}

func (provider) InfraVars(s *spec.Spec) map[string]any {
	return map[string]any{
		"cluster_name":                s.Cluster.Name,
		"region":                      s.Cloud.Region,
		"zones":                       nonNil(s.Cloud.Zones),
		"zone_count":                  s.ZoneCount(),
		"vpc_cidr":                    s.Network.VPCCIDR,
		"api_cidrs":                   nonNil(s.Network.APICIDRs),
		"ingress_cidrs":               nonNil(s.Network.IngressCIDRs),
		"public_eips":                 s.Network.Hostnames == spec.HostnamesSSLIP,
		"control_plane_instance_type": s.ControlPlane.InstanceType,
		"tags":                        nonNilMap(s.Tags),
	}
}

func (provider) Infra(outputs map[string]json.RawMessage) (providers.Infra, error) {
	var v struct {
		APIVIP, APIHost, PublicHost, ControlPlaneArch, ConfigBucket string
	}
	for name, dst := range map[string]*string{
		"api_vip":            &v.APIVIP,
		"api_host":           &v.APIHost,
		"public_host":        &v.PublicHost,
		"control_plane_arch": &v.ControlPlaneArch,
	} {
		raw, ok := outputs[name]
		if !ok {
			return providers.Infra{}, fmt.Errorf("infra output %s is missing", name)
		}
		if err := json.Unmarshal(raw, dst); err != nil {
			return providers.Infra{}, fmt.Errorf("infra output %s: %w", name, err)
		}
	}
	// Optional outputs: infrastructure created before them has none until the next apply
	// (no config bucket fallback, no sslip.io names until then).
	var publicAddress string
	for name, dst := range map[string]*string{"config_bucket": &v.ConfigBucket, "public_address": &publicAddress} {
		if raw, ok := outputs[name]; ok {
			if err := json.Unmarshal(raw, dst); err != nil {
				return providers.Infra{}, fmt.Errorf("infra output %s: %w", name, err)
			}
		}
	}
	platform, err := providers.PlatformForArch(v.ControlPlaneArch)
	if err != nil {
		return providers.Infra{}, err
	}
	return providers.Infra{
		Endpoints:        endpoints(v.APIVIP, v.APIHost, v.PublicHost, publicAddress),
		Platform:         platform,
		ClusterConfigURL: clusterConfigURL(v.ConfigBucket),
	}, nil
}

// endpoints: the Kubernetes API is reached at the public load balancer's DNS name, which
// resolves to its address in every zone. The ingress too, unless the load balancer has
// Elastic IPs (network.hostnames: sslip): then services are named after the first one,
// <service>-<address>.sslip.io (cross-zone load balancing reaches every control plane from it).
func endpoints(apiVIP, apiHost, publicHost, publicAddress string) configdir.Endpoints {
	ep := configdir.Endpoints{APIVIP: apiVIP, APIHost: apiHost, PublicAPIHost: publicHost, IngressHost: publicHost}
	if publicAddress != "" {
		ep.IngressHost = publicAddress + ".sslip.io"
		ep.WildcardIngress = true
	}
	return ep
}

// clusterConfigURL is the object the nodes module uploads, in the infra module's bucket;
// empty without a bucket.
func clusterConfigURL(bucket string) string {
	if bucket == "" {
		return ""
	}
	return "s3://" + bucket + "/cluster.ign"
}

// PlaceholderInfra uses values of the same length as the real ones, so that the size
// check before the first apply is close.
func (provider) PlaceholderInfra(s *spec.Spec) providers.Infra {
	publicAddress := ""
	if s.Network.Hostnames == spec.HostnamesSSLIP {
		publicAddress = "203.0.113.100"
	}
	return providers.Infra{
		Endpoints: endpoints("10.0.128.10",
			fmt.Sprintf("%s-api-0123456789abcdef.elb.%s.amazonaws.com", s.Cluster.Name, s.Cloud.Region),
			fmt.Sprintf("%s-public-0123456789abcdef.elb.%s.amazonaws.com", s.Cluster.Name, s.Cloud.Region),
			publicAddress),
		ClusterConfigURL: clusterConfigURL(fmt.Sprintf("%s-config-012345678901-%s", s.Cluster.Name, s.Cloud.Region)),
	}
}

func (provider) NoFileCompression() bool { return true }

func (provider) UserDataLimit() int { return userDataLimit }

func (provider) EncodeUserData(ignition []byte) (string, int, error) {
	userData, err := providers.CompressedConfig(ignition)
	if err != nil {
		return "", 0, err
	}
	size := len(userData)
	if size > userDataLimit {
		return "", size, fmt.Errorf("user data is %d bytes, EC2 allows %d", size, userDataLimit)
	}
	// The nodes module passes it as user_data_base64.
	return base64.StdEncoding.EncodeToString(userData), size, nil
}

func (provider) NodesVars(s *spec.Spec, image spec.Image, userData map[string]string, clusterConfig []byte) map[string]any {
	var config any // null: everything is in the user data
	if clusterConfig != nil {
		config = string(clusterConfig)
	}
	return map[string]any{
		"cluster_config": config,
		"region":         s.Cloud.Region,
		"image": map[string]any{
			"id":    nullable(image.ID),
			"owner": nullable(image.Owner),
			"name":  nullable(image.Name),
		},
		"nodes":     s.Nodes(),
		"user_data": userData,
		"tags":      nonNilMap(s.Tags),
	}
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func nonNilMap(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

//go:embed deploy.yaml.tmpl
var specTemplate string

func (provider) SpecTemplate() string { return specTemplate }

// GenericImage: customize builds a raw image, converted to a streamOptimized VMDK, which
// carries only the used blocks, compressed: a fraction of the raw image to upload, and VM Import
// reads it. Small, as Elemental grows the root filesystem to the node's volume.
func (provider) GenericImage() providers.GenericImage {
	return providers.GenericImage{
		Format: "raw", Convert: "vmdk", ConvertOptions: "subformat=streamOptimized",
		Extension: "vmdk", DiskSizeGB: 8,
	}
}

//go:embed traefik.yaml.tmpl
var traefikTemplate string

// TraefikManifest is where the ingress configuration is added to the configuration directory.
const TraefikManifest = "kubernetes/manifests/elemental-deploy-traefik.yaml"

// Platform runs Traefik where the public load balancer sends ingress traffic. The
// target groups in the infra module (PROXY protocol, health check on 8080) match it.
func (provider) Platform(s *spec.Spec) (providers.Platform, error) {
	var b strings.Builder
	if err := template.Must(template.New("traefik").Parse(traefikTemplate)).Execute(&b, map[string]string{
		"VPCCIDR": s.Network.VPCCIDR,
	}); err != nil {
		return providers.Platform{}, err
	}
	return providers.Platform{
		ServerDefaults: map[string]any{"ingress-controller": "traefik"},
		Files:          map[string]string{TraefikManifest: b.String()},
		PrivateNodes:   true,
		FiltersSources: true,
		// Uploaded and imported as a raw file: small. Elemental grows the root filesystem
		// to the node's volume (diskSizeGB) at first boot, as in the AI Factory modules.
		ImageDiskSizeGB: 8,
	}, nil
}
