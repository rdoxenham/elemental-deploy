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

package release

import (
	"slices"
	"strings"
	"testing"

	"github.com/suse/elemental/v3/pkg/manifest/api"
	"github.com/suse/elemental/v3/pkg/manifest/api/core"
	"github.com/suse/elemental/v3/pkg/manifest/api/solution"
	"github.com/suse/elemental/v3/pkg/manifest/resolver"
)

var catalog = &Catalog{
	URI:        "oci://registry.example.com/rke2-manifest:1.37",
	Kubernetes: "v1.37.2+rke2r1",
	Charts: []Chart{
		{Name: "cert-manager", Version: "v1.20.3"},
		{Name: "elemental-lifecycle-manager", Version: "0.2.0", DependsOn: []string{"cert-manager"}},
	},
	Extensions: []Extension{{Name: "longhorn"}},
}

func TestNewestTag(t *testing.T) {
	tag, err := newestTag([]string{"latest", "1.35", "1.37", "1.36", "1.38-rc1", "sha256-abc"})
	if err != nil || tag != "1.37" {
		t.Errorf("newestTag = %q, %v", tag, err)
	}
	if _, err := newestTag([]string{"latest"}); err == nil {
		t.Error("expected an error without version tags")
	}
}

func TestGenerateRoundTrip(t *testing.T) {
	for name, enable := range map[string][]string{
		"nothing":         nil,
		"chart":           {"cert-manager"},
		"chart+extension": {"elemental-lifecycle-manager", "longhorn"},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := catalog.Generate(enable)
			if err != nil {
				t.Fatal(err)
			}
			sel, err := ParseSelection([]byte(out))
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if sel.ManifestURI != catalog.URI || !sel.Kubernetes {
				t.Errorf("unexpected selection %+v", sel)
			}
			got := append(append([]string{}, sel.Charts...), sel.Extensions...)
			slices.Sort(got)
			want := append([]string{}, enable...)
			if !slices.Contains(want, LifecycleManager) {
				want = append(want, LifecycleManager) // required with Kubernetes
			}
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("enabled %v, want %v\n%s", got, want, out)
			}
			// Every component is listed, enabled or not.
			for _, n := range []string{"cert-manager", "elemental-lifecycle-manager", "longhorn"} {
				if !strings.Contains(out, n) {
					t.Errorf("%s not listed", n)
				}
			}
			if err := catalog.Check(sel); err != nil {
				t.Error(err)
			}
			// Uncommenting any listed component keeps the file valid.
			uncommented := strings.ReplaceAll(out, "    # - ", "    - ")
			if _, err := ParseSelection([]byte(uncommented)); err != nil {
				t.Errorf("uncommenting every component breaks release.yaml: %v\n%s", err, uncommented)
			}
		})
	}
}

func TestGenerateUnknown(t *testing.T) {
	_, err := catalog.Generate([]string{"rancher"})
	if err == nil || !strings.Contains(err.Error(), "charts: cert-manager, elemental-lifecycle-manager") {
		t.Errorf("expected the available components in the error, got %v", err)
	}
}

func TestLifecycleManagerRequired(t *testing.T) {
	out, err := catalog.Generate(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "    - chart: elemental-lifecycle-manager") || !strings.Contains(out, "required by Elemental") {
		t.Errorf("elemental-lifecycle-manager must be enabled and explained:\n%s", out)
	}
	err = catalog.Check(Selection{Kubernetes: true})
	if err == nil || !strings.Contains(err.Error(), "required by Elemental") {
		t.Errorf("expected the requirement to be explained, got %v", err)
	}
}

func TestCheck(t *testing.T) {
	err := catalog.Check(Selection{Charts: []string{"rancher"}, Extensions: []string{"nvidia"}})
	if err == nil || !strings.Contains(err.Error(), `chart "rancher" is not in`) ||
		!strings.Contains(err.Error(), "available: longhorn") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestParseSelectionErrors(t *testing.T) {
	for name, tc := range map[string]struct{ yaml, message string }{
		// The mistake in a hand-written release.yaml: "components:" missing.
		"missing components": {"manifestURI: oci://x:1\n  kubernetes: {}\n  helm:\n    - chart: a\n", "It should look like"},
		"misplaced key":      {"manifestURI: oci://x:1\nhelm:\n  - chart: a\n", "field helm not found"},
		"no manifest":        {"components:\n  kubernetes: {}\n", "no manifestURI"},
		"empty":              {"", "no manifestURI"},
		// An entry uncommented below "helm: []".
		"entry after empty list": {"manifestURI: oci://x:1\ncomponents:\n  helm: []\n    # - chart: a\n    - chart: b\n", `remove the "[]"`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseSelection([]byte(tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Errorf("expected %q, got %v", tc.message, err)
			}
		})
	}
}

func TestCatalogOfSolution(t *testing.T) {
	rm := &resolver.ResolvedManifest{
		CorePlatform: &core.ReleaseManifest{
			Components: core.Components{
				Kubernetes: &core.Kubernetes{Version: "v1.37.2+rke2r1"},
				Helm:       &api.Helm{Charts: []*api.HelmChart{{Chart: "cert-manager", Version: "v1.20.3"}}},
			},
		},
		SolutionExtension: &solution.ReleaseManifest{
			Components: solution.Components{
				Helm: &api.Helm{Charts: []*api.HelmChart{
					{Chart: "cert-manager", Version: "v1.21.3"},
					{Chart: "longhorn", Version: "1.12.1", DependsOn: []api.HelmChartDependency{{Name: "longhorn", Type: "sysext"}}},
				}},
				Systemd: api.Systemd{Extensions: []api.SystemdExtension{{Name: "longhorn"}}},
			},
		},
	}
	c := catalogOf("oci://example.com/solution:1.0", rm)
	if len(c.Charts) != 2 {
		t.Fatalf("a solution chart must replace the core chart of the same name: %+v", c.Charts)
	}
	if c.Charts[0].Version != "v1.21.3" || !c.Charts[0].Solution {
		t.Errorf("the solution's cert-manager must win: %+v", c.Charts[0])
	}
	if strings.Join(c.Charts[1].DependsOn, ",") != "longhorn (extension)" {
		t.Errorf("extension dependencies must be labelled: %v", c.Charts[1].DependsOn)
	}
}
