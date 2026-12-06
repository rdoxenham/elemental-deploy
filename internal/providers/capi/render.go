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

package capi

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/coreos/ignition/v2/config/v3_5"
	"github.com/coreos/ignition/v2/config/v3_5/types"
	"github.com/vincent-petithory/dataurl"
	"go.yaml.in/yaml/v3"

	"github.com/suse/elemental/v3/pkg/render"

	"github.com/suse/elemental-deploy/internal/configdir"
	"github.com/suse/elemental-deploy/internal/providers"
	"github.com/suse/elemental-deploy/internal/spec"
)

// elementalConfigUnitOff is a drop-in that keeps the image's k8s-config-installer.service
// from running: conditions add up, and this one is never true.
const elementalConfigUnitOff = `[Unit]
# CAPI machine: CAPRKE2 configures and starts RKE2, /opt/install.sh installs it.
ConditionPathExists=/run/elemental-deploy/k8s-config-installer-is-replaced-by-caprke2
`

// elementalResourceUnitInitOnly limits k8s-resource-installer.service to the control plane that
// initialised the cluster, as in non-CAPI deployments. Every control plane gets the same user
// data (so the same runtime.env, IS_INIT_NODE=true); CAPRKE2 gives the joining ones a server:
// (the API endpoint) in config.yaml, and the first one none. Conditions add up.
const elementalResourceUnitInitOnly = `[Service]
ExecCondition=/bin/sh -c '! grep -q "^server:" /etc/rancher/rke2/config.yaml'
`

// rke2InstallShim is the /opt/install.sh CAPRKE2 runs on air-gapped nodes, before
// restorecon on /etc/systemd/system/rke2-<type>.service and systemctl enable --now. Elemental
// images carry RKE2's artifacts and install script in /opt/k8s/install; Elemental's own
// first-boot installer (switched off on CAPI machines) runs it into /opt/rke2, which also moves
// the units to /etc/systemd/system. The shim does the same, if RKE2 is not there yet, and
// checks the result. Like RKE2's install.sh it never configures, enables or starts RKE2.
const rke2InstallShim = `#!/bin/sh
set -eu
ARTIFACTS=/opt/k8s/install
installed() {
  [ -x /opt/rke2/bin/rke2 ] && [ -e /etc/systemd/system/rke2-server.service ] && [ -e /etc/systemd/system/rke2-agent.service ]
}
if ! installed; then
  if [ ! -f "$ARTIFACTS/install.sh" ]; then
    echo "RKE2 is not installed and $ARTIFACTS/install.sh is missing: not an Elemental image with Kubernetes" >&2
    exit 1
  fi
  echo "Installing RKE2 from $ARTIFACTS"
  INSTALL_RKE2_ARTIFACT_PATH="$ARTIFACTS" INSTALL_RKE2_TAR_PREFIX=/opt/rke2 sh "$ARTIFACTS/install.sh"
fi
systemctl daemon-reload
if ! installed; then
  echo "RKE2 installation is incomplete: /opt/rke2/bin/rke2 or its units in /etc/systemd/system are missing" >&2
  exit 1
fi
`

// metal3PreinstallScript mounts the OpenStack config-2 drive under /run and sets the
// hostname, node-name and the metal3.io/uuid node label (the BareMetalHost's UID) in
// /etc/rancher/rke2/config.yaml, and the kubelet's provider ID, before RKE2 starts. CAPM3
// accepts only its own provider ID, metal3://<namespace>/<host>/<machine>, which it puts in the
// metadata as "providerid"; without it, RKE2's cloud controller sets rke2://<node>, which CAPM3
// rejects. The provider ID goes in a config.yaml.d drop-in, appended to CAPRKE2's kubelet-arg.
const metal3PreinstallScript = `#!/bin/sh
set -eu
MNT=/run/capi-config-2
mkdir -p "$MNT"
mount -o ro -L config-2 "$MNT"
trap 'umount "$MNT" 2>/dev/null || true' EXIT
META="$MNT/openstack/latest/meta_data.json"
test -f "$META" || exit 0
UUID=$(sed -n 's/.*"uuid"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$META" | head -n1)
PROVIDERID=$(sed -n 's/.*"providerid"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$META" | head -n1)
if [ -n "$PROVIDERID" ]; then
  mkdir -p /etc/rancher/rke2/config.yaml.d
  printf 'kubelet-arg+:\n  - provider-id=metal3://%s\n' "$PROVIDERID" > /etc/rancher/rke2/config.yaml.d/40-metal3-provider-id.yaml
else
  echo "no providerid in the Metal3 metadata: CAPM3 will reject the node's provider ID" >&2
fi
HOST=$(sed -n 's/.*"local-hostname"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$META" | head -n1)
if [ -z "$HOST" ]; then
  HOST=$(sed -n 's/.*"name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$META" | head -n1)
fi
if [ -n "$HOST" ]; then
  hostnamectl set-hostname "$HOST" 2>/dev/null || echo "$HOST" > /etc/hostname
fi
if [ -f /etc/rancher/rke2/config.yaml ]; then
  if [ -n "$HOST" ] && ! grep -q '^node-name:' /etc/rancher/rke2/config.yaml; then
    printf 'node-name: %s\n' "$HOST" >> /etc/rancher/rke2/config.yaml
  fi
  if [ -n "$UUID" ] && ! grep -q 'metal3.io/uuid=' /etc/rancher/rke2/config.yaml; then
    if ! grep -q '^node-label:' /etc/rancher/rke2/config.yaml; then
      printf 'node-label:\n' >> /etc/rancher/rke2/config.yaml
    fi
    printf '  - metal3.io/uuid=%s\n' "$UUID" >> /etc/rancher/rke2/config.yaml
  fi
fi
`

// metal3PreinstallUnit sets the node's hostname, name, metal3.io/uuid label and provider ID
// from Ironic's OpenStack config-2 metadata drive before RKE2 starts.
const metal3PreinstallUnit = `[Unit]
Description=Configure hostname, Metal3 node label and provider ID for CAPRKE2
Wants=network-online.target
After=network-online.target
Before=rke2-install.service rke2-server.service rke2-agent.service
ConditionPathExists=!/run/cluster-api/bootstrap-success.complete

[Service]
Type=oneshot
User=root
ExecStart=/usr/local/bin/rke2-preinstall.sh

[Install]
WantedBy=multi-user.target
`

type caprke2File struct {
	Path        string `yaml:"path"`
	Content     string `yaml:"content"`
	Owner       string `yaml:"owner,omitempty"`
	Permissions string `yaml:"permissions,omitempty"`
}

// RenderManifests runs pkg/render on the prepared Elemental configuration directory and
// converts the output into native CAPI v1beta2 + CAPRKE2 v1beta2 manifests (Option A).
func (p provider) RenderManifests(ctx context.Context, in providers.ManifestInput) ([]byte, error) {
	s := in.Spec
	capiCfg := s.Cloud.CAPI
	rke2Ver := normalizeRKE2Version(capiCfg.RKE2Version, in.KubernetesVersion)
	if rke2Ver == "" {
		return nil, fmt.Errorf("could not determine RKE2 version from release.yaml: set cloud.capi.rke2Version in %s", spec.FileName)
	}

	rendered, err := render.Render(ctx, render.Options{
		Files:             in.PreparedFiles,
		NoFileCompression: true,
		Nodes: []render.Node{
			{Hostname: s.Cluster.Name + "-cp-tpl", Type: spec.NodeTypeServer, Init: true},
			{Hostname: s.Cluster.Name + "-wk-tpl", Type: spec.NodeTypeAgent, Init: false},
		},
		Platform: "linux/amd64",
		Logger:   in.Logger,
	})
	if err != nil {
		return nil, fmt.Errorf("rendering Elemental configuration for CAPI: %w", err)
	}

	// Elemental images carry RKE2: CAPRKE2 must not download it.
	const airGapped = true
	isMetal3 := capiCfg.Infrastructure.Name == "metal3"

	cpButane, err := extractCAPRKE2Payload(rendered.Nodes[s.Cluster.Name+"-cp-tpl"], true, isMetal3)
	if err != nil {
		return nil, fmt.Errorf("converting control-plane Ignition: %w", err)
	}
	wkButane, err := extractCAPRKE2Payload(rendered.Nodes[s.Cluster.Name+"-wk-tpl"], false, isMetal3)
	if err != nil {
		return nil, fmt.Errorf("converting worker Ignition: %w", err)
	}

	serverCfg, extraDropIn, extraAgentArgs, err := extractServerConfig(in.PreparedFiles, s, in.Endpoints)
	if err != nil {
		return nil, err
	}
	var cpManifestFiles []caprke2File
	if extraDropIn != "" {
		cpManifestFiles = append(cpManifestFiles, caprke2File{
			Path:        "/etc/rancher/rke2/config.yaml.d/50-elemental-deploy.yaml",
			Content:     extraDropIn,
			Owner:       "root:root",
			Permissions: "0600",
		})
	}

	if capiCfg.Infrastructure.Name == "aws" {
		limit := awsUserDataLimit
		if capiCfg.Infrastructure.AWS != nil && capiCfg.Infrastructure.AWS.IgnitionStorageType == "ClusterObjectStore" {
			limit = awsS3UserDataLimit
		}
		if len(cpButane) > limit {
			return nil, fmt.Errorf("control-plane additionalUserData is %d bytes (limit %d bytes): configure cloud.capi.infrastructure.aws.s3Bucket to use ClusterObjectStore", len(cpButane), limit)
		}
	}

	var docs []map[string]any
	switch capiCfg.Infrastructure.Name {
	case "metal3":
		docs = buildMetal3ClusterDocs(s, rke2Ver, airGapped, serverCfg, extraAgentArgs, cpButane, wkButane, cpManifestFiles)
	case "aws":
		docs = buildAWSClusterDocs(s, rke2Ver, airGapped, serverCfg, extraAgentArgs, cpButane, wkButane, cpManifestFiles)
	default:
		return nil, fmt.Errorf("unsupported CAPI infrastructure %q", capiCfg.Infrastructure.Name)
	}

	return marshalMultiDoc(docs)
}

// Elemental's first-boot pieces (see its rendered Ignition): k8s-config-installer.service
// (k8s_conf_deploy.sh) writes RKE2's configuration from server.yaml, init.yaml and agent.yaml,
// installs RKE2 and starts it; k8s-resource-installer.service (k8s_res_deploy.sh), on the init
// node, installs the release's Helm charts and manifests from /var/lib/elemental/kubernetes once
// rke2-server runs. Both read /var/lib/elemental/runtime.env.
const (
	elementalK8sDir       = "/var/lib/elemental/kubernetes/"
	elementalRuntimeEnv   = "/var/lib/elemental/runtime.env"
	elementalConfigUnit   = "k8s-config-installer.service"
	elementalResourceUnit = "k8s-resource-installer.service"
)

// elementalRKE2Config are the files of Elemental's RKE2 configuration step: CAPRKE2 writes the
// configuration, token and join address itself.
var elementalRKE2Config = []string{
	elementalK8sDir + "k8s_conf_deploy.sh",
	elementalK8sDir + "server.yaml",
	elementalK8sDir + "init.yaml",
	elementalK8sDir + "agent.yaml",
}

// extractCAPRKE2Payload turns a node's rendered Ignition into the Butane YAML of CAPRKE2's
// additionalUserData. CAPRKE2 owns RKE2 (install, configuration, token, joining, start), so
// Elemental's RKE2 configuration step is dropped; on control planes Elemental's resource
// installer stays, to install the release's charts (MetalLB and endpoint-copier for the API VIP
// included) and manifests. CAPRKE2 does not say which control plane initialized the cluster, so
// every control plane runs it (it tolerates objects that exist). Workers keep nothing of
// /var/lib/elemental/kubernetes. The node identity comes from Metal3's metadata, not Elemental's
// /etc/hostname.
func extractCAPRKE2Payload(rawIgnition []byte, isControlPlane, isMetal3 bool) (string, error) {
	cfg, report, err := v3_5.Parse(rawIgnition)
	if err != nil || report.IsFatal() {
		return "", fmt.Errorf("parsing rendered Ignition: %v (%s)", err, report.String())
	}

	runtimeEnv := "NODETYPE=agent\nIS_INIT_NODE=false\n"
	if isControlPlane {
		runtimeEnv = "NODETYPE=server\nIS_INIT_NODE=true\n"
	}
	butaneFiles := []map[string]any{
		{"path": elementalRuntimeEnv, "mode": 0o644, "overwrite": true, "contents": map[string]any{"inline": runtimeEnv}},
		{"path": "/opt/install.sh", "mode": 0o755, "overwrite": true, "contents": map[string]any{"inline": rke2InstallShim}},
	}

	for _, f := range cfg.Storage.Files {
		path := f.Path
		switch {
		case path == "/etc/hostname", path == elementalRuntimeEnv, slices.Contains(elementalRKE2Config, path):
			continue
		case path == elementalK8sDir+"registries.yaml":
			path = "/etc/rancher/rke2/registries.yaml" // where k8s_conf_deploy.sh puts it
		case !isControlPlane && strings.HasPrefix(path, elementalK8sDir):
			continue
		}
		decoded, err := decodeIgnitionFile(f)
		if err != nil {
			return "", err
		}
		entry := map[string]any{"path": path, "overwrite": f.Overwrite == nil || *f.Overwrite}
		if f.Mode != nil {
			entry["mode"] = *f.Mode
		}
		if utf8.Valid(decoded) && !bytes.ContainsRune(decoded, 0) {
			entry["contents"] = map[string]any{"inline": string(decoded)}
		} else {
			entry["contents"] = map[string]any{"source": dataurl.EncodeBytes(decoded)}
		}
		butaneFiles = append(butaneFiles, entry)
	}
	if isMetal3 {
		butaneFiles = append(butaneFiles, map[string]any{
			"path":      "/usr/local/bin/rke2-preinstall.sh",
			"mode":      0o755,
			"overwrite": true,
			"contents":  map[string]any{"inline": metal3PreinstallScript},
		})
	}

	var butaneLinks []map[string]any
	for _, l := range cfg.Storage.Links {
		link := map[string]any{"path": l.Path, "target": *l.Target}
		if l.Overwrite != nil {
			link["overwrite"] = *l.Overwrite
		}
		if l.Hard != nil {
			link["hard"] = *l.Hard
		}
		butaneLinks = append(butaneLinks, link)
	}

	var butaneDirs []map[string]any
	for _, dir := range cfg.Storage.Directories {
		dm := map[string]any{"path": dir.Path}
		if dir.Mode != nil {
			dm["mode"] = *dir.Mode
		}
		butaneDirs = append(butaneDirs, dm)
	}

	var butaneUnits []map[string]any
	for _, u := range cfg.Systemd.Units {
		if u.Name == elementalConfigUnit || (!isControlPlane && u.Name == elementalResourceUnit) {
			continue
		}
		um := map[string]any{"name": u.Name}
		if u.Enabled != nil {
			um["enabled"] = *u.Enabled
		}
		if u.Mask != nil {
			um["mask"] = *u.Mask
		}
		if u.Contents != nil && *u.Contents != "" {
			um["contents"] = *u.Contents
		}
		var dropins []map[string]any
		for _, d := range u.Dropins {
			dm := map[string]any{"name": d.Name}
			if d.Contents != nil {
				dm["contents"] = *d.Contents
			}
			dropins = append(dropins, dm)
		}
		if u.Name == elementalResourceUnit {
			dropins = append(dropins, map[string]any{"name": "10-elemental-deploy-capi.conf", "contents": elementalResourceUnitInitOnly})
		}
		if len(dropins) > 0 {
			um["dropins"] = dropins
		}
		butaneUnits = append(butaneUnits, um)
	}
	// Images built with a Kubernetes configuration carry k8s-config-installer.service, which
	// would install RKE2 with the image's configuration drop-in (config.yaml.d wins over
	// CAPRKE2's config.yaml) and start rke2-server, workers included. A failing condition
	// switches it off without touching the image's unit file; /opt/install.sh installs RKE2.
	butaneUnits = append(butaneUnits, map[string]any{
		"name":    elementalConfigUnit,
		"dropins": []map[string]any{{"name": "10-elemental-deploy-capi.conf", "contents": elementalConfigUnitOff}},
	})
	if isMetal3 {
		butaneUnits = append(butaneUnits, map[string]any{
			"name":     "rke2-preinstall.service",
			"enabled":  true,
			"contents": metal3PreinstallUnit,
		})
	}

	var butaneUsers []map[string]any
	for _, usr := range cfg.Passwd.Users {
		um := map[string]any{"name": usr.Name}
		if usr.PasswordHash != nil {
			um["password_hash"] = *usr.PasswordHash
		}
		if len(usr.SSHAuthorizedKeys) > 0 {
			var keys []string
			for _, k := range usr.SSHAuthorizedKeys {
				keys = append(keys, string(k))
			}
			um["ssh_authorized_keys"] = keys
		}
		if len(usr.Groups) > 0 {
			var groups []string
			for _, g := range usr.Groups {
				groups = append(groups, string(g))
			}
			um["groups"] = groups
		}
		if usr.Shell != nil {
			um["shell"] = *usr.Shell
		}
		butaneUsers = append(butaneUsers, um)
	}

	// /opt is a btrfs subvolume not mounted in the initrd: Ignition mounts it to write
	// /opt/install.sh. Only one: Ignition keys filesystems by device, and every subvolume is
	// on the same device (a second entry is rejected as a duplicate).
	storage := map[string]any{
		"files": butaneFiles,
		"filesystems": []map[string]any{
			{"device": "/dev/disk/by-partlabel/SYSTEM", "format": "btrfs", "path": "/opt", "wipe_filesystem": false, "mount_options": []string{"subvol=/@/opt"}},
		},
	}
	if len(butaneLinks) > 0 {
		storage["links"] = butaneLinks
	}
	if len(butaneDirs) > 0 {
		storage["directories"] = butaneDirs
	}
	butaneDoc := map[string]any{
		"variant": "flatcar",
		"version": "1.4.0",
		"storage": storage,
	}
	if len(butaneUnits) > 0 {
		butaneDoc["systemd"] = map[string]any{"units": butaneUnits}
	}
	if len(butaneUsers) > 0 {
		butaneDoc["passwd"] = map[string]any{"users": butaneUsers}
	}
	var b bytes.Buffer
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	if err := enc.Encode(butaneDoc); err != nil {
		return "", err
	}
	_ = enc.Close()
	return b.String(), nil
}

func decodeIgnitionFile(f types.File) ([]byte, error) {
	if f.Contents.Source == nil {
		return nil, nil
	}
	u, err := dataurl.DecodeString(*f.Contents.Source)
	if err != nil {
		return nil, fmt.Errorf("decoding %s: %w", f.Path, err)
	}
	data := u.Data
	if f.Contents.Compression != nil && *f.Contents.Compression == "gzip" {
		zr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("decompressing %s: %w", f.Path, err)
		}
		data, err = io.ReadAll(zr)
		_ = zr.Close()
		if err != nil {
			return nil, fmt.Errorf("reading gzip %s: %w", f.Path, err)
		}
	}
	return data, nil
}

func normalizeRKE2Version(override, catalogVer string) string {
	v := strings.TrimSpace(override)
	if v == "" {
		v = strings.TrimSpace(catalogVer)
	}
	if v == "" {
		return ""
	}
	if !strings.HasPrefix(v, "v") {
		v = "v" + v
	}
	if !strings.Contains(v, "+rke2") {
		v += "+rke2r1"
	}
	return v
}

func extractServerConfig(files map[string]string, s *spec.Spec, ep configdir.Endpoints) (map[string]any, string, []string, error) {
	raw := files[configdir.ServerPath]
	var parsed map[string]any
	if err := yaml.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil, "", nil, fmt.Errorf("parsing %s: %w", configdir.ServerPath, err)
	}
	serverCfg := map[string]any{}
	if cni, ok := parsed["cni"].(string); ok && cni != "" {
		serverCfg["cni"] = cni
	}
	if ic, ok := parsed["ingress-controller"].(string); ok && ic != "" {
		serverCfg["ingressController"] = []string{ic}
	}
	var sans []string
	switch v := parsed["tls-san"].(type) {
	case []any:
		for _, item := range v {
			if str, ok := item.(string); ok && str != "" && !slices.Contains(sans, str) {
				sans = append(sans, str)
			}
		}
	case string:
		if v != "" {
			sans = append(sans, v)
		}
	}
	// metal3: the API VIP is the Metal3Cluster's controlPlaneEndpoint, which CAPRKE2 adds to
	// the TLS SANs itself.
	if s.Cloud.CAPI.Infrastructure.Name == "metal3" && s.Network.APIVIP != "" {
		sans = slices.DeleteFunc(sans, func(san string) bool { return san == s.Network.APIVIP })
	}
	if ep.PublicAPIHost != "" && !strings.Contains(ep.PublicAPIHost, "amazonaws.com") && !slices.Contains(sans, ep.PublicAPIHost) {
		sans = append(sans, ep.PublicAPIHost)
	}
	if len(sans) > 0 {
		serverCfg["tlsSan"] = sans
	}

	extra := map[string]any{}
	for k, v := range parsed {
		switch k {
		case "token", "server", "cni", "tls-san", "ingress-controller":
		default:
			extra[k] = v
		}
	}
	var dropIn string
	if len(extra) > 0 {
		b, err := yaml.Marshal(extra)
		if err != nil {
			return nil, "", nil, err
		}
		dropIn = string(b)
	}

	// metal3: the provider ID is set by the preinstall, from the metadata (it is per machine).
	var kubeletExtraArgs []string
	return serverCfg, dropIn, kubeletExtraArgs, nil
}

func clusterObject(s *spec.Spec, infraKind string) map[string]any {
	c := s.Cloud.CAPI
	labels := map[string]string{}
	maps.Copy(labels, s.Tags)
	if c.RancherAutoImport != nil && *c.RancherAutoImport {
		labels["cluster-api.cattle.io/rancher-auto-import"] = "true"
	}
	meta := map[string]any{
		"name":      s.Cluster.Name,
		"namespace": c.Namespace,
	}
	if len(labels) > 0 {
		meta["labels"] = labels
	}
	return map[string]any{
		"apiVersion": "cluster.x-k8s.io/v1beta2",
		"kind":       "Cluster",
		"metadata":   meta,
		"spec": map[string]any{
			"clusterNetwork": map[string]any{
				"pods":     map[string]any{"cidrBlocks": []string{c.PodCIDR}},
				"services": map[string]any{"cidrBlocks": []string{c.ServiceCIDR}},
			},
			"controlPlaneRef": map[string]any{
				"apiGroup": "controlplane.cluster.x-k8s.io",
				"kind":     "RKE2ControlPlane",
				"name":     s.Cluster.Name + "-control-plane",
			},
			"infrastructureRef": map[string]any{
				"apiGroup": "infrastructure.cluster.x-k8s.io",
				"kind":     infraKind,
				"name":     s.Cluster.Name,
			},
		},
	}
}

func agentConfigMap(airGapped bool, kubeletArgs []string, butaneConfig string) map[string]any {
	ac := map[string]any{
		"format": "ignition",
	}
	if airGapped {
		ac["airGapped"] = true
	}
	if len(kubeletArgs) > 0 {
		ac["kubelet"] = map[string]any{"extraArgs": kubeletArgs}
	}
	if butaneConfig != "" {
		ac["additionalUserData"] = map[string]any{"config": butaneConfig}
	}
	return ac
}

func rke2ControlPlaneObject(s *spec.Spec, infraKind, infraTemplateName, rke2Ver string, airGapped bool,
	serverCfg map[string]any, kubeletArgs []string, cpButane string, files []caprke2File, regMethod string,
) map[string]any {
	c := s.Cloud.CAPI
	maxSurge := 1
	if c.Infrastructure.Name == "metal3" {
		maxSurge = 0
	}
	cpSpec := map[string]any{
		"replicas": s.ControlPlane.Count,
		"version":  rke2Ver,
		"machineTemplate": map[string]any{
			"spec": map[string]any{
				"infrastructureRef": map[string]any{
					"apiGroup": "infrastructure.cluster.x-k8s.io",
					"kind":     infraKind,
					"name":     infraTemplateName,
				},
			},
		},
		"rolloutStrategy": map[string]any{
			"type":          "RollingUpdate",
			"rollingUpdate": map[string]any{"maxSurge": maxSurge},
		},
		"agentConfig": agentConfigMap(airGapped, kubeletArgs, cpButane),
	}
	if len(serverCfg) > 0 {
		cpSpec["serverConfig"] = serverCfg
	}
	if regMethod != "" {
		cpSpec["registrationMethod"] = regMethod
	}
	if len(files) > 0 {
		cpSpec["files"] = files
	}
	return map[string]any{
		"apiVersion": c.ControlPlaneAPIVersion,
		"kind":       "RKE2ControlPlane",
		"metadata": map[string]any{
			"name":      s.Cluster.Name + "-control-plane",
			"namespace": c.Namespace,
		},
		"spec": cpSpec,
	}
}

func workerPoolDocs(s *spec.Spec, pool spec.Pool, infraKind, infraTemplateName, rke2Ver string,
	airGapped bool, kubeletArgs []string, wkButane string,
) []map[string]any {
	c := s.Cloud.CAPI
	baseName := fmt.Sprintf("%s-%s", s.Cluster.Name, pool.Name)
	rke2Tpl := map[string]any{
		"apiVersion": c.BootstrapAPIVersion,
		"kind":       "RKE2ConfigTemplate",
		"metadata": map[string]any{
			"name":      baseName,
			"namespace": c.Namespace,
		},
		"spec": map[string]any{
			"template": map[string]any{
				"spec": map[string]any{
					"agentConfig": agentConfigMap(airGapped, kubeletArgs, wkButane),
				},
			},
		},
	}
	md := map[string]any{
		"apiVersion": "cluster.x-k8s.io/v1beta2",
		"kind":       "MachineDeployment",
		"metadata": map[string]any{
			"name":      baseName,
			"namespace": c.Namespace,
			"labels":    map[string]string{"cluster.x-k8s.io/cluster-name": s.Cluster.Name},
		},
		"spec": map[string]any{
			"clusterName": s.Cluster.Name,
			"replicas":    pool.Count,
			"selector":    map[string]any{"matchLabels": map[string]string{"cluster.x-k8s.io/cluster-name": s.Cluster.Name, "pool": pool.Name}},
			"template": map[string]any{
				"metadata": map[string]any{
					"labels": map[string]string{"cluster.x-k8s.io/cluster-name": s.Cluster.Name, "pool": pool.Name},
				},
				"spec": map[string]any{
					"clusterName": s.Cluster.Name,
					"version":     rke2Ver,
					"bootstrap": map[string]any{
						"configRef": map[string]any{
							"apiGroup": "bootstrap.cluster.x-k8s.io",
							"kind":     "RKE2ConfigTemplate",
							"name":     baseName,
						},
					},
					"infrastructureRef": map[string]any{
						"apiGroup": "infrastructure.cluster.x-k8s.io",
						"kind":     infraKind,
						"name":     infraTemplateName,
					},
				},
			},
		},
	}
	return []map[string]any{rke2Tpl, md}
}

func buildMetal3ClusterDocs(s *spec.Spec, rke2Ver string, airGapped bool, serverCfg map[string]any,
	kubeletArgs []string, cpButane, wkButane string, files []caprke2File,
) []map[string]any {
	c := s.Cloud.CAPI
	infraAPIVer := c.Infrastructure.APIVersion
	cleaning := c.Infrastructure.Metal3.AutomatedCleaningMode

	imageSpec := map[string]any{
		"url":      s.Image.ID,
		"checksum": s.Image.Checksum,
	}
	if ct := checksumType(s.Image.Checksum); ct != "" {
		imageSpec["checksumType"] = ct
	}
	formatKey := "format"
	if strings.HasSuffix(infraAPIVer, "/v1beta2") {
		formatKey = "diskFormat"
	}
	switch strings.ToLower(path.Ext(s.Image.ID)) {
	case ".qcow2":
		imageSpec[formatKey] = "qcow2"
	case ".raw", ".img":
		imageSpec[formatKey] = "raw"
	}

	m3ClusterSpec := map[string]any{
		"controlPlaneEndpoint": map[string]any{"host": s.Network.APIVIP, "port": 6443},
	}
	if strings.HasSuffix(infraAPIVer, "/v1beta2") {
		m3ClusterSpec["cloudProviderEnabled"] = false
	} else {
		m3ClusterSpec["noCloudProvider"] = true
	}
	m3Cluster := map[string]any{
		"apiVersion": infraAPIVer,
		"kind":       "Metal3Cluster",
		"metadata":   map[string]any{"name": s.Cluster.Name, "namespace": c.Namespace},
		"spec":       m3ClusterSpec,
	}

	makeM3Templates := func(roleName string, p spec.Pool) (mt map[string]any, dt map[string]any) {
		dataName := roleName + "-data"
		tplSpec := map[string]any{
			"automatedCleaningMode": cleaning,
			"dataTemplate":          map[string]any{"name": dataName},
			"image":                 maps.Clone(imageSpec),
		}
		if p.HostSelector != nil && len(p.HostSelector.MatchLabels) > 0 {
			tplSpec["hostSelector"] = map[string]any{"matchLabels": p.HostSelector.MatchLabels}
		}
		mt = map[string]any{
			"apiVersion": infraAPIVer,
			"kind":       "Metal3MachineTemplate",
			"metadata":   map[string]any{"name": roleName, "namespace": c.Namespace},
			"spec":       map[string]any{"template": map[string]any{"spec": tplSpec}},
		}
		dt = map[string]any{
			"apiVersion": infraAPIVer,
			"kind":       "Metal3DataTemplate",
			"metadata":   map[string]any{"name": dataName, "namespace": c.Namespace},
			"spec": map[string]any{
				"clusterName": s.Cluster.Name,
				"metaData": map[string]any{
					"objectNames": []map[string]string{
						{"key": "name", "object": "machine"},
						{"key": "local-hostname", "object": "machine"},
						{"key": "local_hostname", "object": "machine"},
					},
				},
			},
		}
		return mt, dt
	}

	cpMTName := s.Cluster.Name + "-control-plane"
	cpMT, cpDT := makeM3Templates(cpMTName, s.ControlPlane)
	docs := []map[string]any{
		clusterObject(s, "Metal3Cluster"),
		m3Cluster,
		cpMT,
		cpDT,
		rke2ControlPlaneObject(s, "Metal3MachineTemplate", cpMTName, rke2Ver, airGapped, serverCfg, kubeletArgs, cpButane, files, "control-plane-endpoint"),
	}

	for _, pool := range s.Pools {
		if pool.Count == 0 {
			continue
		}
		wkMTName := fmt.Sprintf("%s-%s", s.Cluster.Name, pool.Name)
		wkMT, wkDT := makeM3Templates(wkMTName, pool)
		docs = append(docs, wkMT, wkDT)
		docs = append(docs, workerPoolDocs(s, pool, "Metal3MachineTemplate", wkMTName, rke2Ver, airGapped, kubeletArgs, wkButane)...)
	}
	return docs
}

func buildAWSClusterDocs(s *spec.Spec, rke2Ver string, airGapped bool, serverCfg map[string]any,
	kubeletArgs []string, cpButane, wkButane string, files []caprke2File,
) []map[string]any {
	c := s.Cloud.CAPI
	awsCfg := c.Infrastructure.AWS
	infraAPIVer := c.Infrastructure.APIVersion

	awsSpec := map[string]any{
		"region": s.Cloud.Region,
		"identityRef": map[string]any{
			"kind": awsCfg.IdentityKind,
			"name": awsCfg.IdentityName,
		},
		"network": map[string]any{
			"vpc": map[string]any{"cidrBlock": s.Network.VPCCIDR},
		},
		"controlPlaneLoadBalancer": map[string]any{
			"loadBalancerType":    "nlb",
			"healthCheckProtocol": "HTTPS",
		},
	}
	if awsCfg.SSHKeyName != "" {
		awsSpec["sshKeyName"] = awsCfg.SSHKeyName
	}
	if len(s.Tags) > 0 {
		awsSpec["additionalTags"] = s.Tags
	}
	if awsCfg.S3Bucket != "" {
		awsSpec["s3Bucket"] = map[string]any{
			"name":                           awsCfg.S3Bucket,
			"controlPlaneIAMInstanceProfile": awsCfg.ControlPlaneIAMInstanceProfile,
			"nodesIAMInstanceProfiles":       []string{awsCfg.NodeIAMInstanceProfile},
		}
	}

	awsCluster := map[string]any{
		"apiVersion": infraAPIVer,
		"kind":       "AWSCluster",
		"metadata":   map[string]any{"name": s.Cluster.Name, "namespace": c.Namespace},
		"spec":       awsSpec,
	}

	makeAWSMT := func(name, instanceType string, diskGB int, iamProfile string) map[string]any {
		tplSpec := map[string]any{
			"instanceType":       instanceType,
			"iamInstanceProfile": iamProfile,
			"ami":                map[string]any{"id": s.Image.ID},
			"rootVolume":         map[string]any{"size": diskGB},
			"ignition": map[string]any{
				"version":     "3.4",
				"storageType": awsCfg.IgnitionStorageType,
			},
		}
		if awsCfg.SSHKeyName != "" {
			tplSpec["sshKeyName"] = awsCfg.SSHKeyName
		}
		return map[string]any{
			"apiVersion": infraAPIVer,
			"kind":       "AWSMachineTemplate",
			"metadata":   map[string]any{"name": name, "namespace": c.Namespace},
			"spec":       map[string]any{"template": map[string]any{"spec": tplSpec}},
		}
	}

	cpMTName := s.Cluster.Name + "-control-plane"
	docs := []map[string]any{
		clusterObject(s, "AWSCluster"),
		awsCluster,
		makeAWSMT(cpMTName, s.ControlPlane.InstanceType, s.ControlPlane.DiskSizeGB, awsCfg.ControlPlaneIAMInstanceProfile),
		rke2ControlPlaneObject(s, "AWSMachineTemplate", cpMTName, rke2Ver, airGapped, serverCfg, kubeletArgs, cpButane, files, "internal-only-ips"),
	}

	for _, pool := range s.Pools {
		if pool.Count == 0 {
			continue
		}
		wkMTName := fmt.Sprintf("%s-%s", s.Cluster.Name, pool.Name)
		docs = append(docs, makeAWSMT(wkMTName, pool.InstanceType, pool.DiskSizeGB, awsCfg.NodeIAMInstanceProfile))
		docs = append(docs, workerPoolDocs(s, pool, "AWSMachineTemplate", wkMTName, rke2Ver, airGapped, kubeletArgs, wkButane)...)
	}
	return docs
}

func marshalMultiDoc(docs []map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	for i, doc := range docs {
		if i > 0 {
			buf.WriteString("---\n")
		}
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(2)
		if err := enc.Encode(doc); err != nil {
			return nil, err
		}
		if err := enc.Close(); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), nil
}
