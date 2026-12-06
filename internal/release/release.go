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

// Package release reads what a release manifest offers and writes and checks the
// release.yaml that selects from it.
package release

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/Masterminds/semver/v3"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"go.yaml.in/yaml/v3"

	"github.com/suse/elemental/v3/pkg/extractor"
	"github.com/suse/elemental/v3/pkg/log"
	"github.com/suse/elemental/v3/pkg/manifest/api"
	"github.com/suse/elemental/v3/pkg/manifest/resolver"
	"github.com/suse/elemental/v3/pkg/manifest/source"
	"github.com/suse/elemental/v3/pkg/sys"
	elementalversion "github.com/suse/elemental/v3/version"
)

// LifecycleManager is the chart Elemental requires whenever Kubernetes is enabled.
const LifecycleManager = "elemental-lifecycle-manager"

// Catalog is what a release offers.
type Catalog struct {
	URI        string
	Name       string
	Kubernetes string
	OS         string
	Charts     []Chart
	Extensions []Extension
}

type Chart struct {
	Name      string
	Version   string
	DependsOn []string
	// Solution is true for charts of the solution manifest, false for the core platform.
	Solution bool
}

type Extension struct {
	Name     string
	Required bool
}

// Selection is what a release.yaml enables.
type Selection struct {
	ManifestURI string
	Kubernetes  bool
	Charts      []string
	Extensions  []string
}

// ResolveURI turns a reference such as registry.suse.com/elemental/rke2/rke2-manifest into
// an oci:// URI. Without a tag, the highest version tag of the repository is used.
func ResolveURI(ctx context.Context, ref string) (string, error) {
	if strings.HasPrefix(ref, "file://") {
		return ref, nil
	}
	ref = strings.TrimPrefix(ref, "oci://")

	if r, err := name.ParseReference(ref, name.StrictValidation); err == nil {
		return "oci://" + r.String(), nil
	}
	repo, err := name.NewRepository(ref)
	if err != nil {
		return "", fmt.Errorf("invalid release manifest reference %q: %w", ref, err)
	}
	tags, err := remote.List(repo, remote.WithContext(ctx), remote.WithAuthFromKeychain(authn.DefaultKeychain))
	if err != nil {
		return "", fmt.Errorf("listing the tags of %s: %w", repo, err)
	}
	tag, err := newestTag(tags)
	if err != nil {
		return "", fmt.Errorf("%s: %w", repo, err)
	}
	return fmt.Sprintf("oci://%s:%s", repo, tag), nil
}

// newestTag returns the highest release version among tags, ignoring pre-releases and
// tags that are not versions (e.g. "latest").
func newestTag(tags []string) (string, error) {
	var best *semver.Version
	var bestTag string
	for _, t := range tags {
		v, err := semver.NewVersion(t)
		if err != nil || v.Prerelease() != "" {
			continue
		}
		if best == nil || v.GreaterThan(best) {
			best, bestTag = v, t
		}
	}
	if best == nil {
		return "", errors.New("no version tag found, give one explicitly (<repository>:<tag>)")
	}
	return bestTag, nil
}

// Fetch reads the release manifest at uri (oci:// or file://) and what it offers. It fails
// if this binary's Elemental version cannot render the release.
func Fetch(ctx context.Context, uri string) (*Catalog, error) {
	store, err := os.MkdirTemp("", "elemental-deploy-manifest-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(store) }()

	logger := log.New(log.WithDiscardAll())
	s, err := sys.NewSystem(sys.WithLogger(logger))
	if err != nil {
		return nil, err
	}
	patterns := []string{"release_manifest*.yaml", filepath.Join("etc", "release-manifest", "release_manifest*.yaml")}
	extr, err := extractor.New(s, patterns, extractor.WithStore(store))
	if err != nil {
		return nil, err
	}

	rm, err := resolver.New(source.NewReader(extr)).Resolve(uri)
	if err != nil {
		return nil, fmt.Errorf("reading release manifest %s: %w", uri, err)
	}
	if err := rm.CheckElementalVersion(logger, elementalversion.Version()); err != nil {
		return nil, fmt.Errorf("release %s: %w", uri, err)
	}
	return catalogOf(uri, rm), nil
}

func catalogOf(uri string, rm *resolver.ResolvedManifest) *Catalog {
	c := &Catalog{URI: uri}
	addCharts := func(h *api.Helm, solution bool) {
		if h == nil {
			return
		}
		for _, ch := range h.Charts {
			var deps []string
			for _, d := range ch.DependsOn {
				name := d.Name
				if d.Type == "sysext" {
					name += " (extension)"
				}
				deps = append(deps, name)
			}
			chart := Chart{Name: ch.Chart, Version: ch.Version, DependsOn: deps, Solution: solution}
			// A solution chart replaces the core platform's chart of the same name.
			if i := slices.IndexFunc(c.Charts, func(e Chart) bool { return e.Name == ch.Chart }); i >= 0 {
				c.Charts[i] = chart
				continue
			}
			c.Charts = append(c.Charts, chart)
		}
	}
	addExtensions := func(sd api.Systemd) {
		for _, e := range sd.Extensions {
			c.Extensions = append(c.Extensions, Extension{Name: e.Name, Required: e.Required})
		}
	}

	if core := rm.CorePlatform; core != nil {
		if core.Metadata != nil {
			c.Name = core.Metadata.Name
		}
		comps := core.Components
		if comps.Kubernetes != nil {
			c.Kubernetes = comps.Kubernetes.Version
		}
		if comps.OperatingSystem != nil {
			c.OS = comps.OperatingSystem.Image.Base
		}
		addCharts(comps.Helm, false)
		addExtensions(comps.Systemd)
	}
	if sol := rm.SolutionExtension; sol != nil {
		if sol.Metadata != nil && sol.Metadata.Name != "" {
			c.Name = sol.Metadata.Name
		}
		addCharts(sol.Components.Helm, true)
		addExtensions(sol.Components.Systemd)
	}
	return c
}

func (c *Catalog) chart(name string) (Chart, bool) {
	for _, ch := range c.Charts {
		if ch.Name == name {
			return ch, true
		}
	}
	return Chart{}, false
}

func (c *Catalog) hasExtension(name string) bool {
	return slices.ContainsFunc(c.Extensions, func(e Extension) bool { return e.Name == name })
}

// Check reports what sel enables that the release does not offer.
func (c *Catalog) Check(sel Selection) error {
	var errs []error
	if sel.Kubernetes && c.Kubernetes == "" {
		errs = append(errs, fmt.Errorf("kubernetes is enabled, but %s has no Kubernetes", c.URI))
	}
	if sel.Kubernetes && c.Kubernetes != "" && !slices.Contains(sel.Charts, LifecycleManager) {
		errs = append(errs, fmt.Errorf("chart %q is required by Elemental when Kubernetes is enabled: uncomment it", LifecycleManager))
	}
	for _, ch := range sel.Charts {
		if _, ok := c.chart(ch); !ok {
			errs = append(errs, fmt.Errorf("chart %q is not in %s; available: %s", ch, c.URI, c.chartNames()))
		}
	}
	for _, e := range sel.Extensions {
		if !c.hasExtension(e) {
			errs = append(errs, fmt.Errorf("systemd extension %q is not in %s; available: %s", e, c.URI, c.extensionNames()))
		}
	}
	return errors.Join(errs...)
}

func (c *Catalog) chartNames() string {
	var names []string
	for _, ch := range c.Charts {
		names = append(names, ch.Name)
	}
	return list(names)
}

func (c *Catalog) extensionNames() string {
	var names []string
	for _, e := range c.Extensions {
		names = append(names, e.Name)
	}
	return list(names)
}

func list(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// Generate writes a release.yaml with Kubernetes (if the release has it) and the given
// charts and systemd extensions enabled, and every other one listed commented out.
func (c *Catalog) Generate(enable []string) (string, error) {
	enabled := map[string]bool{}
	_, hasLCM := c.chart(LifecycleManager)
	required := c.Kubernetes != "" && hasLCM
	if required {
		enabled[LifecycleManager] = true
	}
	var unknown []string
	for _, n := range enable {
		_, isChart := c.chart(n)
		if !isChart && !c.hasExtension(n) {
			unknown = append(unknown, n)
		}
		enabled[n] = true
	}
	if len(unknown) > 0 {
		return "", fmt.Errorf("%s not in %s; charts: %s; systemd extensions: %s",
			strings.Join(unknown, ", "), c.URI, c.chartNames(), c.extensionNames())
	}

	var b strings.Builder
	fmt.Fprintf(&b, "# %s", c.URI)
	if c.Kubernetes != "" {
		fmt.Fprintf(&b, ": Kubernetes %s", c.Kubernetes)
	}
	b.WriteString("\n# Enable a component by uncommenting it. Charts and extensions it depends on are enabled\n" +
		"# automatically. Helm values go in kubernetes/helm/values/<file> (valuesFile: <file>).\n")
	fmt.Fprintf(&b, "manifestURI: %s\ncomponents:\n", c.URI)
	if c.Kubernetes != "" {
		b.WriteString("  kubernetes: {}\n")
	}

	line := func(on bool, entry, comment string) {
		// Comments line up whether the entry is enabled or not.
		if on {
			fmt.Fprintf(&b, "    - %-42s # %s\n", entry, comment)
		} else {
			fmt.Fprintf(&b, "    # - %-40s # %s\n", entry, comment)
		}
	}
	if len(c.Charts) > 0 {
		b.WriteString("  helm:\n")
		for _, ch := range c.Charts {
			comment := ch.Version
			if required && ch.Name == LifecycleManager {
				comment += ", required by Elemental"
			}
			if len(ch.DependsOn) > 0 {
				comment += ", needs " + strings.Join(ch.DependsOn, ", ")
			}
			line(enabled[ch.Name], "chart: "+ch.Name, comment)
		}
	}
	if len(c.Extensions) > 0 {
		b.WriteString("  systemd:\n")
		for _, e := range c.Extensions {
			comment := "systemd extension"
			if e.Required {
				comment += ", always installed"
			}
			line(enabled[e.Name], "extension: "+e.Name, comment)
		}
	}

	out := b.String()
	// The generated file must parse to the intended selection.
	if _, err := ParseSelection([]byte(out)); err != nil {
		return "", fmt.Errorf("generated an invalid release.yaml: %w", err)
	}
	return out, nil
}

func (c *Catalog) chartList() []string {
	var n []string
	for _, ch := range c.Charts {
		n = append(n, ch.Name)
	}
	return n
}

func (c *Catalog) extensionList() []string {
	var n []string
	for _, e := range c.Extensions {
		n = append(n, e.Name)
	}
	return n
}

// emptyListRe finds "helm: []" or "systemd: []" followed by a list entry.
var emptyListRe = regexp.MustCompile(`(?m)^\s*(helm|systemd):\s*\[\]\s*(#.*)?\n(\s*#.*\n)*\s*- `)

const exampleReleaseYAML = `manifestURI: oci://registry.example.com/release-manifest:1.0
components:
  kubernetes: {}
  helm:
    - chart: cert-manager
  systemd:
    - extension: longhorn`

// ParseSelection reads what a release.yaml enables, with a reminder of the expected shape
// when it does not parse.
func ParseSelection(data []byte) (Selection, error) {
	var r struct {
		ManifestURI string `yaml:"manifestURI"`
		Components  struct {
			Kubernetes *struct{} `yaml:"kubernetes"`
			Helm       []struct {
				Chart       string `yaml:"chart"`
				ValuesFile  string `yaml:"valuesFile"`
				Credentials any    `yaml:"credentials"`
			} `yaml:"helm"`
			Systemd []struct {
				Extension string `yaml:"extension"`
			} `yaml:"systemd"`
		} `yaml:"components"`
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	// Strict, unlike Elemental, to catch misplaced keys (e.g. a missing "components:").
	if err := dec.Decode(&r); err != nil && !errors.Is(err, io.EOF) {
		if emptyListRe.Match(data) {
			return Selection{}, fmt.Errorf("parsing release.yaml: %w\n\"helm: []\" or \"systemd: []\" is an empty list: "+
				"remove the \"[]\" when adding entries below it", err)
		}
		return Selection{}, fmt.Errorf("parsing release.yaml: %w\nIt should look like:\n%s", err, exampleReleaseYAML)
	}
	if r.ManifestURI == "" {
		return Selection{}, fmt.Errorf("release.yaml has no manifestURI. It should look like:\n%s", exampleReleaseYAML)
	}

	sel := Selection{ManifestURI: r.ManifestURI, Kubernetes: r.Components.Kubernetes != nil}
	for _, h := range r.Components.Helm {
		sel.Charts = append(sel.Charts, h.Chart)
	}
	for _, e := range r.Components.Systemd {
		sel.Extensions = append(sel.Extensions, e.Extension)
	}
	return sel, nil
}
