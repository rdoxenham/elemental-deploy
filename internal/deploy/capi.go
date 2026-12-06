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

package deploy

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/suse/elemental-deploy/internal/configdir"
	"github.com/suse/elemental-deploy/internal/providers"
	"github.com/suse/elemental-deploy/internal/release"
	"github.com/suse/elemental-deploy/internal/watch"
)

func (d *Deployment) renderManifestProvider(ctx context.Context, mp providers.ManifestProvider) ([]byte, *configdir.Prepared, configdir.Endpoints, error) {
	sel, err := release.ParseSelection([]byte(d.files[configdir.ReleasePath]))
	if err != nil {
		return nil, nil, configdir.Endpoints{}, err
	}
	catalog, err := d.releaseCatalog(ctx, sel.ManifestURI)
	if err != nil {
		return nil, nil, configdir.Endpoints{}, err
	}
	infra := d.provider.PlaceholderInfra(d.spec)
	platform, err := d.provider.Platform(d.spec)
	if err != nil {
		return nil, nil, configdir.Endpoints{}, err
	}
	chartValues, err := d.chartValues(infra.Endpoints)
	if err != nil {
		return nil, nil, configdir.Endpoints{}, err
	}
	token, err := d.secret(tokenFile, 32)
	if err != nil {
		return nil, nil, configdir.Endpoints{}, err
	}
	prepared, err := configdir.Prepare(d.files, configdir.Values{
		ClusterName:    d.spec.Cluster.Name,
		Endpoints:      infra.Endpoints,
		Token:          token,
		ServerDefaults: platform.ServerDefaults,
		Files:          platform.Files,
		ChartValues:    chartValues,
	})
	if err != nil {
		return nil, nil, configdir.Endpoints{}, err
	}
	manifests, err := mp.RenderManifests(ctx, providers.ManifestInput{
		Spec:              d.spec,
		PreparedFiles:     prepared.Files,
		KubernetesVersion: catalog.Kubernetes,
		Image:             d.spec.Image,
		Endpoints:         infra.Endpoints,
		Logger:            d.logger,
	})
	if err != nil {
		return nil, nil, configdir.Endpoints{}, err
	}
	return manifests, prepared, infra.Endpoints, nil
}

func (d *Deployment) planManifestProvider(ctx context.Context, mp providers.ManifestProvider) error {
	if err := d.check(ctx); err != nil {
		return err
	}
	manifests, _, _, err := d.renderManifestProvider(ctx, mp)
	if err != nil {
		return err
	}
	objs, err := watch.ParseManifest(manifests)
	if err != nil {
		return err
	}
	for _, o := range objs {
		d.logger.Info("CAPI resource: %s", o.String())
	}
	if !d.opts.DryRun {
		if err := mp.CheckManagementCluster(ctx, d.spec, d.logger); err != nil {
			return err
		}
	}
	return nil
}

func (d *Deployment) applyManifestProvider(ctx context.Context, mp providers.ManifestProvider) error {
	if err := d.check(ctx); err != nil {
		return err
	}
	manifests, prepared, ep, err := d.renderManifestProvider(ctx, mp)
	if err != nil {
		return err
	}

	capiDir := filepath.Join(d.stateDir, "capi")
	if err := os.MkdirAll(capiDir, 0o700); err != nil {
		return err
	}
	stateManifestPath := filepath.Join(capiDir, "manifests.yaml")
	if err := os.WriteFile(stateManifestPath, manifests, 0o600); err != nil {
		return err
	}

	if d.opts.OutputPath != "" {
		if err := os.WriteFile(d.opts.OutputPath, manifests, 0o600); err != nil {
			return err
		}
		d.logger.Info("Wrote rendered CAPI manifests to %s", d.opts.OutputPath)
	}

	if d.opts.DryRun {
		if d.opts.OutputPath == "" {
			_, err := d.opts.Stdout.Write(manifests)
			return err
		}
		d.logger.Info("Dry run complete: manifests were not applied to the management cluster")
		return nil
	}

	if err := mp.CheckManagementCluster(ctx, d.spec, d.logger); err != nil {
		return err
	}
	if !d.opts.AutoApprove && !d.confirm(fmt.Sprintf("Apply CAPI manifests for cluster %s to namespace %s? [y/N] ",
		d.spec.Cluster.Name, d.spec.Cloud.CAPI.Namespace)) {
		return errors.New("not applied")
	}

	exists, _ := mp.ClusterExists(ctx, d.spec)
	creating := !exists
	if err := mp.ApplyManifests(ctx, d.spec, manifests, d.logger); err != nil {
		return err
	}
	d.logger.Info("CAPI manifests applied (saved in %s)", stateManifestPath)
	if creating {
		d.reportDefaults(prepared.Defaulted, ep)
	}
	if !d.opts.Watch {
		d.logger.Info("CAPI is provisioning the cluster. Follow it with: %s watch -c %s", cliName, d.opts.ConfigDir)
		return nil
	}
	return d.watchManifestProvider(ctx, mp, d.opts.WatchTimeout)
}

func (d *Deployment) destroyManifestProvider(ctx context.Context, mp providers.ManifestProvider) error {
	if !d.opts.AutoApprove && !d.confirm(fmt.Sprintf("Delete CAPI cluster %s in namespace %s? [y/N] ",
		d.spec.Cluster.Name, d.spec.Cloud.CAPI.Namespace)) {
		return errors.New("not destroyed")
	}
	if err := mp.DestroyCluster(ctx, d.spec, d.logger); err != nil {
		return err
	}
	if err := d.removeState(stateEntries); err != nil {
		return fmt.Errorf("the cluster is destroyed, but removing its state failed: %w", err)
	}
	_ = os.Remove(d.stateDir)
	d.logger.Info("CAPI cluster destroyed; its state and secrets in %s are removed", d.stateDir)
	return nil
}

func (d *Deployment) kubeconfigManifestProvider(ctx context.Context, mp providers.ManifestProvider, w io.Writer) error {
	data, err := mp.FetchKubeconfig(ctx, d.spec)
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

func (d *Deployment) watchManifestProvider(ctx context.Context, mp providers.ManifestProvider, timeout time.Duration) error {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	// CAPI names the nodes: wait for all the machines, then for their nodes, charts and
	// manifests in the cluster.
	nodes, err := mp.WaitMachines(ctx, d.spec, d.logger)
	if err != nil {
		return err
	}
	kcBytes, err := mp.FetchKubeconfig(ctx, d.spec)
	if err != nil {
		return err
	}
	var kc struct {
		Clusters []struct {
			Cluster struct {
				Server                   string `yaml:"server"`
				CertificateAuthorityData string `yaml:"certificate-authority-data"`
			} `yaml:"cluster"`
		} `yaml:"clusters"`
		Users []struct {
			User struct {
				ClientCertificateData string `yaml:"client-certificate-data"`
				ClientKeyData         string `yaml:"client-key-data"`
			} `yaml:"user"`
		} `yaml:"users"`
	}
	if err := yaml.Unmarshal(kcBytes, &kc); err != nil || len(kc.Clusters) == 0 || len(kc.Users) == 0 {
		return fmt.Errorf("unexpected workload kubeconfig structure: %v", err)
	}
	ca, _ := base64.StdEncoding.DecodeString(kc.Clusters[0].Cluster.CertificateAuthorityData)
	cert, _ := base64.StdEncoding.DecodeString(kc.Users[0].User.ClientCertificateData)
	key, _ := base64.StdEncoding.DecodeString(kc.Users[0].User.ClientKeyData)

	sel, err := release.ParseSelection([]byte(d.files[configdir.ReleasePath]))
	if err != nil {
		return err
	}
	infra := d.provider.PlaceholderInfra(d.spec)
	manifests, err := d.manifestObjects(infra)
	if err != nil {
		return err
	}
	t := watch.Target{
		Server:     kc.Clusters[0].Cluster.Server,
		ServerCA:   ca,
		ClientCert: cert,
		ClientKey:  key,
		Nodes:      nodes,
		Charts:     sel.Charts,
		Manifests:  manifests,
	}
	if slices.Contains(sel.Charts, "rancher") && d.spec.Cloud.CAPI.Infrastructure.Name == "metal3" {
		host, _ := configdir.ChartValue(d.files, "rancher", "hostname", d.spec.Cluster.Name, infra.Endpoints)
		if host == "" {
			host = infra.Endpoints.ServiceHost("rancher")
		}
		t.RancherURL = "https://" + host
	}
	return watch.Watch(ctx, t, d.logger)
}
