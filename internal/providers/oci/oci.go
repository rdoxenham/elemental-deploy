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

// Package oci deploys on Oracle Cloud Infrastructure: a VCN with private nodes behind a
// public Network Load Balancer on a reserved address, which is also the cluster's apiVIP
// (nodes reach it through the NAT gateway), as in the AI Factory OCI module.
package oci

import (
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"text/template"

	"github.com/suse/elemental-deploy/internal/configdir"
	"github.com/suse/elemental-deploy/internal/providers"
	"github.com/suse/elemental-deploy/internal/spec"
)

// Instance metadata is limited to 32000 bytes; user_data is base64 in it. The margin is for
// the key. Ignition on OCI does not unzip user data: it is the compressed config wrapper
// (see providers.CompressedConfig).
const userDataLimit = 32000 - 1000

// imageDiskSizeGB is the size of a built image. Elemental grows the root filesystem to the
// node's boot volume at first boot.
const imageDiskSizeGB = 10

// minBootVolumeGB is the smallest boot volume OCI creates.
const minBootVolumeGB = 50

//go:embed modules
var modules embed.FS

func init() { providers.Register(provider{}) }

type provider struct{}

func (provider) Name() string { return "oci" }

func (provider) Modules() fs.FS {
	sub, err := fs.Sub(modules, "modules")
	if err != nil {
		panic(err)
	}
	return sub
}

var (
	compartmentRe = regexp.MustCompile(`^ocid1\.(compartment|tenancy)\.`)
	zoneRe        = regexp.MustCompile(`^ad-[1-3]$`)
	shapeRe       = regexp.MustCompile(`^([A-Za-z0-9.]+?)(?::([1-9][0-9]*)x([1-9][0-9]*))?$`)
	armShapeRe    = regexp.MustCompile(`^(VM|BM)\.Standard\.A[0-9]+\.`)
)

// Shape is an instance type: <shape>, or <shape>:<ocpus>x<memory GB> for flex shapes.
type Shape struct {
	Name     string `json:"name"`
	OCPUs    int    `json:"ocpus"`
	MemoryGB int    `json:"memory_gb"`
}

func ParseShape(instanceType string) (Shape, error) {
	m := shapeRe.FindStringSubmatch(instanceType)
	if m == nil {
		return Shape{}, fmt.Errorf("instance type %q must be <shape> or <shape>:<ocpus>x<memory GB>, e.g. VM.Standard.E5.Flex:4x32", instanceType)
	}
	s := Shape{Name: m[1]}
	flex := strings.HasSuffix(strings.ToLower(s.Name), ".flex")
	switch {
	case flex && m[2] == "":
		return Shape{}, fmt.Errorf("instance type %q: a flex shape needs a size, e.g. %s:4x32", instanceType, s.Name)
	case !flex && m[2] != "":
		return Shape{}, fmt.Errorf("instance type %q: only flex shapes take a size", instanceType)
	}
	s.OCPUs, _ = strconv.Atoi(m[2])
	s.MemoryGB, _ = strconv.Atoi(m[3])
	return s, nil
}

// Arch is the architecture of a shape: arm64 for Ampere shapes (VM.Standard.A1.Flex...).
func Arch(instanceType string) string {
	if armShapeRe.MatchString(instanceType) {
		return "arm64"
	}
	return "x86_64"
}

func (provider) Validate(s *spec.Spec) error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if s.Cloud.Region == "" {
		add("cloud.region is required")
	}
	errs = append(errs, providers.HostFieldErrors(s)...)
	if s.Network.Hostnames == spec.HostnamesLoadBalancer {
		add("network.hostnames: %s load balancers have no DNS name of their own: only sslip is supported", "oci")
	}
	if !compartmentRe.MatchString(s.Cloud.Compartment) {
		add("cloud.compartment must be a compartment OCID (ocid1.compartment...), got %q", s.Cloud.Compartment)
	}
	if s.Cloud.Libvirt != nil || s.Cloud.Project != "" {
		add("cloud.libvirt (libvirt) and cloud.project (gcp) are not used on oci")
	}
	for _, z := range s.Cloud.Zones {
		if !zoneRe.MatchString(z) {
			add("cloud.zones: %q must be an availability domain as ad-1, ad-2 or ad-3", z)
		}
	}
	if p, err := netip.ParsePrefix(s.Network.VPCCIDR); err == nil && (p.Bits() < 16 || p.Bits() > 24) {
		add("network.vpcCIDR must be between /16 and /24 on oci, got %s", s.Network.VPCCIDR)
	}
	arch := Arch(s.ControlPlane.InstanceType)
	for i, p := range append([]spec.Pool{s.ControlPlane}, s.Pools...) {
		if _, err := ParseShape(p.InstanceType); err != nil {
			add("%v", err)
		}
		if p.DiskSizeGB < minBootVolumeGB {
			add("diskSizeGB must be at least %d on oci (the smallest boot volume), got %d", minBootVolumeGB, p.DiskSizeGB)
		}
		if i > 0 && Arch(p.InstanceType) != arch {
			add("pools[%d]: %s is %s, the control plane %s: on oci every node boots the same image", i-1, p.InstanceType, Arch(p.InstanceType), arch)
		}
	}
	if img := s.Image; !img.Build() {
		if img.Owner != "" || img.Name != "" {
			add("image.owner and image.name are not used on oci: set image.id to an image OCID")
		}
		if img.ID != "" && !strings.HasPrefix(img.ID, "ocid1.image.") {
			add("image.id must be an image OCID (ocid1.image...), got %q", img.ID)
		}
	}
	return errors.Join(errs...)
}

func (provider) IgnitionPlatformID() string { return "oraclecloud" }

// Environment: nothing. Terraform gets the profile and its authentication method as variables,
// elemental3-deploy's own calls read the profile directly.
func (provider) Environment(*spec.Spec) []string { return nil }

func commonVars(s *spec.Spec) map[string]any {
	profile := s.Cloud.Profile
	if profile == "" {
		profile = DefaultProfile
	}
	return map[string]any{
		"compartment_id": s.Cloud.Compartment,
		"region":         s.Cloud.Region,
		"profile":        profile,
		"auth":           AuthMethod(s.Cloud.Profile),
	}
}

// ImageVars: a built image is made by the image module (build host, Object Storage, custom
// image import). Prebuilt images are image OCIDs: no image step.
func (provider) ImageVars(s *spec.Spec, _ spec.Image, build *providers.Build) (map[string]any, error) {
	if build == nil {
		return nil, nil
	}
	vars := commonVars(s)
	vars["cluster_name"] = s.Cluster.Name
	vars["build"] = map[string]any{
		"bundle_base64":   base64.StdEncoding.EncodeToString(build.Bundle),
		"elemental_image": build.ElementalImage,
		"platform":        build.Platform,
		"hash":            build.Hash,
	}
	return vars, nil
}

func (provider) InfraVars(s *spec.Spec) map[string]any {
	vars := commonVars(s)
	vars["cluster_name"] = s.Cluster.Name
	vars["zones"] = nonNil(s.Cloud.Zones)
	vars["zone_count"] = s.ZoneCount()
	vars["vpc_cidr"] = s.Network.VPCCIDR
	vars["api_cidrs"] = nonNil(s.Network.APICIDRs)
	vars["ingress_cidrs"] = nonNil(s.Network.IngressCIDRs)
	vars["control_plane_arch"] = Arch(s.ControlPlane.InstanceType)
	vars["tags"] = nonNilMap(s.Tags)
	return vars
}

func (provider) Infra(outputs map[string]json.RawMessage) (providers.Infra, error) {
	var vip, arch string
	for name, dst := range map[string]*string{"api_vip": &vip, "control_plane_arch": &arch} {
		raw, ok := outputs[name]
		if !ok {
			return providers.Infra{}, fmt.Errorf("infra output %s is missing", name)
		}
		if err := json.Unmarshal(raw, dst); err != nil {
			return providers.Infra{}, fmt.Errorf("infra output %s: %w", name, err)
		}
	}
	platform, err := providers.PlatformForArch(arch)
	if err != nil {
		return providers.Infra{}, err
	}
	return infra(vip, platform), nil
}

// infra: the load balancer's reserved public address is the apiVIP, the API and the ingress;
// its sslip.io names give every service behind the ingress a hostname without DNS.
func infra(vip, platform string) providers.Infra {
	host := vip + ".sslip.io"
	return providers.Infra{
		Endpoints: configdir.Endpoints{
			APIVIP:          vip,
			APIHost:         host,
			PublicAPIHost:   host,
			IngressHost:     host,
			WildcardIngress: true,
		},
		Platform: platform,
	}
}

// PlaceholderInfra: the address is allocated by OCI; a placeholder of the same length at most.
func (provider) PlaceholderInfra(s *spec.Spec) providers.Infra {
	platform, _ := providers.PlatformForArch(Arch(s.ControlPlane.InstanceType))
	return infra("203.0.113.100", platform)
}

func (provider) NoFileCompression() bool { return true }

func (provider) UserDataLimit() int { return userDataLimit }

func (provider) EncodeUserData(ignition []byte) (string, int, error) {
	userData, err := providers.CompressedConfig(ignition)
	if err != nil {
		return "", 0, err
	}
	encoded := base64.StdEncoding.EncodeToString(userData)
	if len(encoded) > userDataLimit {
		return "", len(encoded), fmt.Errorf("user data is %d bytes in base64, OCI instance metadata holds %d", len(encoded), userDataLimit)
	}
	return encoded, len(encoded), nil
}

type node struct {
	spec.Node
	Shape Shape `json:"shape"`
}

// NodesVars: clusterConfig is always nil (no shared configuration download on oci yet).
func (provider) NodesVars(s *spec.Spec, image spec.Image, userData map[string]string, _ []byte) map[string]any {
	var nodes []node
	for _, n := range s.Nodes() {
		shape, _ := ParseShape(n.InstanceType) // validated
		nodes = append(nodes, node{Node: n, Shape: shape})
	}
	vars := commonVars(s)
	vars["image_id"] = image.ID
	vars["nodes"] = nodes
	vars["user_data"] = userData
	return vars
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

// GenericImage: customize builds a qcow2, which OCI imports as a custom image from Object
// Storage.
func (provider) GenericImage() providers.GenericImage {
	return providers.GenericImage{Format: "qcow2", Extension: "qcow2", DiskSizeGB: imageDiskSizeGB}
}

//go:embed traefik.yaml.tmpl
var traefikTemplate string

// TraefikManifest is where the ingress configuration is added to the configuration directory.
const TraefikManifest = "kubernetes/manifests/elemental-deploy-traefik.yaml"

// Platform runs Traefik where the load balancer sends ingress traffic: on the control planes,
// with its /ping entrypoint on 8080 for the health check.
func (provider) Platform(*spec.Spec) (providers.Platform, error) {
	var b strings.Builder
	if err := template.Must(template.New("traefik").Parse(traefikTemplate)).Execute(&b, nil); err != nil {
		return providers.Platform{}, err
	}
	return providers.Platform{
		ServerDefaults:  map[string]any{"ingress-controller": "traefik"},
		Files:           map[string]string{TraefikManifest: b.String()},
		PrivateNodes:    true,
		FiltersSources:  true,
		ImageDiskSizeGB: imageDiskSizeGB,
	}, nil
}
