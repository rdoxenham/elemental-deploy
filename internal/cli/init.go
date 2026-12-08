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

package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"text/template"

	"github.com/urfave/cli/v3"
	"go.yaml.in/yaml/v3"

	"github.com/suse/elemental-deploy/internal/configdir"
	"github.com/suse/elemental-deploy/internal/images"
	"github.com/suse/elemental-deploy/internal/providers"
	"github.com/suse/elemental-deploy/internal/release"
	"github.com/suse/elemental-deploy/internal/spec"
)

func initCommand() *cli.Command {
	return &cli.Command{
		Name:  "init",
		Usage: "Create a cluster configuration from a release",
		UsageText: Name + ` init --provider aws --release <manifest> [options] DIR

   ` + Name + ` init --provider aws --release registry.suse.com/elemental/rke2/rke2-manifest \
       --control-planes 3 --pool worker=2:m7g.xlarge --enable elemental-lifecycle-manager \
       --butane my-butane.yaml --allow-from 203.0.113.0/24 mycluster`,
		Description: "Writes release.yaml (every chart and systemd extension of the release listed, the --enable'd " +
			"ones enabled), " + spec.FileName + " (where the cluster runs and how big it is) and, with --butane, " +
			"butane.yaml. Edit them afterwards to change anything.\n\n" +
			"Without --release, DIR must already be an Elemental configuration directory and only " +
			spec.FileName + " is written.",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "provider", Usage: "Provider: " + strings.Join(providers.Names(), ", "), Required: true},
			&cli.StringFlag{Name: "release", Usage: "Release manifest, e.g. registry.suse.com/elemental/rke2/rke2-manifest[:tag] (default tag: the newest version)"},
			&cli.StringSliceFlag{Name: "enable", Usage: "Chart or systemd extension of the release to enable (repeatable)"},
			&cli.StringFlag{Name: "name", Usage: "Cluster name (default: the directory name)"},
			&cli.StringFlag{Name: "region", Usage: "Region (aws: default $AWS_REGION, $AWS_DEFAULT_REGION; gcp: default $CLOUDSDK_COMPUTE_REGION; oci: default $OCI_CLI_REGION)"},
			&cli.StringFlag{Name: "project", Usage: "Google Cloud project ID (gcp; default: $CLOUDSDK_CORE_PROJECT, $GOOGLE_CLOUD_PROJECT)"},
			&cli.StringFlag{Name: "compartment", Usage: "Compartment OCID (oci; default: $OCI_COMPARTMENT_ID)"},
			&cli.StringFlag{Name: "metal3-kubeconfig", Usage: "Kubeconfig of the Metal3 management cluster (metal3; default: ~/.kube/config)"},
			&cli.StringFlag{Name: "metal3-namespace", Usage: "Namespace of the BareMetalHosts (metal3; default: default)"},
			&cli.StringFlag{Name: "nico-endpoint", Usage: "NICo REST API URL, e.g. https://nico.example.com (nico)"},
			&cli.StringFlag{Name: "nico-org", Usage: "NICo organization of the tenant (nico)"},
			&cli.StringFlag{Name: "nico-vpc", Usage: "ID of the NICo VPC of the instances (nico)"},
			&cli.StringFlag{Name: "nico-cluster-config-url", Usage: "Directory accepting PUT for the cluster configuration, when it does not fit NICo's 32 KiB of user data (nico)"},
			&cli.StringFlag{Name: "capi-infra", Usage: "CAPI infrastructure provider: metal3 or aws (capi; default: metal3)", Value: "metal3"},
			&cli.StringFlag{Name: "capi-kubeconfig", Usage: "Kubeconfig of the Rancher 2.16 / CAPI management cluster (capi; default: ~/.kube/config)"},
			&cli.StringFlag{Name: "capi-namespace", Usage: "Namespace on the management cluster (capi; default: fleet-default)"},
			&cli.StringSliceFlag{Name: "control-plane-hosts", Usage: "Control-plane machines: BareMetalHosts (metal3) or NICo machine IDs (nico); comma-separated or repeated"},
			&cli.StringFlag{Name: "control-plane-selector", Usage: "Pick --control-planes enrolled hosts by label, e.g. cluster-role=control-plane (metal3)"},
			&cli.StringFlag{Name: "api-vip", Usage: "Kubernetes API address on the nodes' network (metal3, nico)"},
			&cli.StringFlag{Name: "ingress-vip", Usage: "Ingress address on the nodes' network (metal3, nico)"},
			&cli.StringFlag{Name: "image-id", Usage: "Prebuilt image: an AMI ID, an image name or OCID, volume:<name>, a URL (metal3), an operating system ID (nico)"},
			&cli.StringFlag{Name: "image-checksum", Usage: "SHA-256 of the image at --image-id (metal3)"},
			&cli.StringFlag{Name: "libvirt-uri", Usage: "libvirt host (libvirt provider), e.g. qemu+ssh://root@host.example.com/system"},
			&cli.IntFlag{Name: "control-planes", Usage: "Control-plane nodes: 1, 3 or 5", Value: 1},
			&cli.StringFlag{Name: "control-plane-type", Usage: "Control-plane instance type (default: the provider's; libvirt: <vcpus>x<memory GiB>)"},
			&cli.StringSliceFlag{Name: "pool", Usage: "Agent pool as <name>=<count>:<instance type>; <name>=<host>,<host> (metal3: BareMetalHosts, nico: machine IDs); on metal3 also <name>=<count>:<label>=<value> (repeatable)"},
			&cli.StringFlag{Name: "image-mode", Usage: "prebuilt or build (default: prebuilt when an image is known for the release, else build)"},
			&cli.StringFlag{Name: "butane", Usage: "Butane file with extra configuration (users, SSH keys, files, units), copied to butane.yaml"},
			&cli.StringSliceFlag{Name: "allow-from", Usage: "CIDR allowed to reach the Kubernetes API and the ingress (repeatable; default: nobody)"},
			&cli.BoolFlag{Name: "force", Usage: "Overwrite existing files"},
			debugFlag(),
		},
		Action: runInit,
	}
}

type poolFlag struct {
	Name         string
	Count        int
	InstanceType string
	// Hosts are existing machines (metal3).
	Hosts []string
}

// Selector is the instance type of a metal3 pool, a label=value host selector, as a YAML map.
func (p poolFlag) Selector() string { return labelMap(p.InstanceType) }

var (
	poolRe = regexp.MustCompile(`^([a-z][a-z0-9]*)=(\d+):(\S+)$`)
	// Host names with at least one letter: "worker=2" is a count without its instance type.
	poolHostsRe = regexp.MustCompile(`^([a-z][a-z0-9]*)=([A-Za-z0-9][A-Za-z0-9.,_-]*[A-Za-z][A-Za-z0-9.,_-]*)$`)
)

func parsePool(v string) (poolFlag, error) {
	if m := poolRe.FindStringSubmatch(v); m != nil {
		count, _ := strconv.Atoi(m[2])
		return poolFlag{Name: m[1], Count: count, InstanceType: m[3]}, nil
	}
	if m := poolHostsRe.FindStringSubmatch(v); m != nil {
		return poolFlag{Name: m[1], Hosts: splitList([]string{m[2]})}, nil
	}
	return poolFlag{}, fmt.Errorf("invalid --pool %q: expected <name>=<count>:<instance type>, e.g. worker=2:m7g.xlarge, "+
		"or on metal3 and nico <name>=<host>,<host>", v)
}

// labelMap writes "k=v" as the YAML flow map {k: v}.
func labelMap(kv string) string {
	k, v, _ := strings.Cut(kv, "=")
	return fmt.Sprintf("{%s: %s}", k, v)
}

// splitList splits comma-separated values of repeated flags.
func splitList(values []string) []string {
	var out []string
	for _, v := range values {
		for _, item := range strings.Split(v, ",") {
			if item = strings.TrimSpace(item); item != "" {
				out = append(out, item)
			}
		}
	}
	return out
}

var invalidNameChars = regexp.MustCompile(`[^a-z0-9-]+`)

func defaultClusterName(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	name := strings.Trim(invalidNameChars.ReplaceAllString(strings.ToLower(filepath.Base(abs)), "-"), "-")
	if len(name) > 20 {
		name = strings.Trim(name[:20], "-")
	}
	return name, nil
}

// initFile is a file init writes, checked for conflicts before anything is written.
type initFile struct {
	path     string
	contents []byte
}

func runInit(ctx context.Context, cmd *cli.Command) error {
	logger := newLogger(cmd)
	if cmd.Args().Len() != 1 {
		return errors.New("expected the configuration directory (DIR) as the only argument")
	}
	dir := cmd.Args().First()
	p, err := providers.Get(cmd.String("provider"))
	if err != nil {
		return err
	}

	var files []initFile
	add := func(name string, data []byte) { files = append(files, initFile{filepath.Join(dir, name), data}) }

	// release.yaml: generated from the release, or the existing one kept.
	var catalog *release.Catalog
	if ref := cmd.String("release"); ref != "" {
		uri, err := release.ResolveURI(ctx, ref)
		if err != nil {
			return err
		}
		logger.Info("Reading release manifest %s", uri)
		if catalog, err = release.Fetch(ctx, uri); err != nil {
			return err
		}
		logger.Info("Release offers Kubernetes %s, %d Helm charts and %d systemd extensions",
			valueOr(catalog.Kubernetes, "none"), len(catalog.Charts), len(catalog.Extensions))
		// Elemental resolves file:// manifests inside the configuration directory: copy it there.
		if path, ok := strings.CutPrefix(uri, "file://"); ok {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			add(filepath.Base(path), data)
			catalog.URI = "file://./" + filepath.Base(path)
		}
		generated, err := catalog.Generate(cmd.StringSlice("enable"))
		if err != nil {
			return err
		}
		add(configdir.ReleasePath, []byte(generated))
	} else {
		if _, err := os.Stat(filepath.Join(dir, configdir.ReleasePath)); err != nil {
			return fmt.Errorf("--release is required: %s has no %s", dir, configdir.ReleasePath)
		}
		if len(cmd.StringSlice("enable")) > 0 {
			return errors.New("--enable needs --release; edit the existing release.yaml instead")
		}
	}

	// deploy.yaml
	manifestURI := ""
	if catalog != nil {
		manifestURI = catalog.URI
	} else if data, err := os.ReadFile(filepath.Join(dir, configdir.ReleasePath)); err == nil {
		manifestURI, _ = configdir.ManifestURI(map[string]string{configdir.ReleasePath: string(data)})
	}
	imageMode := cmd.String("image-mode")
	if p.Name() == "metal3" || p.Name() == "capi" {
		imageMode = spec.ImagePrebuilt // the image comes from --image-id
	}
	if imageMode == "" {
		imageMode = defaultImageMode(p.Name(), manifestURI)
		if imageMode == spec.ImageBuild {
			logger.Info("No prebuilt %s image is known for the release: image.mode build (an image is built for the cluster)", p.Name())
		} else {
			logger.Info("A prebuilt %s image is known for the release: image.mode prebuilt", p.Name())
		}
	}
	specData, err := renderSpec(cmd, p, dir, imageMode)
	if err != nil {
		return err
	}
	add(spec.FileName, specData)

	// butane.yaml
	if path := cmd.String("butane"); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var probe map[string]any
		if err := yaml.Unmarshal(data, &probe); err != nil || probe["variant"] == nil || probe["version"] == nil {
			return fmt.Errorf("%s is not a Butane config (variant and version are required): %v", path, err)
		}
		add(configdir.ButanePath, data)
	}

	if !cmd.Bool("force") {
		for _, f := range files {
			if _, err := os.Stat(f.path); err == nil {
				return fmt.Errorf("%s already exists, use --force to overwrite it", f.path)
			}
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var names []string
	for _, f := range files {
		if err := os.WriteFile(f.path, f.contents, 0o644); err != nil {
			return err
		}
		names = append(names, filepath.Base(f.path))
	}

	if enabled := cmd.StringSlice("enable"); len(enabled) > 0 {
		logger.Info("Enabled %s", strings.Join(enabled, ", "))
	}
	if len(cmd.StringSlice("allow-from")) == 0 && p.Name() != "metal3" && p.Name() != "libvirt" && p.Name() != "capi" {
		logger.Warn("No --allow-from given: nobody can reach the Kubernetes API or the ingress until " +
			"network.apiCIDRs and network.ingressCIDRs are set in " + spec.FileName)
	}
	logger.Info("Configuration written to %s: %s", dir, strings.Join(names, ", "))
	return nil
}

func valueOr(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

// defaultImageMode is prebuilt when an image is known for the release (the image catalog,
// later the release manifest), else build. It is written to deploy.yaml, so that the mode
// does not change by itself when images are published or withdrawn.
func defaultImageMode(provider, manifestURI string) string {
	if _, err := images.Resolve(provider, manifestURI, spec.Image{}); err == nil {
		return spec.ImagePrebuilt
	}
	return spec.ImageBuild
}

func renderSpec(cmd *cli.Command, p providers.Provider, dir, imageMode string) ([]byte, error) {
	name := cmd.String("name")
	if name == "" {
		var err error
		if name, err = defaultClusterName(dir); err != nil {
			return nil, err
		}
	}
	region, libvirtURI := cmd.String("region"), cmd.String("libvirt-uri")
	project, compartment := cmd.String("project"), cmd.String("compartment")
	capiInfra := cmd.String("capi-infra")

	switch p.Name() {
	case "aws":
		if region == "" {
			region = firstNonEmpty(os.Getenv("AWS_REGION"), os.Getenv("AWS_DEFAULT_REGION"))
		}
		if region == "" {
			return nil, errors.New("--region is required")
		}
	case "gcp":
		region = firstNonEmpty(region, os.Getenv("CLOUDSDK_COMPUTE_REGION"))
		project = firstNonEmpty(project, os.Getenv("CLOUDSDK_CORE_PROJECT"), os.Getenv("GOOGLE_CLOUD_PROJECT"))
		if region == "" || project == "" {
			return nil, errors.New("--region and --project are required")
		}
	case "oci":
		region = firstNonEmpty(region, os.Getenv("OCI_CLI_REGION"))
		compartment = firstNonEmpty(compartment, os.Getenv("OCI_COMPARTMENT_ID"))
		if region == "" || compartment == "" {
			return nil, errors.New("--region and --compartment are required")
		}
	case "libvirt":
		if libvirtURI == "" {
			return nil, errors.New("--libvirt-uri is required, e.g. qemu+ssh://root@host.example.com/system")
		}
	case "nico":
		var missing []string
		for _, f := range []string{"nico-endpoint", "nico-org", "nico-vpc", "api-vip", "ingress-vip", "image-id"} {
			if !cmd.IsSet(f) {
				missing = append(missing, "--"+f)
			}
		}
		if !cmd.IsSet("control-plane-type") && !cmd.IsSet("control-plane-hosts") {
			missing = append(missing, "--control-plane-type or --control-plane-hosts")
		}
		if len(missing) > 0 {
			return nil, fmt.Errorf("the nico provider needs %s", strings.Join(missing, ", "))
		}
	case "metal3":
		var missing []string
		for _, f := range []string{"api-vip", "ingress-vip", "image-id", "image-checksum"} {
			if !cmd.IsSet(f) {
				missing = append(missing, "--"+f)
			}
		}
		if !cmd.IsSet("control-plane-hosts") && !cmd.IsSet("control-plane-selector") {
			missing = append(missing, "--control-plane-hosts or --control-plane-selector")
		}
		if len(missing) > 0 {
			return nil, fmt.Errorf("the metal3 provider needs %s", strings.Join(missing, ", "))
		}
	case "capi":
		var required []string
		switch capiInfra {
		case "metal3":
			required = []string{"api-vip", "image-id", "image-checksum"}
		case "aws":
			region = firstNonEmpty(region, os.Getenv("AWS_REGION"), os.Getenv("AWS_DEFAULT_REGION"))
			if region == "" {
				required = append(required, "region")
			}
			required = append(required, "image-id")
		default:
			return nil, fmt.Errorf("unsupported --capi-infra %q (supported: metal3, aws)", capiInfra)
		}
		var missing []string
		for _, f := range required {
			if f == "region" || !cmd.IsSet(f) {
				missing = append(missing, "--"+f)
			}
		}
		if len(missing) > 0 {
			return nil, fmt.Errorf("the capi provider with --capi-infra %s needs %s", capiInfra, strings.Join(missing, ", "))
		}
	}

	var pools []poolFlag
	for _, v := range cmd.StringSlice("pool") {
		// Slice flags split at commas: worker=host-1,host-2 arrives as "worker=host-1", "host-2".
		if !strings.Contains(v, "=") && len(pools) > 0 && len(pools[len(pools)-1].Hosts) > 0 {
			pools[len(pools)-1].Hosts = append(pools[len(pools)-1].Hosts, v)
			continue
		}
		pool, err := parsePool(v)
		if err != nil {
			return nil, err
		}
		pools = append(pools, pool)
	}
	allowFrom := cmd.StringSlice("allow-from")
	for _, c := range allowFrom {
		if _, err := netip.ParsePrefix(c); err != nil {
			return nil, fmt.Errorf("invalid --allow-from %q: expected a CIDR such as 203.0.113.0/24", c)
		}
	}

	var buf bytes.Buffer
	tmpl := template.Must(template.New(spec.FileName).Funcs(template.FuncMap{"join": strings.Join}).Parse(p.SpecTemplate()))
	if err := tmpl.Execute(&buf, map[string]any{
		"Name":                 name,
		"Region":               region,
		"Project":              project,
		"Compartment":          compartment,
		"LibvirtURI":           libvirtURI,
		"ImageMode":            imageMode,
		"ControlPlanes":        cmd.Int("control-planes"),
		"ControlPlaneType":     cmd.String("control-plane-type"),
		"Pools":                pools,
		"AllowFrom":            allowFrom,
		"Metal3Kubeconfig":     cmd.String("metal3-kubeconfig"),
		"Metal3Namespace":      cmd.String("metal3-namespace"),
		"ControlPlaneHosts":    splitList(cmd.StringSlice("control-plane-hosts")),
		"ControlPlaneSelector": labelMap(cmd.String("control-plane-selector")),
		"APIVIP":               cmd.String("api-vip"),
		"IngressVIP":           cmd.String("ingress-vip"),
		"ImageID":              cmd.String("image-id"),
		"ImageChecksum":        cmd.String("image-checksum"),
		"CAPIInfra":            capiInfra,
		"CAPIKubeconfig":       cmd.String("capi-kubeconfig"),
		"CAPINamespace":        cmd.String("capi-namespace"),
		"HasCPSelector":        cmd.IsSet("control-plane-selector"),
		"NICoEndpoint":         cmd.String("nico-endpoint"),
		"NICoOrg":              cmd.String("nico-org"),
		"NICoVPC":              cmd.String("nico-vpc"),
		"NICoClusterConfigURL": cmd.String("nico-cluster-config-url"),
	}); err != nil {
		return nil, err
	}
	s, err := spec.Parse(buf.Bytes())
	if err != nil {
		return nil, err
	}
	if err := p.Validate(s); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
