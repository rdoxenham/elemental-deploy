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

// Package configdir reads an Elemental configuration directory into memory and adds what
// only the deployment knows: the cluster's endpoints and its token. The user's files on
// disk are never modified.
package configdir

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/suse/elemental-deploy/internal/spec"
)

const (
	ReleasePath = "release.yaml"
	ClusterPath = "kubernetes/cluster.yaml"
	ServerPath  = "kubernetes/config/server.yaml"
	InstallPath = "install.yaml"
	ButanePath  = "butane.yaml"
	// HelmValuesDir holds the values files charts reference with valuesFile.
	HelmValuesDir = "kubernetes/helm/values"
	// ManifestsDir holds the manifests applied to the cluster.
	ManifestsDir = "kubernetes/manifests"
)

// minimalInstall is all of install.yaml a rendered configuration uses: Elemental reads the
// configuration schema version from it. Everything else in it is built into the image.
const minimalInstall = "schema: v0\n"

// Variables set by the deployment, usable as ${NAME} in any file of the configuration
// directory, e.g. a Helm values file setting an ingress hostname.
const (
	VarClusterName = "ELEMENTAL_DEPLOY_CLUSTER_NAME"
	VarAPIHost     = "ELEMENTAL_DEPLOY_API_HOST"
	VarIngressHost = "ELEMENTAL_DEPLOY_INGRESS_HOST"
)

var varRe = regexp.MustCompile(`\$\{ELEMENTAL_DEPLOY_[A-Z0-9_]*\}`)

// Endpoints are the addresses the infrastructure provides to the cluster.
type Endpoints struct {
	// APIVIP is the private address nodes join and reach the Kubernetes API on
	// (cluster.yaml network.apiVIP, provided by a load balancer: apiVIPMode external).
	APIVIP string
	// APIHost is the name of APIVIP (cluster.yaml network.apiHost).
	APIHost string
	// PublicAPIHost reaches the Kubernetes API from outside, e.g. for kubectl. It is added
	// to the server certificate.
	PublicAPIHost string
	// IngressHost reaches the ingress controller from outside.
	IngressHost string
	// APIVIPMode is "external" (default: a load balancer of the platform holds APIVIP) or
	// "managed" (Elemental's MetalLB holds it).
	APIVIPMode string
	// WildcardIngress is set when any name prefixed to IngressHost resolves to the ingress
	// too (e.g. sslip.io names), so services can have names of their own.
	WildcardIngress bool
}

// ServiceHost is the hostname of a service behind the ingress: <service>-<IngressHost>
// (e.g. rancher-192.168.150.11.sslip.io) when the ingress host takes prefixes, else the
// ingress host itself.
func (e Endpoints) ServiceHost(service string) string {
	if e.WildcardIngress {
		return service + "-" + e.IngressHost
	}
	return e.IngressHost
}

// Load reads every regular file of dir, keyed by its slash-separated relative path.
// deploy.yaml and hidden files and directories (e.g. .git) are skipped.
func Load(dir string) (map[string]string, error) {
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() || rel == spec.FileName {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s: only regular files are supported", rel)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files[rel] = string(data)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("reading configuration directory: %w", err)
	}
	if _, ok := files[ReleasePath]; !ok {
		return nil, fmt.Errorf("%s has no %s: is it an Elemental configuration directory?", dir, ReleasePath)
	}
	return files, nil
}

// ManifestURI returns the release manifest the configuration is built from.
func ManifestURI(files map[string]string) (string, error) {
	var r struct {
		ManifestURI string `yaml:"manifestURI"`
	}
	if err := yaml.Unmarshal([]byte(files[ReleasePath]), &r); err != nil {
		return "", fmt.Errorf("parsing %s: %w", ReleasePath, err)
	}
	if r.ManifestURI == "" {
		return "", fmt.Errorf("%s has no manifestURI", ReleasePath)
	}
	return r.ManifestURI, nil
}

// Values are what the deployment adds to the configuration.
type Values struct {
	ClusterName string
	Endpoints   Endpoints
	// Token is the cluster token, used unless server.yaml sets one.
	Token string
	// ServerDefaults are RKE2 server settings used unless server.yaml sets them.
	ServerDefaults map[string]any
	// Files are added unless the configuration has a file at the same path, e.g. the
	// platform's ingress manifests.
	Files map[string]string
	// ChartValues are Helm values per chart, used for the keys the chart's values file
	// does not set. Only charts enabled in release.yaml are affected.
	ChartValues map[string]map[string]any
}

// Prepared is the configuration to render.
type Prepared struct {
	Files map[string]string
	// Defaulted lists, per chart, the ChartValues keys that were used because the
	// configuration did not set them.
	Defaulted map[string][]string
}

// Prepare returns a copy of files with the deployment's values added:
//   - ${ELEMENTAL_DEPLOY_*} variables are substituted in every file;
//   - a minimal install.yaml is added if there is none;
//   - cluster.yaml gets the network section, which the user must leave out;
//   - server.yaml gets the public API host as a TLS SAN, and the token and server defaults
//     it does not set;
//   - platform files are added and enabled charts get default values.
//
// Nodes come from deploy.yaml, so cluster.yaml must not list any either.
func Prepare(files map[string]string, v Values) (*Prepared, error) {
	ep := v.Endpoints
	vars := map[string]string{
		VarClusterName: v.ClusterName,
		VarAPIHost:     ep.PublicAPIHost,
		VarIngressHost: ep.IngressHost,
	}
	out, err := substitute(files, vars)
	if err != nil {
		return nil, err
	}

	if _, ok := out[InstallPath]; !ok {
		out[InstallPath] = minimalInstall
	}
	for path, contents := range v.Files {
		if _, ok := out[path]; !ok {
			out[path] = contents
		}
	}
	if err := setNetwork(out, ep); err != nil {
		return nil, err
	}
	if err := setServerConfig(out, ep, v.Token, v.ServerDefaults); err != nil {
		return nil, err
	}
	defaulted, err := setChartValues(out, v.ChartValues)
	if err != nil {
		return nil, err
	}
	return &Prepared{Files: out, Defaulted: defaulted}, nil
}

// ServerSetting returns an RKE2 server setting of the configuration, if set.
func ServerSetting(files map[string]string, key string) (any, bool, error) {
	server, err := yamlMap(files, ServerPath)
	if err != nil {
		return nil, false, err
	}
	v, ok := server[key]
	return v, ok, nil
}

// ChartValue returns a top-level value of the values file a chart enabled in release.yaml
// references, with the deployment's variables substituted ("" if unset).
func ChartValue(files map[string]string, chart, key, clusterName string, ep Endpoints) (string, error) {
	rel, err := yamlMap(files, ReleasePath)
	if err != nil {
		return "", err
	}
	components, _ := rel["components"].(map[string]any)
	charts, _ := components["helm"].([]any)
	for _, c := range charts {
		entry, _ := c.(map[string]any)
		if name, _ := entry["chart"].(string); name != chart {
			continue
		}
		valuesFile, _ := entry["valuesFile"].(string)
		if valuesFile == "" {
			return "", nil
		}
		path := HelmValuesDir + "/" + valuesFile
		substituted, err := substitute(map[string]string{path: files[path]}, map[string]string{
			VarClusterName: clusterName, VarAPIHost: ep.PublicAPIHost, VarIngressHost: ep.IngressHost,
		})
		if err != nil {
			return "", err
		}
		values, err := yamlMap(substituted, path)
		if err != nil {
			return "", err
		}
		v, _ := values[key].(string)
		return v, nil
	}
	return "", nil
}

// IgnoredInstallSettings lists the install.yaml settings a deployment does not apply:
// they are built into the prebuilt image (disk, bootloader, kernel command line, crypto
// policy).
func IgnoredInstallSettings(files map[string]string) ([]string, error) {
	data, ok := files[InstallPath]
	if !ok {
		return nil, nil
	}
	m := map[string]any{}
	if err := yaml.Unmarshal([]byte(data), &m); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", InstallPath, err)
	}
	var keys []string
	for k := range m {
		if k != "schema" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys, nil
}

func substitute(files map[string]string, vars map[string]string) (map[string]string, error) {
	out := make(map[string]string, len(files))
	var unknown []string
	for path, contents := range files {
		out[path] = varRe.ReplaceAllStringFunc(contents, func(ref string) string {
			name := ref[2 : len(ref)-1]
			if v, ok := vars[name]; ok {
				return v
			}
			unknown = append(unknown, fmt.Sprintf("%s in %s", ref, path))
			return ref
		})
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		names := make([]string, 0, len(vars))
		for n := range vars {
			names = append(names, n)
		}
		sort.Strings(names)
		return nil, fmt.Errorf("unknown variables: %s (known: %s)", strings.Join(unknown, ", "), strings.Join(names, ", "))
	}
	return out, nil
}

func setNetwork(files map[string]string, ep Endpoints) error {
	cluster, err := yamlMap(files, ClusterPath)
	if err != nil {
		return err
	}
	var errs []error
	if _, ok := cluster["network"]; ok {
		errs = append(errs, fmt.Errorf("%s: remove the network section, the deployment sets it", ClusterPath))
	}
	if _, ok := cluster["nodes"]; ok {
		errs = append(errs, fmt.Errorf("%s: remove the nodes, they come from %s", ClusterPath, spec.FileName))
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}

	mode := ep.APIVIPMode
	if mode == "" {
		mode = "external"
	}
	cluster["network"] = map[string]any{
		"apiHost":    ep.APIHost,
		"apiVIP":     ep.APIVIP,
		"apiVIPMode": mode,
	}
	return setYAML(files, ClusterPath, cluster)
}

func setServerConfig(files map[string]string, ep Endpoints, token string, defaults map[string]any) error {
	server, err := yamlMap(files, ServerPath)
	if err != nil {
		return err
	}
	if _, ok := server["token"]; !ok {
		server["token"] = token
	}
	for k, v := range defaults {
		if _, ok := server[k]; !ok {
			server[k] = v
		}
	}
	if ep.PublicAPIHost != "" {
		// Elemental appends apiHost and apiVIP to this list.
		switch sans := server["tls-san"].(type) {
		case nil:
			server["tls-san"] = []any{ep.PublicAPIHost}
		case []any:
			server["tls-san"] = append(sans, ep.PublicAPIHost)
		case string:
			server["tls-san"] = []any{sans, ep.PublicAPIHost}
		default:
			return fmt.Errorf("%s: tls-san must be a list", ServerPath)
		}
	}
	return setYAML(files, ServerPath, server)
}

// setChartValues gives each chart of values that release.yaml enables a values file (the
// one it references, else kubernetes/helm/values/<chart>.yaml) with the keys it lacks.
// Charts only enabled as another chart's dependency are not affected.
func setChartValues(files map[string]string, values map[string]map[string]any) (map[string][]string, error) {
	defaulted := map[string][]string{}
	if len(values) == 0 {
		return defaulted, nil
	}
	rel, err := yamlMap(files, ReleasePath)
	if err != nil {
		return nil, err
	}
	components, _ := rel["components"].(map[string]any)
	charts, _ := components["helm"].([]any)
	changed := false
	for _, c := range charts {
		entry, ok := c.(map[string]any)
		if !ok {
			continue
		}
		name, _ := entry["chart"].(string)
		defaults, ok := values[name]
		if !ok {
			continue
		}
		valuesFile, _ := entry["valuesFile"].(string)
		if valuesFile == "" {
			valuesFile = name + ".yaml"
			entry["valuesFile"] = valuesFile
			changed = true
		}
		path := HelmValuesDir + "/" + valuesFile
		current, err := yamlMap(files, path)
		if err != nil {
			return nil, err
		}
		var keys []string
		for k, v := range defaults {
			if _, ok := current[k]; !ok {
				current[k] = v
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		if len(keys) > 0 {
			defaulted[name] = keys
		}
		if err := setYAML(files, path, current); err != nil {
			return nil, err
		}
	}
	if changed {
		if err := setYAML(files, ReleasePath, rel); err != nil {
			return nil, err
		}
	}
	return defaulted, nil
}

func yamlMap(files map[string]string, path string) (map[string]any, error) {
	m := map[string]any{}
	if err := yaml.Unmarshal([]byte(files[path]), &m); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	return m, nil
}

func setYAML(files map[string]string, path string, m map[string]any) error {
	data, err := yaml.Marshal(m)
	if err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	files[path] = string(data)
	return nil
}
