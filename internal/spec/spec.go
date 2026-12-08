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

// Package spec defines deploy.yaml: where and how big a cluster is. What runs on it
// comes from the Elemental configuration directory deploy.yaml sits in.
package spec

import (
	"bytes"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"regexp"

	"go.yaml.in/yaml/v3"
)

// FileName is the deployment specification inside an Elemental configuration directory.
const FileName = "deploy.yaml"

const (
	defaultVPCCIDR    = "10.0.0.0/16"
	defaultDiskSizeGB = 100
	maxZones          = 3

	NodeTypeServer = "server"
	NodeTypeAgent  = "agent"
)

var (
	// Load balancer names are "<cluster>-admin-6443" and capped at 32 characters by AWS.
	clusterNameRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,19}$`)
	poolNameRe    = regexp.MustCompile(`^[a-z][a-z0-9]{0,9}$`)
)

type Spec struct {
	Cluster      Cluster           `yaml:"cluster"`
	Cloud        Cloud             `yaml:"cloud"`
	Network      Network           `yaml:"network,omitempty"`
	ControlPlane Pool              `yaml:"controlPlane"`
	Pools        []Pool            `yaml:"pools,omitempty"`
	Image        Image             `yaml:"image,omitempty"`
	Tags         map[string]string `yaml:"tags,omitempty"`
}

type Cluster struct {
	Name string `yaml:"name"`
}

type Cloud struct {
	Provider string `yaml:"provider"`
	// Region of a cloud provider (aws, gcp, oci).
	Region string `yaml:"region,omitempty"`
	// Zones defaults to the first zones of the region, up to three and no more than
	// there are control-plane nodes.
	Zones []string `yaml:"zones,omitempty"`
	// Libvirt is the host of the libvirt provider.
	Libvirt *Libvirt `yaml:"libvirt,omitempty"`
	// Profile names the provider's credentials profile (aws: a profile of ~/.aws/config,
	// which may assume a role; oci: a profile of ~/.oci/config). Default: whatever the
	// environment selects.
	Profile string `yaml:"profile,omitempty"`
	// Project is the Google Cloud project ID (gcp).
	Project string `yaml:"project,omitempty"`
	// Compartment is the OCID of the compartment that holds the cluster (oci).
	Compartment string `yaml:"compartment,omitempty"`
	// Metal3 is the management cluster of the metal3 provider.
	Metal3 *Metal3 `yaml:"metal3,omitempty"`
	// NICo is the NVIDIA Infra Controller site of the nico provider.
	NICo *NICo `yaml:"nico,omitempty"`
	// CAPI configures Rancher 2.16 / Cluster API + CAPRKE2 deployments.
	CAPI *CAPI `yaml:"capi,omitempty"`
}

// CAPI configures the management cluster and Cluster API providers.
type CAPI struct {
	// Kubeconfig of the Rancher 2.16 / CAPI management cluster. Default: $KUBECONFIG, ~/.kube/config.
	Kubeconfig string `yaml:"kubeconfig,omitempty"`
	// Context of the kubeconfig. Default: its current context.
	Context string `yaml:"context,omitempty"`
	// Namespace on the management cluster where CAPI objects live. Default: fleet-default.
	Namespace string `yaml:"namespace,omitempty"`
	// RancherAutoImport labels the CAPI Cluster with cluster-api.cattle.io/rancher-auto-import=true.
	// Default: true.
	RancherAutoImport *bool `yaml:"rancherAutoImport,omitempty"`
	// RKE2Version overrides the RKE2 version derived from release.yaml (e.g. v1.37.2+rke2r1).
	RKE2Version string `yaml:"rke2Version,omitempty"`
	// PodCIDR and ServiceCIDR for Cluster.spec.clusterNetwork.
	PodCIDR     string `yaml:"podCIDR,omitempty"`
	ServiceCIDR string `yaml:"serviceCIDR,omitempty"`
	// ControlPlaneAPIVersion and BootstrapAPIVersion default to v1beta2.
	ControlPlaneAPIVersion string `yaml:"controlPlaneAPIVersion,omitempty"`
	BootstrapAPIVersion    string `yaml:"bootstrapAPIVersion,omitempty"`
	// Infrastructure selects and configures the CAPI infrastructure provider (metal3, aws).
	Infrastructure CAPIInfrastructure `yaml:"infrastructure"`
}

type CAPIInfrastructure struct {
	// Name is the CAPI infrastructure provider: "metal3" or "aws".
	Name string `yaml:"name"`
	// APIVersion overrides the provider's default (metal3: v1beta1, aws: v1beta2).
	APIVersion string      `yaml:"apiVersion,omitempty"`
	Metal3     *CAPIMetal3 `yaml:"metal3,omitempty"`
	AWS        *CAPIAWS    `yaml:"aws,omitempty"`
}

type CAPIMetal3 struct {
	// AutomatedCleaningMode for Metal3MachineTemplate: "metadata" (default) or "disabled".
	AutomatedCleaningMode string `yaml:"automatedCleaningMode,omitempty"`
}

type CAPIAWS struct {
	// IdentityName is the AWSClusterControllerIdentity name. Default: "default".
	IdentityName string `yaml:"identityName,omitempty"`
	// IdentityKind defaults to "AWSClusterControllerIdentity".
	IdentityKind string `yaml:"identityKind,omitempty"`
	// SSHKeyName is an optional EC2 key pair name in the target region.
	SSHKeyName string `yaml:"sshKeyName,omitempty"`
	// ControlPlaneIAMInstanceProfile defaults to "control-plane.cluster-api-provider-aws.sigs.k8s.io".
	ControlPlaneIAMInstanceProfile string `yaml:"controlPlaneIAMInstanceProfile,omitempty"`
	// NodeIAMInstanceProfile defaults to "nodes.cluster-api-provider-aws.sigs.k8s.io".
	NodeIAMInstanceProfile string `yaml:"nodeIAMInstanceProfile,omitempty"`
	// IgnitionStorageType is "UnencryptedUserData" (default without S3Bucket) or "ClusterObjectStore".
	IgnitionStorageType string `yaml:"ignitionStorageType,omitempty"`
	// S3Bucket configures AWSCluster.spec.s3Bucket for Ignition > 16 KiB (ClusterObjectStore).
	S3Bucket string `yaml:"s3Bucket,omitempty"`
}

// Metal3 is where the BareMetalHosts are: a Kubernetes cluster running Metal3.
type Metal3 struct {
	// Kubeconfig of the management cluster. Default: $KUBECONFIG, ~/.kube/config.
	Kubeconfig string `yaml:"kubeconfig,omitempty"`
	// Context of the kubeconfig. Default: its current context.
	Context string `yaml:"context,omitempty"`
	// Namespace of the BareMetalHosts. Default: default.
	Namespace string `yaml:"namespace,omitempty"`
	// BMCCredentials is a file with the BMC credentials of the hosts to enrol (Host.BMC), kept
	// outside the configuration directory. Default: ~/.config/elemental-deploy/bmc.yaml.
	BMCCredentials string `yaml:"bmcCredentials,omitempty"`
}

// NICo is an NVIDIA Infra Controller (NICo) site, reached through its REST API as a tenant. Its
// machines are bare-metal servers NICo discovered; elemental3-deploy provisions them as
// instances of an operating system (image.id) with each node's Ignition config as user data.
type NICo struct {
	// Endpoint is the REST API's base URL, e.g. https://nico.example.com.
	Endpoint string `yaml:"endpoint"`
	// Org is the organization of the tenant.
	Org string `yaml:"org"`
	// VPC is the ID of the VPC the instances are in.
	VPC string `yaml:"vpc"`
	// VPCPrefix or Subnet is the ID of the network of the instances' interface. Neither: the
	// VPC's automatic network (Flat VPCs, autoNetwork).
	VPCPrefix string `yaml:"vpcPrefix,omitempty"`
	Subnet    string `yaml:"subnet,omitempty"`
	// Arch of the machines: amd64 (default) or arm64 (e.g. GB200's Grace).
	Arch string `yaml:"arch,omitempty"`
	// SSHKeyGroups are IDs of SSH key groups for the instances' serial console.
	SSHKeyGroups []string `yaml:"sshKeyGroups,omitempty"`
	// ClusterConfigURL is an http(s) directory the cluster configuration is uploaded to (PUT) and
	// the nodes fetch it from, when it does not fit NICo's user data (32 KiB). It is stored as
	// <url>/<cluster>/cluster.ign.
	ClusterConfigURL string `yaml:"clusterConfigURL,omitempty"`
	// Credentials is a file with the API credentials, kept outside the configuration directory:
	// token, or tokenURL, clientID, clientSecret (and scope) for OAuth client credentials.
	// Default: ~/.config/elemental-deploy/nico.yaml; $NICO_TOKEN takes precedence.
	Credentials string `yaml:"credentials,omitempty"`
	// CAFile verifies the API's TLS certificate; InsecureSkipTLSVerify does not verify it.
	CAFile                string `yaml:"caFile,omitempty"`
	InsecureSkipTLSVerify bool   `yaml:"insecureSkipTLSVerify,omitempty"`
}

// Libvirt is a libvirt host, reached over SSH.
type Libvirt struct {
	// URI of the libvirt daemon, e.g. qemu+ssh://root@host.example.com/system.
	URI string `yaml:"uri"`
	// Pool is the storage pool for images and disks. Default: default.
	Pool string `yaml:"pool,omitempty"`
	// IgnitionPool holds the nodes' Ignition files. Default: Pool. If SELinux denies QEMU
	// the files (it reads them through fw_cfg, and libvirt does not relabel them as it does
	// disks), use a pool whose directory is labelled virt_content_t.
	IgnitionPool string `yaml:"ignitionPool,omitempty"`
	// Firmware and NVRAMTemplate are the UEFI code and variables files on the host.
	// Default: the openSUSE/SLES OVMF paths.
	Firmware      string `yaml:"firmware,omitempty"`
	NVRAMTemplate string `yaml:"nvramTemplate,omitempty"`
}

type Network struct {
	VPCCIDR string `yaml:"vpcCIDR,omitempty"`
	// APICIDRs may reach the Kubernetes API through the public load balancer. Empty: nobody.
	APICIDRs []string `yaml:"apiCIDRs,omitempty"`
	// IngressCIDRs may reach ports 80 and 443 through the public load balancer. Empty: nobody.
	IngressCIDRs []string `yaml:"ingressCIDRs,omitempty"`
	// Hostnames selects how the services behind the ingress are named (HostnamesLoadBalancer or
	// HostnamesSSLIP). Default: the provider's.
	Hostnames string `yaml:"hostnames,omitempty"`
	// APIVIP and IngressVIP are addresses of the nodes' network, outside its DHCP range, for the
	// Kubernetes API and the ingress (metal3: held by Elemental's MetalLB).
	APIVIP     string `yaml:"apiVIP,omitempty"`
	IngressVIP string `yaml:"ingressVIP,omitempty"`
}

// Ingress hostname schemes (network.hostnames).
const (
	// HostnamesLoadBalancer uses the public load balancer's own DNS name (aws): every service
	// behind the ingress shares it.
	HostnamesLoadBalancer = "loadBalancer"
	// HostnamesSSLIP uses <address>.sslip.io names of a static public address: every service
	// gets its own name, <service>-<address>.sslip.io.
	HostnamesSSLIP = "sslip"
)

type Pool struct {
	// Name of an agent pool, part of its node hostnames. Not used for the control plane.
	Name         string `yaml:"name,omitempty"`
	Count        int    `yaml:"count,omitempty"`
	InstanceType string `yaml:"instanceType,omitempty"`
	DiskSizeGB   int    `yaml:"diskSizeGB,omitempty"`
	// Hosts are existing machines, one node each (metal3: BareMetalHosts, or servers to enrol
	// as such). Count is their number.
	Hosts []Host `yaml:"hosts,omitempty"`
	// HostSelector picks Count existing machines by their labels instead (metal3: available
	// BareMetalHosts).
	HostSelector *HostSelector `yaml:"hostSelector,omitempty"`
	// RootDeviceHints select the disk of the pool's hosts (Metal3 rootDeviceHints, e.g.
	// deviceName: /dev/nvme0n1). Default: the host's own.
	RootDeviceHints map[string]any `yaml:"rootDeviceHints,omitempty"`
}

// Host is a machine of a pool: an enrolled one (BMH), or one to enrol (BMC, BootMACAddress) on
// metal3; a NICo machine (Machine) on nico.
type Host struct {
	// Machine is the ID of a NICo machine (nico), provisioned by targeted instance creation.
	Machine string `yaml:"machine,omitempty"`
	// BMH is the name of its BareMetalHost. For a host to enrol, the name to give it (default:
	// the node's hostname).
	BMH string `yaml:"bmh,omitempty"`
	// BMC is the address of its BMC, e.g. redfish-virtualmedia://10.0.0.101/redfish/v1/Systems/1:
	// the host is enrolled (and removed by destroy).
	BMC string `yaml:"bmc,omitempty"`
	// BootMACAddress is the MAC address of the NIC it boots from (with BMC).
	BootMACAddress string `yaml:"bootMACAddress,omitempty"`
	// VerifyBMCCertificate checks the BMC's TLS certificate (default: not, as BMCs mostly have
	// self-signed ones).
	VerifyBMCCertificate bool `yaml:"verifyBMCCertificate,omitempty"`
	// RootDeviceHints override the pool's.
	RootDeviceHints map[string]any `yaml:"rootDeviceHints,omitempty"`
}

// HostSelector selects machines by label.
type HostSelector struct {
	MatchLabels map[string]string `yaml:"matchLabels"`
}

// Image modes.
const (
	// ImagePrebuilt boots a generic image built once per release (e.g. from a marketplace)
	// and delivers the whole configuration as Ignition user data.
	ImagePrebuilt = "prebuilt"
	// ImageBuild builds an image for the cluster with "elemental3 customize", the
	// configuration embedded, and delivers only each node's hostname and role at boot.
	ImageBuild = "build"
)

// Image selects the Elemental image. For prebuilt images, empty means looked up in the
// image catalog by the release manifest (a stand-in until the release manifest lists its
// cloud images).
type Image struct {
	// Mode is prebuilt (default) or build.
	Mode string `yaml:"mode,omitempty"`
	// ElementalImage runs "elemental3 customize" in build mode. Default: the Elemental
	// container image of the version this binary renders with.
	ElementalImage string `yaml:"elementalImage,omitempty"`

	// ID of a specific image: an AMI ID on aws, an image name, self link or family path
	// (projects/<project>/global/images/family/<family>) on gcp, an image OCID on oci,
	// volume:<name>, a qcow2 path or URL on local. Used for every node regardless of
	// architecture.
	ID string `yaml:"id,omitempty"`
	// Owner and Name (a pattern) find the newest matching image per node architecture.
	Owner string `yaml:"owner,omitempty"`
	Name  string `yaml:"name,omitempty"`
	// Checksum of the image at ID (metal3: its SHA-256, or the URL of a checksum file).
	Checksum string `yaml:"checksum,omitempty"`
}

// IsZero reports whether no specific prebuilt image is selected.
func (i Image) IsZero() bool { return i.ID == "" && i.Owner == "" && i.Name == "" && i.Checksum == "" }

// Build reports whether the image is built for the cluster.
func (i Image) Build() bool { return i.Mode == ImageBuild }

// Node is one machine of the cluster, derived from the pools.
type Node struct {
	Hostname     string `json:"hostname"`
	Pool         string `json:"pool"`
	Type         string `json:"type"`
	Init         bool   `json:"init"`
	InstanceType string `json:"instance_type"`
	DiskSizeGB   int    `json:"disk_size_gb"`
	// Zone is an index into the cluster's zones; nodes of each pool spread round-robin.
	Zone int `json:"zone"`
	// Host is the machine of the node (Pool.Hosts), and its root device hints; HostSelector the
	// labels to pick one by (Pool.HostSelector).
	Host            *Host             `json:"host,omitempty"`
	HostSelector    map[string]string `json:"host_selector,omitempty"`
	RootDeviceHints map[string]any    `json:"root_device_hints,omitempty"`
}

// Load reads and validates deploy.yaml. Unknown fields are errors, to catch typos.
func Load(path string) (*Spec, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(data)
}

func Parse(data []byte) (*Spec, error) {
	var s Spec
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", FileName, err)
	}
	s.setDefaults()
	if err := s.Validate(); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", FileName, err)
	}
	return &s, nil
}

func (s *Spec) setDefaults() {
	if s.Image.Mode == "" {
		s.Image.Mode = ImagePrebuilt
	}
	if s.Cloud.Libvirt != nil {
		l := s.Cloud.Libvirt
		if l.Pool == "" {
			l.Pool = "default"
		}
		if l.IgnitionPool == "" {
			l.IgnitionPool = l.Pool
		}
		if l.Firmware == "" {
			l.Firmware = "/usr/share/qemu/ovmf-x86_64-4m-code.bin"
		}
		if l.NVRAMTemplate == "" {
			l.NVRAMTemplate = "/usr/share/qemu/ovmf-x86_64-4m-vars.bin"
		}
	}
	if s.Cloud.CAPI != nil {
		c := s.Cloud.CAPI
		if c.Namespace == "" {
			c.Namespace = "fleet-default"
		}
		if c.RancherAutoImport == nil {
			t := true
			c.RancherAutoImport = &t
		}
		if c.PodCIDR == "" {
			c.PodCIDR = "10.42.0.0/16"
		}
		if c.ServiceCIDR == "" {
			c.ServiceCIDR = "10.43.0.0/16"
		}
		if c.ControlPlaneAPIVersion == "" {
			c.ControlPlaneAPIVersion = "controlplane.cluster.x-k8s.io/v1beta2"
		}
		if c.BootstrapAPIVersion == "" {
			c.BootstrapAPIVersion = "bootstrap.cluster.x-k8s.io/v1beta2"
		}
		switch c.Infrastructure.Name {
		case "metal3":
			if c.Infrastructure.APIVersion == "" {
				c.Infrastructure.APIVersion = "infrastructure.cluster.x-k8s.io/v1beta1"
			}
			if c.Infrastructure.Metal3 == nil {
				c.Infrastructure.Metal3 = &CAPIMetal3{}
			}
			if c.Infrastructure.Metal3.AutomatedCleaningMode == "" {
				c.Infrastructure.Metal3.AutomatedCleaningMode = "metadata"
			}
		case "aws":
			if c.Infrastructure.APIVersion == "" {
				c.Infrastructure.APIVersion = "infrastructure.cluster.x-k8s.io/v1beta2"
			}
			if c.Infrastructure.AWS == nil {
				c.Infrastructure.AWS = &CAPIAWS{}
			}
			a := c.Infrastructure.AWS
			if a.IdentityKind == "" {
				a.IdentityKind = "AWSClusterControllerIdentity"
			}
			if a.IdentityName == "" {
				a.IdentityName = "default"
			}
			if a.ControlPlaneIAMInstanceProfile == "" {
				a.ControlPlaneIAMInstanceProfile = "control-plane.cluster-api-provider-aws.sigs.k8s.io"
			}
			if a.NodeIAMInstanceProfile == "" {
				a.NodeIAMInstanceProfile = "nodes.cluster-api-provider-aws.sigs.k8s.io"
			}
			if a.IgnitionStorageType == "" {
				if a.S3Bucket != "" {
					a.IgnitionStorageType = "ClusterObjectStore"
				} else {
					a.IgnitionStorageType = "UnencryptedUserData"
				}
			}
		}
	}
	if s.Network.VPCCIDR == "" {
		s.Network.VPCCIDR = defaultVPCCIDR
	}
	pools := append([]*Pool{&s.ControlPlane}, ptrs(s.Pools)...)
	for _, p := range pools {
		if p.DiskSizeGB == 0 {
			p.DiskSizeGB = defaultDiskSizeGB
		}
		if len(p.Hosts) > 0 && p.Count == 0 {
			p.Count = len(p.Hosts)
		}
	}
}

func (s *Spec) Validate() error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if !clusterNameRe.MatchString(s.Cluster.Name) {
		add("cluster.name %q must be 1-20 lowercase letters, digits or '-', starting with a letter", s.Cluster.Name)
	}
	if s.Cloud.Provider == "" {
		add("cloud.provider is required")
	}
	if len(s.Cloud.Zones) > maxZones {
		add("cloud.zones lists %d zones, at most %d are supported", len(s.Cloud.Zones), maxZones)
	}

	if p, err := netip.ParsePrefix(s.Network.VPCCIDR); err != nil || !p.Addr().Is4() {
		add("network.vpcCIDR %q must be an IPv4 CIDR", s.Network.VPCCIDR)
	}
	switch s.Network.Hostnames {
	case "", HostnamesLoadBalancer, HostnamesSSLIP:
	default:
		add("network.hostnames must be %s or %s, got %q", HostnamesLoadBalancer, HostnamesSSLIP, s.Network.Hostnames)
	}
	for _, c := range append(append([]string{}, s.Network.APICIDRs...), s.Network.IngressCIDRs...) {
		if _, err := netip.ParsePrefix(c); err != nil {
			add("invalid CIDR %q in network", c)
		}
	}

	cp := s.ControlPlane
	needsInstanceType := !(s.Cloud.Provider == "capi" && s.Cloud.CAPI != nil && s.Cloud.CAPI.Infrastructure.Name == "metal3")
	if cp.Name != "" {
		add("controlPlane.name is not used; control-plane nodes are named <cluster>-cp-NN")
	}
	if cp.Count < 1 || cp.Count%2 == 0 {
		add("controlPlane.count must be odd (1, 3, 5...) for etcd quorum, got %d", cp.Count)
	}
	validatePool(add, "controlPlane", cp, needsInstanceType)

	seen := map[string]bool{"cp": true}
	for i, p := range s.Pools {
		field := fmt.Sprintf("pools[%d]", i)
		switch {
		case !poolNameRe.MatchString(p.Name):
			add("%s.name %q must be 1-10 lowercase letters or digits, starting with a letter", field, p.Name)
		case seen[p.Name]:
			add("%s.name %q is used more than once (\"cp\" is reserved)", field, p.Name)
		}
		seen[p.Name] = true
		if p.Count < 0 {
			add("%s.count must not be negative", field)
		}
		validatePool(add, field, p, needsInstanceType)
	}

	img := s.Image
	switch img.Mode {
	case ImagePrebuilt:
		if img.ElementalImage != "" {
			add("image.elementalImage is only used with image.mode: build")
		}
	case ImageBuild:
		if !img.IsZero() {
			add("image.mode: build builds the image: id, owner and name are not used")
		}
	default:
		add("image.mode must be %s or %s, got %q", ImagePrebuilt, ImageBuild, img.Mode)
	}
	if img.ID != "" && (img.Owner != "" || img.Name != "") {
		add("image: set either id or owner and name, not both")
	}
	if (img.Owner == "") != (img.Name == "") {
		add("image: owner and name must be set together")
	}

	return errors.Join(errs...)
}

func ptrs(pools []Pool) []*Pool {
	out := make([]*Pool, len(pools))
	for i := range pools {
		out[i] = &pools[i]
	}
	return out
}

// UsesHosts reports whether pools list existing machines (Pool.Hosts) rather than a count of
// machines to create.
func (s *Spec) UsesHosts() bool {
	for _, p := range append([]Pool{s.ControlPlane}, s.Pools...) {
		if len(p.Hosts) > 0 || p.HostSelector != nil {
			return true
		}
	}
	return false
}

func validatePool(add func(string, ...any), field string, p Pool, needsInstanceType bool) {
	seen := map[string]bool{}
	for i, h := range p.Hosts {
		f := fmt.Sprintf("%s.hosts[%d]", field, i)
		switch {
		case h.Machine != "":
			if h.BMH != "" || h.BMC != "" || h.BootMACAddress != "" || h.VerifyBMCCertificate || h.RootDeviceHints != nil {
				add("%s: machine (a NICo machine) is used alone", f)
			}
		case h.BMH == "" && h.BMC == "":
			add("%s needs bmh (an enrolled BareMetalHost), bmc and bootMACAddress (a server to enrol), or machine (a NICo machine)", f)
		case h.BMC != "" && h.BootMACAddress == "":
			add("%s.bootMACAddress is required with bmc", f)
		case h.BMC == "" && (h.BootMACAddress != "" || h.VerifyBMCCertificate):
			add("%s: bootMACAddress and verifyBMCCertificate are only used with bmc", f)
		}
		for _, key := range []string{h.BMH, h.BMC, h.Machine} {
			if key != "" && seen[key] {
				add("%s: %s is listed twice", field, key)
			}
			seen[key] = key != ""
		}
	}
	if len(p.Hosts) > 0 {
		if p.HostSelector != nil {
			add("%s: list hosts or set a hostSelector, not both", field)
		}
		if p.Count != len(p.Hosts) {
			add("%s.count is the number of hosts (%d): leave it out", field, len(p.Hosts))
		}
		return
	}
	if p.HostSelector != nil {
		if len(p.HostSelector.MatchLabels) == 0 {
			add("%s.hostSelector.matchLabels must select hosts by at least one label", field)
		}
		if p.Count < 1 && field != "controlPlane" {
			add("%s.count is the number of hosts to pick with the hostSelector", field)
		}
		return
	}
	if !needsInstanceType {
		return
	}
	if p.InstanceType == "" {
		add("%s.instanceType is required", field)
	}
	if p.DiskSizeGB < 20 {
		add("%s.diskSizeGB must be at least 20", field)
	}
}

// ZoneCount is the number of zones the cluster spreads over.
func (s *Spec) ZoneCount() int {
	if len(s.Cloud.Zones) > 0 {
		return len(s.Cloud.Zones)
	}
	return min(maxZones, s.ControlPlane.Count)
}

// Nodes lists every machine: control-plane nodes first (the first one initialises the
// cluster), then each agent pool in the order of deploy.yaml.
func (s *Spec) Nodes() []Node {
	var nodes []Node
	zones := s.ZoneCount()
	add := func(pool, typ string, p Pool) {
		for i := range p.Count {
			n := Node{
				Hostname:     fmt.Sprintf("%s-%s-%02d", s.Cluster.Name, pool, i+1),
				Pool:         pool,
				Type:         typ,
				Init:         pool == "cp" && i == 0,
				InstanceType: p.InstanceType,
				DiskSizeGB:   p.DiskSizeGB,
				Zone:         i % zones,
			}
			if p.HostSelector != nil {
				n.HostSelector = p.HostSelector.MatchLabels
				n.RootDeviceHints = p.RootDeviceHints
			}
			if i < len(p.Hosts) {
				h := p.Hosts[i]
				n.Host = &h
				n.RootDeviceHints = p.RootDeviceHints
				if h.RootDeviceHints != nil {
					n.RootDeviceHints = h.RootDeviceHints
				}
			}
			nodes = append(nodes, n)
		}
	}
	add("cp", NodeTypeServer, s.ControlPlane)
	for _, p := range s.Pools {
		add(p.Name, NodeTypeAgent, p)
	}
	return nodes
}
