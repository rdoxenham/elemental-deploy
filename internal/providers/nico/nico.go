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

// Package nico deploys on bare-metal servers managed by NVIDIA Infra Controller (NICo). The
// servers are machines NICo discovered (BMC, Scout); elemental3-deploy provisions them as NICo
// instances through its REST API, as metal3 does BareMetalHosts: one instance per node, of an
// operating system (image.id) that installs Elemental, with the node's Ignition config as user
// data. The Kubernetes API and ingress addresses are held by Elemental's MetalLB, on the nodes'
// network.
//
// NICo boots instances with iPXE. Its image-based operating systems expect Ubuntu-style cloud
// images (grub, ext4 root, cloud-init), so Elemental is installed by its own installer instead:
// a NICo templated iPXE operating system (the kernel-initrd template) boots the netboot kernel
// and initrd of an Elemental installer ISO (image build --provider nico), which fetches the ISO
// and installs to disk. The installed system's Ignition (platform metal) fetches its
// configuration from a URL: NICo's NoCloud data source, which serves the instance's user data to
// the address it was assigned, or the DPU's metadata service.
package nico

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"net/url"
	"strings"
	"text/template"

	"github.com/suse/elemental-deploy/internal/configdir"
	"github.com/suse/elemental-deploy/internal/providers"
	"github.com/suse/elemental-deploy/internal/spec"
)

// TenantUserDataPath is where nico-pxe serves an instance's user data, below its service
// URL (the ${tenant-cloudinit-url} iPXE variable is <service URL>/api/v0/cloud-init/tenant/).
// It answers by the caller's source address, so one URL serves every instance of a site.
const TenantUserDataPath = "/api/v0/cloud-init/tenant/user-data"

// FMDSUserDataURL is the user data on the metadata service of the DPU in front of a host
// (port 7777 for the DPU agent's embedded service; standalone FMDS listens on 80). Hosts
// without a DPU have none.
const FMDSUserDataURL = "http://169.254.169.254:7777/latest/user-data"

// userDataLimit is NICo's limit on an instance's user data (MaxUserDataBytes of its REST API).
const userDataLimit = 32 * 1024

// clusterConfigFile is the name of the shared configuration below cloud.nico.clusterConfigURL
// and the cluster's name.
const clusterConfigFile = "cluster.ign"

//go:embed modules
var modules embed.FS

func init() { providers.Register(provider{}) }

type provider struct{}

// Image is the nico provider, for image builds.
var Image providers.Provider = provider{}

func (provider) Name() string { return "nico" }

func (provider) Modules() fs.FS {
	sub, err := fs.Sub(modules, "modules")
	if err != nil {
		panic(err)
	}
	return sub
}

// IgnitionPlatformID is metal: Ignition has no NICo platform, and reads its configuration
// from ignition.config.url on metal.
func (provider) IgnitionPlatformID() string { return "metal" }

// GenericImage is an Elemental installer ISO, with netboot artifacts when built with a netboot
// URL.
func (provider) GenericImage() providers.GenericImage {
	return providers.GenericImage{Format: "iso", Extension: "iso", DiskSizeGB: 10}
}

func httpURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

func (provider) Validate(s *spec.Spec) error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if s.Cloud.Region != "" || len(s.Cloud.Zones) > 0 || s.Cloud.Profile != "" || s.Cloud.Project != "" ||
		s.Cloud.Compartment != "" || s.Cloud.Libvirt != nil || s.Cloud.Metal3 != nil || s.Cloud.CAPI != nil {
		add("cloud.region, zones, profile, project, compartment, libvirt, metal3 and capi are not used by the nico provider")
	}
	n := s.Cloud.NICo
	if n == nil {
		add("cloud.nico is required: the NICo site's endpoint, org and vpc")
		n = &spec.NICo{}
	} else {
		if !httpURL(n.Endpoint) {
			add("cloud.nico.endpoint must be the http(s) URL of NICo's REST API, got %q", n.Endpoint)
		}
		if n.Org == "" {
			add("cloud.nico.org is required: the tenant's organization")
		}
		if n.VPC == "" {
			add("cloud.nico.vpc is required: the ID of the instances' VPC")
		}
		if n.VPCPrefix != "" && n.Subnet != "" {
			add("cloud.nico: set vpcPrefix or subnet, not both")
		}
		if n.ClusterConfigURL != "" && !httpURL(n.ClusterConfigURL) {
			add("cloud.nico.clusterConfigURL must be an http(s) URL, got %q", n.ClusterConfigURL)
		}
		switch n.Arch {
		case "", "amd64", "x86_64", "arm64", "aarch64":
		default:
			add("cloud.nico.arch must be amd64 or arm64, got %q", n.Arch)
		}
	}

	for i, p := range append([]spec.Pool{s.ControlPlane}, s.Pools...) {
		field := "controlPlane"
		if i > 0 {
			field = fmt.Sprintf("pools[%d]", i-1)
		}
		if p.RootDeviceHints != nil {
			add("%s.rootDeviceHints is not used by NICo: the install disk is in the image (image build --install-device)", field)
		}
		if len(p.Hosts) > 0 {
			if p.InstanceType != "" {
				add("%s: listed machines are provisioned as they are: instanceType is not used with hosts", field)
			}
			for j, h := range p.Hosts {
				if h.Machine == "" {
					add("%s.hosts[%d] must be a NICo machine (machine: <machine ID>); bmh and bmc are metal3's", field, j)
				}
			}
			continue
		}
		if p.InstanceType == "" {
			add("%s.instanceType is required: the NICo instance type ID its machines are allocated from "+
				"(or list machines with hosts: [{machine: <id>}])", field)
		}
	}

	vips := map[string]string{"network.apiVIP": s.Network.APIVIP, "network.ingressVIP": s.Network.IngressVIP}
	for field, v := range vips {
		if a, err := netip.ParseAddr(v); err != nil || !a.Is4() {
			add("%s must be an IPv4 address of the nodes' network, outside its DHCP range, got %q", field, v)
		}
	}
	if s.Network.APIVIP != "" && s.Network.APIVIP == s.Network.IngressVIP {
		add("network.apiVIP and network.ingressVIP must be different addresses")
	}
	if s.Network.Hostnames == spec.HostnamesLoadBalancer {
		add("network.hostnames: bare metal has no load balancer DNS names: only sslip is supported")
	}
	if len(s.Network.APICIDRs) > 0 || len(s.Network.IngressCIDRs) > 0 {
		add("network.apiCIDRs and network.ingressCIDRs are not enforced on bare metal: remove them")
	}

	img := s.Image
	switch {
	case img.Build():
		add("image.mode build is not supported by the nico provider: build an installer once with " +
			"image build --provider nico, register it as a NICo operating system, and set image.mode: prebuilt, image.id: <its ID>")
	case img.Owner != "" || img.Name != "" || img.Checksum != "":
		add("image.owner, image.name and image.checksum are not used by NICo: set image.id to the operating system's ID")
	case img.ID == "":
		add("image.id is required: the ID of the NICo operating system that installs Elemental")
	case httpURL(img.ID):
		add("image.id is the ID of a NICo operating system, not a URL: register the installer as one (kernel-initrd template)")
	}
	return errors.Join(errs...)
}

// Environment: nothing; the API credentials are read by elemental3-deploy itself.
func (provider) Environment(*spec.Spec) []string { return nil }

// ImageVars: the operating system exists in NICo: no image step.
func (provider) ImageVars(*spec.Spec, spec.Image, *providers.Build) (map[string]any, error) {
	return nil, nil
}

// clusterConfigURL is where the nodes fetch the shared configuration, "" when it is in their
// user data.
func clusterConfigURL(s *spec.Spec) string {
	if s.Cloud.NICo == nil || s.Cloud.NICo.ClusterConfigURL == "" {
		return ""
	}
	return strings.TrimSuffix(s.Cloud.NICo.ClusterConfigURL, "/") + "/" + url.PathEscape(s.Cluster.Name) + "/" + clusterConfigFile
}

func (provider) InfraVars(s *spec.Spec) map[string]any {
	return map[string]any{
		"api_vip":            s.Network.APIVIP,
		"ingress_vip":        s.Network.IngressVIP,
		"cluster_config_url": clusterConfigURL(s),
	}
}

// endpoints, as on metal3: Elemental's MetalLB holds the API address (managed mode), the ingress
// address goes to Traefik; sslip.io names, so nothing needs DNS.
func endpoints(api, ingress string) configdir.Endpoints {
	return configdir.Endpoints{
		APIVIP:          api,
		APIHost:         api + ".sslip.io",
		PublicAPIHost:   api + ".sslip.io",
		IngressHost:     ingress + ".sslip.io",
		APIVIPMode:      "managed",
		WildcardIngress: true,
	}
}

// platform is the OCI platform of the nodes.
func platform(s *spec.Spec) string {
	if s.Cloud.NICo != nil {
		if p, err := providers.PlatformForArch(s.Cloud.NICo.Arch); err == nil {
			return p
		}
	}
	return "linux/amd64"
}

// Infra reads the infra outputs. The platform is not among them: Infra has no deploy.yaml, and
// the rendered configuration does not depend on it, so it is the default; PlaceholderInfra,
// which checks the configuration first, has the real one.
func (provider) Infra(outputs map[string]json.RawMessage) (providers.Infra, error) {
	var api, ingress, config string
	for name, dst := range map[string]*string{"api_vip": &api, "ingress_vip": &ingress, "cluster_config_url": &config} {
		raw, ok := outputs[name]
		if !ok {
			if name == "cluster_config_url" {
				continue
			}
			return providers.Infra{}, fmt.Errorf("infra output %s is missing", name)
		}
		if err := json.Unmarshal(raw, dst); err != nil {
			return providers.Infra{}, fmt.Errorf("infra output %s: %w", name, err)
		}
	}
	return providers.Infra{Endpoints: endpoints(api, ingress), Platform: "linux/amd64", ClusterConfigURL: config}, nil
}

// PlaceholderInfra is exact: the addresses come from deploy.yaml.
func (provider) PlaceholderInfra(s *spec.Spec) providers.Infra {
	return providers.Infra{
		Endpoints:        endpoints(s.Network.APIVIP, s.Network.IngressVIP),
		Platform:         platform(s),
		ClusterConfigURL: clusterConfigURL(s),
	}
}

func (provider) NoFileCompression() bool { return false }

func (provider) UserDataLimit() int { return userDataLimit }

func (provider) EncodeUserData(ignition []byte) (string, int, error) {
	if len(ignition) > userDataLimit {
		return "", len(ignition), fmt.Errorf("the configuration is %d bytes, more than the %d of NICo's user data "+
			"(set cloud.nico.clusterConfigURL for the nodes to fetch the shared configuration)", len(ignition), userDataLimit)
	}
	return string(ignition), len(ignition), nil
}

// NodesVars: no nodes root module (see ApplyNodes).
func (provider) NodesVars(*spec.Spec, spec.Image, map[string]string, []byte) map[string]any {
	return nil
}

//go:embed deploy.yaml.tmpl
var specTemplate string

func (provider) SpecTemplate() string { return specTemplate }

//go:embed traefik.yaml.tmpl
var traefikTemplate string

// TraefikManifest is where the ingress configuration is added to the configuration directory.
const TraefikManifest = "kubernetes/manifests/elemental-deploy-traefik.yaml"

// Platform: Traefik's Service gets the ingress address from MetalLB, which Elemental installs
// for the managed API address.
func (provider) Platform(s *spec.Spec) (providers.Platform, error) {
	var b strings.Builder
	if err := template.Must(template.New("traefik").Parse(traefikTemplate)).Execute(&b, map[string]string{
		"IngressVIP": s.Network.IngressVIP,
	}); err != nil {
		return providers.Platform{}, err
	}
	return providers.Platform{
		ServerDefaults: map[string]any{"ingress-controller": "traefik"},
		Files:          map[string]string{TraefikManifest: b.String()},
	}, nil
}
