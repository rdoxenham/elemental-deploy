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

// Package images finds the prebuilt image for a release. Until release manifests list
// their cloud images, a catalog embedded in this binary stands in for them.
package images

import (
	_ "embed"
	"fmt"

	"go.yaml.in/yaml/v3"

	"github.com/suse/elemental-deploy/internal/spec"
)

//go:embed images.yaml
var catalogYAML []byte

type catalog struct {
	Releases []struct {
		ManifestURI string `yaml:"manifestURI"`
		// Images per provider name (aws, gcp, oci).
		Images map[string]spec.Image `yaml:",inline"`
	} `yaml:"releases"`
}

// Resolve returns the image of the given provider for a release manifest, or override
// when it is set.
func Resolve(provider, manifestURI string, override spec.Image) (spec.Image, error) {
	if !override.IsZero() {
		return override, nil
	}
	return resolve(catalogYAML, provider, manifestURI)
}

func resolve(data []byte, provider, manifestURI string) (spec.Image, error) {
	var c catalog
	if err := yaml.Unmarshal(data, &c); err != nil {
		return spec.Image{}, fmt.Errorf("parsing the image catalog: %w", err)
	}
	for _, r := range c.Releases {
		if r.ManifestURI != manifestURI {
			continue
		}
		if img, ok := r.Images[provider]; ok && !img.IsZero() {
			return img, nil
		}
	}
	return spec.Image{}, fmt.Errorf("no prebuilt %s image is known for release %q: set image.id in %s, "+
		"or image.mode: build to build one for the cluster", provider, manifestURI, spec.FileName)
}
