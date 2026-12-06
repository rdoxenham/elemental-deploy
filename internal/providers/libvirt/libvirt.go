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

// Package local deploys on a libvirt host reached over SSH (qemu+ssh://), for desktops and
// labs. There are no cloud load balancers: Elemental's managed VIP mode (MetalLB) holds the
// Kubernetes API address and a second MetalLB address the ingress, both on the libvirt
// network.
package libvirt

import (
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"text/template"

	"github.com/suse/elemental-deploy/internal/configdir"
	"github.com/suse/elemental-deploy/internal/providers"
	"github.com/suse/elemental-deploy/internal/spec"
)

// volumePrefix marks an image.id naming a volume already in the pool, e.g. a generic image
// shared by clusters: used as is, never uploaded or deleted.
const volumePrefix = "volume:"

// Ignition reads the configuration from QEMU's fw_cfg; there is no platform limit, this only
// catches mistakes.
const userDataLimit = 1 << 20

// Fixed hosts of the network: the API and ingress addresses, outside the DHCP range.
const (
	apiVIPHost     = 10
	ingressVIPHost = 11
	dhcpFirstHost  = 100
)

//go:embed modules
var modules embed.FS

//go:embed deploy.yaml.tmpl
var specTemplate string

//go:embed traefik.yaml.tmpl
var traefikTemplate string

func init() { providers.Register(provider{}) }

type provider struct{}

func (provider) Name() string { return "libvirt" }

func (provider) Modules() fs.FS {
	sub, err := fs.Sub(modules, "modules")
	if err != nil {
		panic(err)
	}
	return sub
}

func (provider) SpecTemplate() string { return specTemplate }

// GenericImage: node disks are copy-on-write copies of the image and keep its size.
func (provider) GenericImage() providers.GenericImage {
	return providers.GenericImage{Format: "qcow2", Extension: "qcow2", DiskSizeGB: 40}
}

func (provider) IgnitionPlatformID() string { return "qemu" }

// Environment: the libvirt host is reached with the SSH agent's keys; nothing to add.
func (provider) Environment(*spec.Spec) []string { return nil }

var instanceTypeRe = regexp.MustCompile(`^([1-9][0-9]*)x([1-9][0-9]*)$`)

// size parses an instance type <vcpus>x<memory GiB>.
func size(instanceType string) (vcpus, memoryMiB int, err error) {
	m := instanceTypeRe.FindStringSubmatch(instanceType)
	if m == nil {
		return 0, 0, fmt.Errorf("instance type %q must be <vcpus>x<memory GiB>, e.g. 4x8", instanceType)
	}
	vcpus, _ = strconv.Atoi(m[1])
	gib, _ := strconv.Atoi(m[2])
	return vcpus, gib * 1024, nil
}

func (provider) Validate(s *spec.Spec) error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if s.Cloud.Libvirt == nil || s.Cloud.Libvirt.URI == "" {
		add("cloud.libvirt.uri is required, e.g. qemu+ssh://root@host.example.com/system")
	} else if _, err := sshTarget(s.Cloud.Libvirt.URI); err != nil {
		add("cloud.libvirt.uri: %v", err)
	}
	if s.Cloud.Region != "" || len(s.Cloud.Zones) > 0 || s.Cloud.Profile != "" || s.Cloud.Project != "" || s.Cloud.Compartment != "" {
		add("cloud.region, cloud.zones, cloud.profile, cloud.project and cloud.compartment are not used by the libvirt provider")
	}
	errs = append(errs, providers.HostFieldErrors(s)...)
	if s.Network.Hostnames == spec.HostnamesLoadBalancer {
		add("network.hostnames: the libvirt provider has no load balancer DNS names: only sslip is supported")
	}
	if p, err := netip.ParsePrefix(s.Network.VPCCIDR); err == nil && (p.Bits() < 16 || p.Bits() > 24) {
		add("network.vpcCIDR must be between /16 and /24 for the libvirt provider, got %s", s.Network.VPCCIDR)
	}
	pools := append([]spec.Pool{s.ControlPlane}, s.Pools...)
	for _, p := range pools {
		if _, _, err := size(p.InstanceType); err != nil {
			add("%v", err)
		}
	}
	if !s.Image.Build() && (s.Image.ID == "" || s.Image.Owner != "" || s.Image.Name != "" || s.Image.ID == volumePrefix) {
		add("image.id must be volume:<name> (a volume in the pool), or the path (on this machine) or URL of a qcow2 image, " +
			"built with ignition.platform.id=qemu; or use image.mode: build")
	}
	return errors.Join(errs...)
}

// sshTarget is the SSH destination of a qemu+ssh:// URI.
type ssh struct {
	User, Host string
	Port       int
}

func sshTarget(uri string) (ssh, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return ssh{}, err
	}
	if u.Scheme != "qemu+ssh" || u.Hostname() == "" || u.Path != "/system" {
		return ssh{}, fmt.Errorf("%q must be qemu+ssh://[user@]host[:port]/system", uri)
	}
	t := ssh{User: u.User.Username(), Host: u.Hostname(), Port: 22}
	if t.User == "" {
		t.User = "root"
	}
	if p := u.Port(); p != "" {
		t.Port, _ = strconv.Atoi(p)
	}
	return t, nil
}

func addresses(s *spec.Spec) (api, ingress, dhcpStart string) {
	p := netip.MustParsePrefix(s.Network.VPCCIDR).Masked()
	host := func(n int) string {
		a := p.Addr().As4()
		v := uint32(a[0])<<24 | uint32(a[1])<<16 | uint32(a[2])<<8 | uint32(a[3])
		v += uint32(n)
		return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}).String()
	}
	return host(apiVIPHost), host(ingressVIPHost), host(dhcpFirstHost)
}

func (provider) InfraVars(s *spec.Spec) map[string]any {
	api, ingress, dhcpStart := addresses(s)
	return map[string]any{
		"cluster_name": s.Cluster.Name,
		"libvirt_uri":  s.Cloud.Libvirt.URI,
		"network_cidr": s.Network.VPCCIDR,
		"api_vip":      api,
		"ingress_vip":  ingress,
		"dhcp_start":   dhcpStart,
	}
}

func endpoints(api, ingress string) configdir.Endpoints {
	// sslip.io names resolve to the address they contain, so the hostnames work without DNS.
	return configdir.Endpoints{
		APIVIP:        api,
		APIHost:       api + ".sslip.io",
		PublicAPIHost: api + ".sslip.io",
		IngressHost:   ingress + ".sslip.io",
		APIVIPMode:    "managed",
		// sslip.io resolves any name that contains the address, e.g. rancher-<address>.sslip.io.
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

// PlaceholderInfra is exact: the addresses only depend on deploy.yaml.
func (provider) PlaceholderInfra(s *spec.Spec) providers.Infra {
	api, ingress, _ := addresses(s)
	return providers.Infra{Endpoints: endpoints(api, ingress), Platform: "linux/amd64"}
}

func (provider) NoFileCompression() bool { return false }

func (provider) UserDataLimit() int { return userDataLimit }

func (provider) EncodeUserData(ignition []byte) (string, int, error) {
	if len(ignition) > userDataLimit {
		return "", len(ignition), fmt.Errorf("the configuration is %d bytes, more than %d", len(ignition), userDataLimit)
	}
	return string(ignition), len(ignition), nil
}

// ImageVars: the image step uploads a prebuilt image to the storage pool, or builds one on
// the libvirt host with "elemental3 customize". A volume already in the pool needs no step.
func (provider) ImageVars(s *spec.Spec, image spec.Image, build *providers.Build) (map[string]any, error) {
	if build == nil && strings.HasPrefix(image.ID, volumePrefix) {
		return nil, nil
	}
	target, err := sshTarget(s.Cloud.Libvirt.URI)
	if err != nil {
		return nil, err
	}
	vars := map[string]any{
		"cluster_name": s.Cluster.Name,
		"libvirt_uri":  s.Cloud.Libvirt.URI,
		"pool":         s.Cloud.Libvirt.Pool,
		"image_source": nil,
		"build":        nil,
	}
	if build == nil {
		vars["image_source"] = image.ID
		return vars, nil
	}
	vars["build"] = map[string]any{
		"bundle_base64":   base64.StdEncoding.EncodeToString(build.Bundle),
		"elemental_image": build.ElementalImage,
		"platform":        build.Platform,
		"hash":            build.Hash,
		"ssh_user":        target.User,
		"ssh_host":        target.Host,
		"ssh_port":        target.Port,
	}
	return vars, nil
}

type node struct {
	spec.Node
	VCPUs     int `json:"vcpus"`
	MemoryMiB int `json:"memory_mib"`
}

// NodesVars: Ignition reads the configuration through fw_cfg, with no size limit to work
// around: clusterConfig is always nil.
func (provider) NodesVars(s *spec.Spec, image spec.Image, userData map[string]string, _ []byte) map[string]any {
	var nodes []node
	for _, n := range s.Nodes() {
		vcpus, memory, _ := size(n.InstanceType) // validated
		nodes = append(nodes, node{Node: n, VCPUs: vcpus, MemoryMiB: memory})
	}
	l := s.Cloud.Libvirt
	return map[string]any{
		"libvirt_uri":    l.URI,
		"pool":           l.Pool,
		"ignition_pool":  l.IgnitionPool,
		"firmware":       l.Firmware,
		"nvram_template": l.NVRAMTemplate,
		"base_volume":    strings.TrimPrefix(image.ID, volumePrefix),
		"nodes":          nodes,
		"user_data":      userData,
	}
}

// Platform: Traefik's Service gets the ingress address from MetalLB, which Elemental
// installs for the managed API address.
func (provider) Platform(s *spec.Spec) (providers.Platform, error) {
	_, ingress, _ := addresses(s)
	var b strings.Builder
	if err := template.Must(template.New("traefik").Parse(traefikTemplate)).Execute(&b, map[string]string{
		"IngressVIP": ingress,
	}); err != nil {
		return providers.Platform{}, err
	}
	return providers.Platform{
		ServerDefaults: map[string]any{"ingress-controller": "traefik"},
		Files:          map[string]string{TraefikManifest: b.String()},
	}, nil
}

// TraefikManifest is where the ingress configuration is added to the configuration directory.
const TraefikManifest = "kubernetes/manifests/elemental-deploy-traefik.yaml"
