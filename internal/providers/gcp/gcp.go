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

// Package gcp deploys on Google Compute Engine: a VPC with private nodes behind two
// passthrough Network Load Balancers, an internal one (the cluster's apiVIP) and an
// external one for ingress and kubectl, as in the AI Factory GCP module.
package gcp

import (
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"text/template"

	"github.com/suse/elemental-deploy/internal/configdir"
	"github.com/suse/elemental-deploy/internal/providers"
	"github.com/suse/elemental-deploy/internal/spec"
)

// A metadata value holds 256 KiB. Ignition on GCE reads the user-data value and does not
// unzip it: it is the compressed config wrapper (see providers.CompressedConfig).
const userDataLimit = 256 * 1024

// imageDiskSizeGB is the size of a built image. Elemental grows the root filesystem to the
// node's disk at first boot.
const imageDiskSizeGB = 10

//go:embed modules
var modules embed.FS

func init() { providers.Register(provider{}) }

type provider struct{}

func (provider) Name() string { return "gcp" }

func (provider) Modules() fs.FS {
	sub, err := fs.Sub(modules, "modules")
	if err != nil {
		panic(err)
	}
	return sub
}

var (
	projectRe    = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
	labelKeyRe   = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)
	labelValueRe = regexp.MustCompile(`^[a-z0-9_-]{0,63}$`)
	machineRe    = regexp.MustCompile(`^[a-z][a-z0-9]*-[a-z0-9-]+$`)
)

// armFamilies are the machine families with Arm CPUs.
var armFamilies = map[string]bool{"t2a": true, "c4a": true, "n4a": true, "a4x": true}

// Arch is the architecture of a machine type: arm64 or x86_64.
func Arch(machineType string) string {
	if armFamilies[strings.SplitN(machineType, "-", 2)[0]] {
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
		add("network.hostnames: %s load balancers have no DNS name of their own: only sslip is supported", "gcp")
	}
	if !projectRe.MatchString(s.Cloud.Project) {
		add("cloud.project must be a Google Cloud project ID (6-30 lowercase letters, digits or '-'), got %q", s.Cloud.Project)
	}
	if s.Cloud.Profile != "" {
		if dir, err := ConfigDir(s.Cloud.Profile); err != nil {
			add("cloud.profile: %v", err)
		} else if _, err := os.Stat(filepath.Join(dir, adcFile)); err != nil {
			add("cloud.profile %q: no Application Default Credentials in %s: log in with\n"+
				"  CLOUDSDK_CONFIG=%s gcloud auth login\n"+
				"  CLOUDSDK_CONFIG=%s gcloud auth application-default login", s.Cloud.Profile, dir, dir, dir)
		}
	}
	if s.Cloud.Libvirt != nil || s.Cloud.Compartment != "" {
		add("cloud.libvirt (libvirt) and cloud.compartment (oci) are not used on gcp")
	}
	for _, z := range s.Cloud.Zones {
		if !strings.HasPrefix(z, s.Cloud.Region+"-") {
			add("cloud.zones: %q is not a zone of %s (e.g. %s-a)", z, s.Cloud.Region, s.Cloud.Region)
		}
	}
	if p, err := netip.ParsePrefix(s.Network.VPCCIDR); err == nil && (p.Bits() < 16 || p.Bits() > 28) {
		add("network.vpcCIDR must be between /16 and /28 on gcp (it is the cluster's subnet), got %s", s.Network.VPCCIDR)
	}
	for k, v := range s.Tags {
		if !labelKeyRe.MatchString(k) || !labelValueRe.MatchString(v) || strings.HasPrefix(k, "elemental-") {
			add("tags: %q: %q is not a GCP label (lowercase letters, digits, '_' and '-'; keys start with a letter and not with elemental-)", k, v)
		}
	}
	arch := Arch(s.ControlPlane.InstanceType)
	for i, p := range append([]spec.Pool{s.ControlPlane}, s.Pools...) {
		if !machineRe.MatchString(p.InstanceType) {
			add("instance type %q is not a machine type such as n2-standard-4", p.InstanceType)
		}
		if i > 0 && Arch(p.InstanceType) != arch {
			add("pools[%d]: %s is %s, the control plane %s: on gcp every node boots the same image", i-1, p.InstanceType, Arch(p.InstanceType), arch)
		}
	}
	if img := s.Image; !img.Build() {
		if strings.ContainsAny(img.Name, "*?") {
			add("image.name is an image family on gcp (with owner: its project), not a pattern")
		}
	}
	return errors.Join(errs...)
}

func (provider) IgnitionPlatformID() string { return "gcp" }

// adcFile holds the Application Default Credentials in a gcloud configuration directory.
const adcFile = "application_default_credentials.json"

// ConfigDir is the gcloud configuration directory of a profile: a path (absolute, or starting
// with ~/ or ./), or a name: ~/.config/gcloud-<name>. Each directory has its own gcloud
// accounts and Application Default Credentials, e.g. a personal account next to a work one.
func ConfigDir(profile string) (string, error) {
	switch {
	case strings.HasPrefix(profile, "~/"):
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, profile[2:]), nil
	case strings.ContainsRune(profile, '/'):
		return filepath.Abs(profile)
	case !profileNameRe.MatchString(profile):
		return "", fmt.Errorf("%q must be a name (letters, digits, '-', '_', '.') or a directory path", profile)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "gcloud-"+profile), nil
}

var profileNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// Environment: with cloud.profile, Terraform uses the Application Default Credentials of that
// gcloud configuration directory (elemental3-deploy's own calls are given them directly).
// Without it, the environment's credentials.
func (provider) Environment(s *spec.Spec) []string {
	if s.Cloud.Profile == "" {
		return nil
	}
	dir, err := ConfigDir(s.Cloud.Profile)
	if err != nil { // validated
		return nil
	}
	return []string{"GOOGLE_APPLICATION_CREDENTIALS=" + filepath.Join(dir, adcFile)}
}

// ImageVars: a built image is made by the image module (build host, disk, snapshot, image).
// Prebuilt images are named directly: no image step.
func (provider) ImageVars(s *spec.Spec, _ spec.Image, build *providers.Build) (map[string]any, error) {
	if build == nil {
		return nil, nil
	}
	if build.Platform != "linux/amd64" {
		return nil, fmt.Errorf("image.mode build on gcp builds x86_64 images only (the control plane is %s): "+
			"use a prebuilt arm64 image", build.Platform)
	}
	return map[string]any{
		"cluster_name": s.Cluster.Name,
		"project":      s.Cloud.Project,
		"region":       s.Cloud.Region,
		"disk_size_gb": imageDiskSizeGB,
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
		"cluster_name":       s.Cluster.Name,
		"project":            s.Cloud.Project,
		"region":             s.Cloud.Region,
		"zones":              nonNil(s.Cloud.Zones),
		"zone_count":         s.ZoneCount(),
		"vpc_cidr":           s.Network.VPCCIDR,
		"api_cidrs":          nonNil(s.Network.APICIDRs),
		"ingress_cidrs":      nonNil(s.Network.IngressCIDRs),
		"control_plane_arch": Arch(s.ControlPlane.InstanceType),
		"labels":             nonNilMap(s.Tags),
	}
}

func (provider) Infra(outputs map[string]json.RawMessage) (providers.Infra, error) {
	var vip, public, arch string
	for name, dst := range map[string]*string{"api_vip": &vip, "public_address": &public, "control_plane_arch": &arch} {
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
	return infra(vip, public, platform), nil
}

// infra: the external load balancer's address has sslip.io names, so the API and every
// service behind the ingress have a hostname without DNS.
func infra(vip, public, platform string) providers.Infra {
	host := public + ".sslip.io"
	return providers.Infra{
		Endpoints: configdir.Endpoints{
			APIVIP:          vip,
			APIHost:         host,
			PublicAPIHost:   host,
			IngressHost:     host,
			WildcardIngress: true,
		},
		Platform:    platform,
		ServerFiles: localRoutes(public, vip),
	}
}

// PlaceholderInfra: the internal address is fixed (host 10 of the subnet), the external one
// is allocated by Google: a placeholder of the same length at most.
func (provider) PlaceholderInfra(s *spec.Spec) providers.Infra {
	platform, _ := providers.PlatformForArch(Arch(s.ControlPlane.InstanceType))
	return infra(apiVIP(s), "203.0.113.100", platform)
}

// apiVIP is host 10 of the subnet: the internal load balancer's reserved address (the infra
// module computes the same).
func apiVIP(s *spec.Spec) string {
	p := netip.MustParsePrefix(s.Network.VPCCIDR).Masked()
	a := p.Addr().As4()
	a[3] += 10
	return netip.AddrFrom4(a).String()
}

func (provider) NoFileCompression() bool { return true }

func (provider) UserDataLimit() int { return userDataLimit }

func (provider) EncodeUserData(ignition []byte) (string, int, error) {
	userData, err := providers.CompressedConfig(ignition)
	if err != nil {
		return "", 0, err
	}
	if len(userData) > userDataLimit {
		return "", len(userData), fmt.Errorf("user data is %d bytes, a GCE metadata value holds %d", len(userData), userDataLimit)
	}
	return string(userData), len(userData), nil
}

// NodesVars: the configuration always fits a metadata value; clusterConfig is always nil.
func (provider) NodesVars(s *spec.Spec, image spec.Image, userData map[string]string, _ []byte) map[string]any {
	return map[string]any{
		"project":   s.Cloud.Project,
		"region":    s.Cloud.Region,
		"image":     imageRef(image),
		"nodes":     s.Nodes(),
		"user_data": userData,
	}
}

// imageRef is what an instance boots: image.id, or the family image.name of the project
// image.owner. A bare image name is made a valid one as image upload does (dots and
// underscores are not allowed), so the image file's name works too.
func imageRef(i spec.Image) string {
	if i.ID != "" {
		if !strings.Contains(i.ID, "/") {
			return ImageName(i.ID)
		}
		return i.ID
	}
	return fmt.Sprintf("projects/%s/global/images/family/%s", i.Owner, i.Name)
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

// GenericImage: customize builds a raw image, which Compute Engine imports from a gzipped
// tar holding it as disk.raw (in Cloud Storage). Its size must be a whole number of GiB.
func (provider) GenericImage() providers.GenericImage {
	return providers.GenericImage{Format: "raw", Archive: "tar.gz", Extension: "tar.gz", DiskSizeGB: imageDiskSizeGB}
}

//go:embed traefik.yaml.tmpl
var traefikTemplate string

// TraefikManifest is where the ingress configuration is added to the configuration directory.
const TraefikManifest = "kubernetes/manifests/elemental-deploy-traefik.yaml"

// Platform runs Traefik where the external load balancer sends ingress traffic: on the
// control planes, with its /ping entrypoint on 8080 for the health check. Passthrough load
// balancers keep the client address: no PROXY protocol.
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

//go:embed local-routes.sh
var localRoutesScript string

// LocalRoutesScript and LocalRoutesDropIn are where the local routes are set up on
// control-plane nodes.
const (
	LocalRoutesScript = "/var/lib/elemental/elemental-deploy-local-routes.sh"
	LocalRoutesDropIn = "/etc/systemd/system/rke2-server.service.d/50-elemental-deploy-local-routes.conf"
)

// localRoutes are the files that route the load balancer addresses locally on control-plane
// nodes. A passthrough load balancer delivers packets with its own address as destination,
// and Compute Engine leaves it to the guest (its guest agent, which Elemental does not run)
// to accept them. The external address is routed before RKE2 starts. The internal one, the
// apiVIP, only once rke2-server is up (ExecStartPost of its notify service): a joining
// control plane must reach the existing servers through it, not itself.
func localRoutes(external, internal string) map[string]providers.NodeFile {
	dropIn := fmt.Sprintf(`# Added by elemental3-deploy: local routes for the load balancer addresses (see %[1]s).
[Service]
ExecStartPre=-/usr/bin/bash %[1]s %[2]s
ExecStartPost=-/usr/bin/bash %[1]s %[3]s
`, LocalRoutesScript, external, internal)
	return map[string]providers.NodeFile{
		LocalRoutesScript: {Contents: localRoutesScript, Mode: 0o755},
		LocalRoutesDropIn: {Contents: dropIn, Mode: 0o644},
	}
}

var imageNameUnsafe = regexp.MustCompile(`[^a-z0-9-]+`)

// ImageName is a Compute Engine image name for name: lowercase letters, digits and '-',
// starting with a letter, at most 63 characters.
func ImageName(name string) string {
	n := strings.Trim(imageNameUnsafe.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if n == "" || n[0] < 'a' || n[0] > 'z' {
		n = "elemental-" + n
	}
	if len(n) > 63 {
		n = strings.TrimRight(n[:63], "-")
	}
	return n
}
