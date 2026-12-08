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

// Package metal3 deploys on bare-metal servers through Metal3, as in SUSE Edge: the servers
// are BareMetalHosts an admin enrolled (BMC, inspection) in a management cluster running
// Metal3. elemental3-deploy provisions them: Ironic writes the Elemental image to disk and a
// config drive with each node's Ignition config, which Ignition reads at first boot
// (ignition.platform.id=openstack). The Kubernetes API and ingress addresses are held by
// Elemental's MetalLB, on the nodes' network.
package metal3

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"strings"
	"text/template"

	"github.com/suse/elemental-deploy/internal/configdir"
	"github.com/suse/elemental-deploy/internal/providers"
	"github.com/suse/elemental-deploy/internal/spec"
)

// userDataLimit: the user data is a Secret, limited to 1 MiB by Kubernetes; the margin is for
// the rest of the object.
const userDataLimit = 768 * 1024

// imageDiskSizeGB is the size of a generic image. Elemental grows the root filesystem to the
// disk at first boot.
const imageDiskSizeGB = 10

//go:embed modules
var modules embed.FS

func init() { providers.Register(provider{}) }

type provider struct{}

func (provider) Name() string { return "metal3" }

func (provider) Modules() fs.FS {
	sub, err := fs.Sub(modules, "modules")
	if err != nil {
		panic(err)
	}
	return sub
}

var hexRe = regexp.MustCompile(`^[0-9a-fA-F]+$`)

func (provider) Validate(s *spec.Spec) error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if s.Cloud.Region != "" || len(s.Cloud.Zones) > 0 || s.Cloud.Profile != "" || s.Cloud.Project != "" ||
		s.Cloud.Compartment != "" || s.Cloud.Libvirt != nil || s.Cloud.CAPI != nil || s.Cloud.NICo != nil {
		add("cloud.region, zones, profile, project, compartment, libvirt, nico and capi are not used by the metal3 provider")
	}
	for i, p := range append([]spec.Pool{s.ControlPlane}, s.Pools...) {
		field := "controlPlane"
		if i > 0 {
			field = fmt.Sprintf("pools[%d]", i-1)
		}
		if len(p.Hosts) == 0 && p.HostSelector == nil {
			add("%s needs hosts (hosts: [{bmh: <enrolled host>}] or [{bmc: <address>, bootMACAddress: <mac>}]) "+
				"or a hostSelector with a count: the metal3 provider creates no machines", field)
		}
		if p.InstanceType != "" {
			add("%s.instanceType is not used on bare metal", field)
		}
		for j, h := range p.Hosts {
			if h.Machine != "" {
				add("%s.hosts[%d].machine is a NICo machine (nico provider): use bmh or bmc", field, j)
			}
			if h.BMC != "" && !strings.Contains(h.BMC, "://") {
				add("%s.hosts[%d].bmc must be a BMC address such as redfish-virtualmedia://10.0.0.101/redfish/v1/Systems/1, got %q", field, j, h.BMC)
			}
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
		add("image.mode build is not supported by the metal3 provider yet: build a generic image with " +
			"image build --provider metal3, serve it over HTTP, and set image.mode: prebuilt, image.id: <URL>, image.checksum")
	case img.Owner != "" || img.Name != "":
		add("image.owner and image.name are not used on bare metal: set image.id to the image's URL")
	default:
		if u, err := url.Parse(img.ID); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			add("image.id must be the http(s) URL of an Elemental image built for bare metal (image build --provider metal3), got %q", img.ID)
		}
		if img.Checksum == "" {
			add("image.checksum is required: the image's SHA-256 (sha256sum), or the URL of a checksum file")
		} else if !strings.HasPrefix(img.Checksum, "http://") && !strings.HasPrefix(img.Checksum, "https://") && checksumType(img.Checksum) == "" {
			add("image.checksum must be a SHA-256 (64 hex digits), SHA-512 or MD5, or the URL of a checksum file")
		}
	}
	return errors.Join(errs...)
}

// checksumType is the Metal3 checksumType of a checksum: by its length, "" when unknown (or a URL).
func checksumType(sum string) string {
	if !hexRe.MatchString(sum) {
		return ""
	}
	return map[int]string{32: "md5", 64: "sha256", 128: "sha512"}[len(sum)]
}

// imageFormat is the Metal3 image format of a URL, from its extension; "" lets Ironic detect it.
func imageFormat(u string) string {
	if parsed, err := url.Parse(u); err == nil {
		u = parsed.Path
	}
	switch strings.ToLower(path.Ext(u)) {
	case ".qcow2":
		return "qcow2"
	case ".raw", ".img":
		return "raw"
	}
	return ""
}

func (provider) IgnitionPlatformID() string { return "openstack" }

// Environment: nothing; elemental3-deploy reads the kubeconfig of the management cluster itself.
func (provider) Environment(*spec.Spec) []string { return nil }

// ImageVars: prebuilt images only, fetched by Ironic from their URL: no image step.
func (provider) ImageVars(*spec.Spec, spec.Image, *providers.Build) (map[string]any, error) {
	return nil, nil
}

func (provider) InfraVars(s *spec.Spec) map[string]any {
	return map[string]any{"api_vip": s.Network.APIVIP, "ingress_vip": s.Network.IngressVIP}
}

// endpoints, as on libvirt: Elemental's MetalLB holds the API address (managed mode), the
// ingress address goes to Traefik; sslip.io names, so nothing needs DNS.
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

func (provider) Infra(outputs map[string]json.RawMessage) (providers.Infra, error) {
	var api, ingress string
	for name, dst := range map[string]*string{"api_vip": &api, "ingress_vip": &ingress} {
		raw, ok := outputs[name]
		if !ok {
			return providers.Infra{}, fmt.Errorf("infra output %s is missing", name)
		}
		if err := json.Unmarshal(raw, dst); err != nil {
			return providers.Infra{}, fmt.Errorf("infra output %s: %w", name, err)
		}
	}
	return providers.Infra{Endpoints: endpoints(api, ingress), Platform: "linux/amd64"}, nil
}

// PlaceholderInfra is exact: the addresses come from deploy.yaml.
func (provider) PlaceholderInfra(s *spec.Spec) providers.Infra {
	return providers.Infra{Endpoints: endpoints(s.Network.APIVIP, s.Network.IngressVIP), Platform: "linux/amd64"}
}

func (provider) NoFileCompression() bool { return false }

func (provider) UserDataLimit() int { return userDataLimit }

func (provider) EncodeUserData(ignition []byte) (string, int, error) {
	if len(ignition) > userDataLimit {
		return "", len(ignition), fmt.Errorf("the configuration is %d bytes, more than the %d a user data Secret holds", len(ignition), userDataLimit)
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

// GenericImage: a qcow2, which Ironic converts as it writes it to disk.
func (provider) GenericImage() providers.GenericImage {
	return providers.GenericImage{Format: "qcow2", Extension: "qcow2", DiskSizeGB: imageDiskSizeGB}
}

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
