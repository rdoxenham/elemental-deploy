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

// Package capi deploys clusters through Cluster API (v1beta2) and CAPRKE2 (v1beta2) on a
// Rancher 2.16 management cluster, translating the Elemental configuration directory into
// native CAPRKE2 resources (Option A) with Metal3 or AWS infrastructure providers.
package capi

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"text/template"

	"github.com/suse/elemental-deploy/internal/configdir"
	"github.com/suse/elemental-deploy/internal/providers"
	"github.com/suse/elemental-deploy/internal/spec"
)

const (
	metal3UserDataLimit = 768 * 1024
	awsUserDataLimit    = 16 * 1024
	awsS3UserDataLimit  = 512 * 1024
)

//go:embed deploy.yaml.tmpl
var specTemplate string

//go:embed manifests/traefik-metal3.yaml.tmpl
var traefikMetal3Template string

func init() { providers.Register(provider{}) }

type provider struct{}

func (provider) Name() string { return "capi" }

// Modules is nil: capi renders and applies CAPI manifests directly without Terraform/OpenTofu.
func (provider) Modules() fs.FS { return nil }

var hexRe = regexp.MustCompile(`^[0-9a-fA-F]+$`)

func (provider) Validate(s *spec.Spec) error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if s.Cloud.CAPI == nil {
		return errors.New("cloud.capi is required for the capi provider")
	}
	if s.Cloud.Libvirt != nil || s.Cloud.Metal3 != nil || s.Cloud.NICo != nil || s.Cloud.Project != "" || s.Cloud.Compartment != "" {
		add("cloud.libvirt, metal3, nico, project and compartment are not used by the capi provider (configure cloud.capi instead)")
	}
	if s.Image.Build() {
		add("image.mode: build is not used by the capi provider: build a generic image once with " +
			"'elemental3-deploy image build --provider metal3|aws' and set image.mode: prebuilt")
	}

	infra := s.Cloud.CAPI.Infrastructure.Name
	switch infra {
	case "metal3":
		if s.Cloud.Region != "" {
			add("cloud.region is not used with cloud.capi.infrastructure.name: metal3")
		}
		if a, err := netip.ParseAddr(s.Network.APIVIP); err != nil || !a.Is4() {
			add("network.apiVIP must be an IPv4 address for CAPI metal3, got %q", s.Network.APIVIP)
		}
		if s.Network.IngressVIP != "" {
			if a, err := netip.ParseAddr(s.Network.IngressVIP); err != nil || !a.Is4() {
				add("network.ingressVIP must be an IPv4 address, got %q", s.Network.IngressVIP)
			}
			if s.Network.APIVIP == s.Network.IngressVIP {
				add("network.apiVIP and network.ingressVIP must be different addresses")
			}
		}
		for i, p := range append([]spec.Pool{s.ControlPlane}, s.Pools...) {
			field := "controlPlane"
			if i > 0 {
				field = fmt.Sprintf("pools[%d]", i-1)
			}
			if len(p.Hosts) > 0 {
				add("%s.hosts is not used by CAPI metal3: CAPM3 claims enrolled BareMetalHosts via hostSelector (or any available host when omitted)", field)
			}
			if p.InstanceType != "" {
				add("%s.instanceType is not used on CAPI metal3", field)
			}
		}
		if u, err := url.Parse(s.Image.ID); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			add("image.id must be the http(s) URL of a generic Elemental image for metal3, got %q", s.Image.ID)
		}
		if s.Image.Checksum == "" {
			add("image.checksum is required for CAPI metal3 (SHA-256 hex or checksum URL)")
		} else if !strings.HasPrefix(s.Image.Checksum, "http://") && !strings.HasPrefix(s.Image.Checksum, "https://") && checksumType(s.Image.Checksum) == "" {
			add("image.checksum must be a SHA-256, SHA-512, MD5 hex string or http(s) URL")
		}

	case "aws":
		if s.Cloud.Region == "" {
			add("cloud.region is required with cloud.capi.infrastructure.name: aws")
		}
		if s.Network.APIVIP != "" || s.Network.IngressVIP != "" {
			add("network.apiVIP and network.ingressVIP are not used on CAPI aws: CAPA provisions an NLB")
		}
		if !strings.HasPrefix(s.Image.ID, "ami-") {
			add("image.id must be an AMI ID (ami-...) for CAPI aws, got %q", s.Image.ID)
		}
		for i, p := range append([]spec.Pool{s.ControlPlane}, s.Pools...) {
			field := "controlPlane"
			if i > 0 {
				field = fmt.Sprintf("pools[%d]", i-1)
			}
			if len(p.Hosts) > 0 || p.HostSelector != nil {
				add("%s: hosts and hostSelector are only used with CAPI metal3", field)
			}
		}
		awsCfg := s.Cloud.CAPI.Infrastructure.AWS
		if awsCfg != nil {
			switch awsCfg.IgnitionStorageType {
			case "UnencryptedUserData", "ClusterObjectStore":
			default:
				add("cloud.capi.infrastructure.aws.ignitionStorageType must be UnencryptedUserData or ClusterObjectStore")
			}
			if awsCfg.IgnitionStorageType == "ClusterObjectStore" && awsCfg.S3Bucket == "" {
				add("cloud.capi.infrastructure.aws.s3Bucket is required when ignitionStorageType is ClusterObjectStore")
			}
		}

	default:
		add("unsupported cloud.capi.infrastructure.name %q (supported: metal3, aws)", infra)
	}

	return errors.Join(errs...)
}

func checksumType(sum string) string {
	if !hexRe.MatchString(sum) {
		return ""
	}
	return map[int]string{32: "md5", 64: "sha256", 128: "sha512"}[len(sum)]
}

func (provider) IgnitionPlatformID() string { return "openstack" }

func (provider) Environment(*spec.Spec) []string { return nil }

func (provider) ImageVars(*spec.Spec, spec.Image, *providers.Build) (map[string]any, error) {
	return nil, nil
}

func (provider) InfraVars(*spec.Spec) map[string]any { return nil }

func (provider) Infra(map[string]json.RawMessage) (providers.Infra, error) {
	return providers.Infra{}, nil
}

func (provider) PlaceholderInfra(s *spec.Spec) providers.Infra {
	if s.Cloud.CAPI != nil && s.Cloud.CAPI.Infrastructure.Name == "metal3" {
		ingress := s.Network.IngressVIP
		if ingress == "" {
			ingress = s.Network.APIVIP
		}
		// Managed: Elemental adds MetalLB and endpoint-copier-operator, and its kubernetes-vip
		// Service (no selector: endpoint-copier copies the API servers' endpoints into it), as
		// the metal3 and libvirt providers do. The VIP answers once the first control plane
		// installed them; CAPI and joining control planes wait for it.
		return providers.Infra{
			Endpoints: configdir.Endpoints{
				APIVIP:          s.Network.APIVIP,
				APIHost:         s.Network.APIVIP + ".sslip.io",
				PublicAPIHost:   s.Network.APIVIP + ".sslip.io",
				IngressHost:     ingress + ".sslip.io",
				APIVIPMode:      "managed",
				WildcardIngress: true,
			},
			Platform: "linux/amd64",
		}
	}
	lbHost := fmt.Sprintf("%s-apiserver.%s.elb.amazonaws.com", s.Cluster.Name, s.Cloud.Region)
	return providers.Infra{
		Endpoints: configdir.Endpoints{
			APIVIP:        "10.0.0.10",
			APIHost:       lbHost,
			PublicAPIHost: lbHost,
			IngressHost:   lbHost,
			APIVIPMode:    "external",
		},
		Platform: "linux/amd64",
	}
}

func (provider) NoFileCompression() bool { return false }

func (provider) UserDataLimit() int { return metal3UserDataLimit }

func (provider) EncodeUserData(ignition []byte) (string, int, error) {
	return string(ignition), len(ignition), nil
}

func (provider) NodesVars(*spec.Spec, spec.Image, map[string]string, []byte) map[string]any {
	return nil
}

func (provider) SpecTemplate() string { return specTemplate }

func (provider) GenericImage() providers.GenericImage {
	return providers.GenericImage{Format: "qcow2", Extension: "qcow2", DiskSizeGB: 10}
}

const traefikManifest = "kubernetes/manifests/elemental-deploy-traefik.yaml"

// Platform: on metal3, Traefik's Service gets the ingress address from MetalLB (installed by
// Elemental for the managed API address), as on the metal3 provider.
func (provider) Platform(s *spec.Spec) (providers.Platform, error) {
	files := map[string]string{}
	if s.Cloud.CAPI != nil && s.Cloud.CAPI.Infrastructure.Name == "metal3" {
		if s.Network.IngressVIP != "" {
			var trBuf strings.Builder
			if err := template.Must(template.New("traefik").Parse(traefikMetal3Template)).Execute(&trBuf, map[string]string{
				"IngressVIP": s.Network.IngressVIP,
			}); err != nil {
				return providers.Platform{}, err
			}
			files[traefikManifest] = trBuf.String()
		}
		return providers.Platform{
			ServerDefaults: map[string]any{"ingress-controller": "traefik"},
			Files:          files,
		}, nil
	}
	return providers.Platform{
		ServerDefaults: map[string]any{"ingress-controller": "traefik"},
		PrivateNodes:   true,
	}, nil
}
