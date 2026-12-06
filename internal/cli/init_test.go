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
	"reflect"
	"testing"
)

func TestParsePool(t *testing.T) {
	p, err := parsePool("gpu=2:g6.xlarge")
	if err != nil || !reflect.DeepEqual(p, poolFlag{Name: "gpu", Count: 2, InstanceType: "g6.xlarge"}) {
		t.Errorf("parsePool = %+v, %v", p, err)
	}
	p, err = parsePool("worker=lab-host-1,lab-host-2")
	if err != nil || !reflect.DeepEqual(p, poolFlag{Name: "worker", Hosts: []string{"lab-host-1", "lab-host-2"}}) {
		t.Errorf("parsePool = %+v, %v", p, err)
	}
	for _, bad := range []string{"gpu", "gpu=2", "gpu=x:g6.xlarge", "GPU=2:g6.xlarge", "=2:g6.xlarge"} {
		if _, err := parsePool(bad); err == nil {
			t.Errorf("expected an error for %q", bad)
		}
	}
}

func TestDefaultImageMode(t *testing.T) {
	// The embedded image catalog has an aws entry for this release only.
	if got := defaultImageMode("aws", "oci://registry.example.com/elemental/release-manifest:3.1"); got != "prebuilt" {
		t.Errorf("a known image must give prebuilt, got %s", got)
	}
	if got := defaultImageMode("aws", "oci://registry.suse.com/elemental/rke2/rke2-manifest:1.37.2"); got != "build" {
		t.Errorf("no known image must give build, got %s", got)
	}
	if got := defaultImageMode("libvirt", "oci://registry.example.com/elemental/release-manifest:3.1"); got != "build" {
		t.Errorf("no local images are catalogued: build, got %s", got)
	}
}

func TestDefaultClusterName(t *testing.T) {
	for dir, want := range map[string]string{
		"/tmp/My Cluster":                    "my-cluster",
		"/tmp/a-very-long-cluster-name-here": "a-very-long-cluster",
	} {
		if got, _ := defaultClusterName(dir); got != want {
			t.Errorf("defaultClusterName(%q) = %q, want %q", dir, got, want)
		}
	}
}
