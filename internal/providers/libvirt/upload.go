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

package libvirt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/suse/elemental-deploy/internal/providers"
	"github.com/suse/elemental-deploy/internal/tf"
)

// UploadImage uploads a qcow2 image to the libvirt host's storage pool through libvirt (no
// tools needed on the host), with its own Terraform state in r.StateDir.
func (p provider) UploadImage(ctx context.Context, r providers.UploadRequest) (providers.UploadedImage, error) {
	var img providers.UploadedImage
	root, err := p.uploadRoot(r)
	if err != nil {
		return img, err
	}
	if root.HasState() {
		return img, fmt.Errorf("%s is uploaded to %s already: delete it first (image delete)", r.Name, r.LibvirtURI)
	}
	r.Logger.Info("Uploading %s to pool %s on %s", r.Path, r.Pool, r.LibvirtURI)
	if err := root.Init(ctx); err != nil {
		return img, err
	}
	if err := root.Apply(ctx, true); err != nil {
		return img, err
	}
	outputs, err := root.Outputs(ctx)
	if err != nil {
		return img, err
	}
	var id string
	if err := json.Unmarshal(outputs["image_id"], &id); err != nil {
		return img, fmt.Errorf("upload output image_id: %w", err)
	}
	return providers.UploadedImage{Provider: "libvirt", Location: r.LibvirtURI, ID: id, Created: time.Now().UTC().Truncate(time.Second)}, nil
}

// DeleteImage deletes the uploaded volume.
func (p provider) DeleteImage(ctx context.Context, r providers.UploadRequest, img providers.UploadedImage) error {
	root, err := p.uploadRoot(r)
	if err != nil {
		return err
	}
	if !root.HasState() {
		return fmt.Errorf("no upload state for %s in %s", img.ID, r.StateDir)
	}
	r.Logger.Info("Deleting %s from %s", img.ID, img.Location)
	if err := root.Init(ctx); err != nil {
		return err
	}
	return root.Destroy(ctx, true)
}

func (p provider) uploadRoot(r providers.UploadRequest) (tf.Root, error) {
	if r.LibvirtURI == "" {
		return tf.Root{}, errors.New("--libvirt-uri is required for local")
	}
	if _, err := sshTarget(r.LibvirtURI); err != nil {
		return tf.Root{}, err
	}
	bin, err := tf.FindBinary()
	if err != nil {
		return tf.Root{}, err
	}
	root := tf.Root{Bin: bin, Dir: r.StateDir, Stdin: r.Stdin, Stdout: r.Stdout, Stderr: r.Stderr}
	module, err := fs.Sub(p.Modules(), "upload")
	if err != nil {
		return tf.Root{}, err
	}
	if err := root.Extract(module); err != nil {
		return tf.Root{}, err
	}
	pool := r.Pool
	if pool == "" {
		pool = "default"
	}
	if err := root.WriteVars(map[string]any{
		"libvirt_uri": r.LibvirtURI, "pool": pool, "name": r.Name, "source_path": r.Path,
	}); err != nil {
		return tf.Root{}, err
	}
	return root, nil
}
