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

package images

import (
	"strings"
	"testing"

	"github.com/suse/elemental-deploy/internal/spec"
)

const testCatalog = `
releases:
  - manifestURI: oci://example.com/release:1.0
    aws: {owner: "123", name: "elemental-1.0-*"}
`

func TestResolve(t *testing.T) {
	img, err := resolve([]byte(testCatalog), "aws", "oci://example.com/release:1.0")
	if err != nil {
		t.Fatal(err)
	}
	if img != (spec.Image{Owner: "123", Name: "elemental-1.0-*"}) {
		t.Errorf("unexpected image %+v", img)
	}

	if _, err := resolve([]byte(testCatalog), "aws", "oci://example.com/release:2.0"); err == nil ||
		!strings.Contains(err.Error(), "image.mode: build") {
		t.Errorf("expected an error pointing at deploy.yaml, got %v", err)
	}
}

func TestResolveOverride(t *testing.T) {
	override := spec.Image{ID: "ami-123"}
	img, err := Resolve("aws", "oci://unknown", override)
	if err != nil || img != override {
		t.Errorf("override not used: %+v, %v", img, err)
	}
}

func TestEmbeddedCatalogParses(t *testing.T) {
	if _, err := resolve(catalogYAML, "aws", "oci://registry.example.com/elemental/release-manifest:3.1"); err != nil {
		t.Fatal(err)
	}
}
