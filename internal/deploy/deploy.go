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

// Package deploy runs a deployment: infrastructure, rendering, nodes (see package providers).
package deploy

import (
	"bufio"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/suse/elemental/v3/pkg/log"
	"github.com/suse/elemental/v3/pkg/render"

	"github.com/suse/elemental-deploy/internal/configdir"
	"github.com/suse/elemental-deploy/internal/imagebuild"
	"github.com/suse/elemental-deploy/internal/images"
	"github.com/suse/elemental-deploy/internal/pki"
	"github.com/suse/elemental-deploy/internal/providers"
	"github.com/suse/elemental-deploy/internal/release"
	"github.com/suse/elemental-deploy/internal/spec"
	"github.com/suse/elemental-deploy/internal/tf"
	"github.com/suse/elemental-deploy/internal/watch"
)

// Secrets generated once and kept in the state directory.
const (
	tokenFile       = "cluster-token"
	rebuildFile     = "rebuild-counter"
	buildInputsFile = "build-inputs.json"
	// readyBuildFile holds the ID of the build whose result elemental3-deploy saw (see
	// providers.ImageBuildWaiter).
	readyBuildFile      = "ready-build"
	pkiDir              = "pki"
	rancherPasswordFile = "rancher-bootstrap-password"
	// ownerFile records which configuration directory and provider the state directory is for.
	ownerFile = "owner.json"
)

// stateEntries are what deploy keeps in a state directory: removed after a destroy.
var stateEntries = []string{"infra", "image", "nodes", "capi", tokenFile, rebuildFile, buildInputsFile, readyBuildFile, pkiDir, rancherPasswordFile, ownerFile}

// clusterSecrets are generated for a cluster and must not outlive it.
var clusterSecrets = []string{tokenFile, rancherPasswordFile, pkiDir, buildInputsFile, rebuildFile, readyBuildFile}

type Options struct {
	ConfigDir string
	// StateDir holds the Terraform state and the cluster token. Default: DefaultStateDir.
	StateDir    string
	AutoApprove bool
	// DryRun renders templates without applying them to the management cluster (capi provider).
	DryRun bool
	// OutputPath writes rendered templates to a file (capi provider).
	OutputPath string
	// Rebuild forces a new image build (image.mode: build), e.g. after a failed one.
	Rebuild bool
	// Watch makes Apply follow the cluster until it is usable, for up to WatchTimeout.
	Watch        bool
	WatchTimeout time.Duration
	// Logger defaults to elemental3's logger at info level.
	Logger log.Logger
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

type Deployment struct {
	opts      Options
	spec      *spec.Spec
	provider  providers.Provider
	files     map[string]string
	stateDir  string
	infra     tf.Root
	imageRoot tf.Root
	nodes     tf.Root
	logger    log.Logger
	catalog   *release.Catalog
	// rebuilt is set once --rebuild has incremented the counter in this run.
	rebuilt bool
}

// DefaultStateDir is $XDG_STATE_HOME/elemental-deploy/<cluster>, outside the configuration
// directory so that state and secrets are not committed with it.
func DefaultStateDir(cluster string) (string, error) {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, "elemental-deploy", cluster), nil
}

// Load reads the configuration directory and its deploy.yaml.
func Load(opts Options) (*Deployment, error) {
	s, err := spec.Load(filepath.Join(opts.ConfigDir, spec.FileName))
	if err != nil {
		return nil, err
	}
	p, err := providers.Get(s.Cloud.Provider)
	if err != nil {
		return nil, err
	}
	if err := p.Validate(s); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", spec.FileName, err)
	}
	files, err := configdir.Load(opts.ConfigDir)
	if err != nil {
		return nil, err
	}

	stateDir := opts.StateDir
	if stateDir == "" {
		if stateDir, err = DefaultStateDir(s.Cluster.Name); err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(stateDir, 0o700); err != nil {
		return nil, err
	}

	var bin string
	if p.Modules() != nil {
		if bin, err = tf.FindBinary(); err != nil {
			return nil, err
		}
	}
	env := p.Environment(s)
	root := func(name string) tf.Root {
		return tf.Root{Bin: bin, Dir: filepath.Join(stateDir, name), Env: env, Stdin: opts.Stdin, Stdout: opts.Stdout, Stderr: opts.Stderr}
	}

	logger := opts.Logger
	if logger == nil {
		logger = log.New()
	}

	d := &Deployment{
		opts:      opts,
		spec:      s,
		provider:  p,
		files:     files,
		stateDir:  stateDir,
		infra:     root("infra"),
		imageRoot: root("image"),
		nodes:     root("nodes"),
		logger:    logger,
	}
	if err := d.claimStateDir(); err != nil {
		return nil, err
	}
	return d, nil
}

// owner identifies the deployment a state directory belongs to.
type owner struct {
	ConfigDir string `json:"configDir"`
	Provider  string `json:"provider"`
}

// claimStateDir makes sure the state directory is this deployment's: the state directory is
// named after the cluster, and two configuration directories with the same cluster name must
// not share Terraform state or secrets. A state directory of another deployment is refused
// while that cluster exists; once it is gone, its leftover secrets are removed, so that the
// new cluster gets its own.
func (d *Deployment) claimStateDir() error {
	configDir, err := filepath.Abs(d.opts.ConfigDir)
	if err != nil {
		return err
	}
	me := owner{ConfigDir: configDir, Provider: d.provider.Name()}
	path := filepath.Join(d.stateDir, ownerFile)
	var recorded owner
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// A new state directory, or one from before owners were recorded: adopted as it is.
	case err != nil:
		return err
	case json.Unmarshal(data, &recorded) != nil:
		return fmt.Errorf("%s is not valid: remove it if the state directory is this cluster's", path)
	case recorded == me:
		return nil
	case d.exists():
		return fmt.Errorf("the state directory %s belongs to the %s cluster deployed from %s, which still exists: "+
			"give this one another cluster.name in %s, or another --state-dir", d.stateDir, recorded.Provider, recorded.ConfigDir, spec.FileName)
	default:
		d.logger.Info("%s was used by a destroyed cluster from %s: starting with new secrets", d.stateDir, recorded.ConfigDir)
		if err := d.removeState(clusterSecrets); err != nil {
			return err
		}
	}
	data, err = json.MarshalIndent(me, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o600)
}

// exists reports whether any of the cluster's infrastructure exists. Nodes that cannot be
// checked count as existing.
func (d *Deployment) exists() bool {
	deployed, err := d.nodesDeployed(context.Background())
	return d.infra.HasState() || d.imageRoot.HasState() || deployed || err != nil
}

// nodesDeployed reports whether any node of the cluster exists: in the nodes root, or for a
// provider that manages its nodes, as it reports.
func (d *Deployment) nodesDeployed(ctx context.Context) (bool, error) {
	if mp, ok := d.provider.(providers.ManifestProvider); ok {
		return mp.ClusterExists(ctx, d.spec)
	}
	if nm, ok := d.provider.(providers.NodesManager); ok {
		return nm.NodesExist(ctx, d.spec)
	}
	return d.nodes.HasState(), nil
}

// removeState removes entries of the state directory.
func (d *Deployment) removeState(entries []string) error {
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(d.stateDir, e)); err != nil {
			return err
		}
	}
	return nil
}

// Plan checks the configuration and shows the infrastructure plan. With a prebuilt image,
// the configuration is rendered (with the real endpoints if the infrastructure exists, else
// placeholders) to check that it fits the user data. With a built image, the build input is
// prepared and the build runs during apply. Nodes are planned during apply, once the
// infrastructure exists.
func (d *Deployment) Plan(ctx context.Context) error {
	if mp, ok := d.provider.(providers.ManifestProvider); ok {
		return d.planManifestProvider(ctx, mp)
	}
	if err := d.check(ctx); err != nil {
		return err
	}
	if d.spec.Image.Build() {
		d.logger.Info("Image: built for the cluster with %s", d.elementalImage())
	} else {
		image, err := d.image()
		if err != nil {
			return err
		}
		d.logger.Info("Image: %s", describeImage(image))
	}

	if err := d.initRoot(ctx, d.infra, "infra", d.provider.InfraVars(d.spec)); err != nil {
		return err
	}
	infra := d.provider.PlaceholderInfra(d.spec)
	if d.infra.HasState() {
		var err error
		if infra, err = d.infraOutputs(ctx); err != nil {
			return err
		}
	} else {
		d.logger.Info("The infrastructure does not exist yet: using placeholder endpoints")
	}
	if _, _, err := d.configure(ctx, infra, false); err != nil {
		return err
	}
	if nm, ok := d.provider.(providers.NodesManager); ok {
		if err := nm.CheckNodes(ctx, d.spec); err != nil {
			return err
		}
		if c, ok := nm.(interface {
			Changes(context.Context, *spec.Spec) ([]string, error)
		}); ok {
			changes, err := c.Changes(ctx, d.spec)
			if err != nil {
				return err
			}
			for _, change := range changes {
				d.logger.Info("Hosts: %s", change)
			}
			if len(changes) == 0 {
				d.logger.Info("Hosts: no changes")
			}
		}
	}
	return d.infra.Plan(ctx)
}

// Apply creates or updates the infrastructure, configures the cluster with its endpoints,
// builds or prepares the image if the provider has an image step, and creates or updates
// the nodes.
func (d *Deployment) Apply(ctx context.Context) error {
	if mp, ok := d.provider.(providers.ManifestProvider); ok {
		return d.applyManifestProvider(ctx, mp)
	}
	if err := d.check(ctx); err != nil {
		return err
	}
	stop, err := d.keepSession(ctx)
	if err != nil {
		return err
	}
	defer stop()
	var image spec.Image
	if !d.spec.Image.Build() {
		if image, err = d.image(); err != nil {
			return err
		}
	}

	// Check the configuration before creating anything.
	if !d.infra.HasState() {
		d.logger.Info("Checking the configuration with placeholder endpoints")
		if _, _, err := d.configure(ctx, d.provider.PlaceholderInfra(d.spec), false); err != nil {
			return err
		}
	}

	d.logger.Info("Creating or updating the infrastructure")
	if err := d.initRoot(ctx, d.infra, "infra", d.provider.InfraVars(d.spec)); err != nil {
		return err
	}
	if err := d.infra.Apply(ctx, d.opts.AutoApprove); err != nil {
		return err
	}
	infra, err := d.infraOutputs(ctx)
	if err != nil {
		return err
	}

	// Before configure records the new build input: an image root of an earlier version has
	// no ready-build record (see readyBuild).
	previousBuild := d.recordedBuildHash()

	d.logger.Info("Configuring the cluster")
	cfg, build, err := d.configure(ctx, infra, true)
	if err != nil {
		return err
	}

	imageVars, err := d.provider.ImageVars(d.spec, image, build)
	if err != nil {
		return err
	}
	if imageVars != nil {
		if build != nil {
			d.logger.Info("Building the image with %s (build %s)", build.ElementalImage, build.Hash[:12])
		} else {
			d.logger.Info("Preparing the image %s", describeImage(image))
		}
		id, err := d.applyImage(ctx, imageVars, build, previousBuild)
		if err != nil {
			return err
		}
		image = spec.Image{ID: id}
	}

	d.logger.Info("Creating or updating the nodes from image %s", describeImage(image))
	// The apply that creates the cluster says where Rancher and its password are; later ones
	// (scaling, updates) do not repeat it.
	deployed, err := d.nodesDeployed(ctx)
	if err != nil {
		return err
	}
	creating := !deployed
	if nm, ok := d.provider.(providers.NodesManager); ok {
		if cfg.clusterConfig != nil {
			up, ok := d.provider.(providers.ClusterConfigUploader)
			if !ok {
				return fmt.Errorf("the %s provider cannot upload the shared cluster configuration", d.provider.Name())
			}
			if err := up.UploadClusterConfig(ctx, d.spec, cfg.clusterConfig, d.logger); err != nil {
				return err
			}
		}
		if err := nm.ApplyNodes(ctx, d.spec, image, cfg.userData, d.logger); err != nil {
			return err
		}
	} else {
		if err := d.initRoot(ctx, d.nodes, "nodes", d.provider.NodesVars(d.spec, image, cfg.userData, cfg.clusterConfig)); err != nil {
			return err
		}
		if err := d.nodes.Apply(ctx, d.opts.AutoApprove); err != nil {
			return err
		}
	}

	d.logger.Info("Cluster deployed")
	d.logger.Info("State and secrets: %s", d.stateDir)
	if !d.opts.Watch {
		if creating {
			d.reportDefaults(cfg.defaulted, infra.Endpoints)
		}
		d.logger.Info("The nodes are booting: the cluster can take 10-30 minutes to come up. "+
			"Follow it now with: %s watch (or use apply --watch next time)", cliName)
		return nil
	}
	if err := d.Watch(ctx, d.opts.WatchTimeout); err != nil {
		return err
	}
	if creating {
		d.reportDefaults(cfg.defaulted, infra.Endpoints)
	}
	return nil
}

// applyImage applies the image root and returns the image ID. For a build on a build host
// (providers.ImageBuildWaiter), the first apply creates the host, deploy waits for the build,
// and a second apply makes the image of it; a build seen finished before is not waited for.
func (d *Deployment) applyImage(ctx context.Context, vars map[string]any, build *providers.Build, previousBuild string) (string, error) {
	waiter, waits := d.provider.(providers.ImageBuildWaiter)
	if build != nil && waits {
		vars["ready_build"] = d.readyBuild(ctx, previousBuild)
	}
	apply := func() (map[string]json.RawMessage, error) {
		if err := d.initRoot(ctx, d.imageRoot, "image", vars); err != nil {
			return nil, err
		}
		if err := d.imageRoot.Apply(ctx, d.opts.AutoApprove); err != nil {
			return nil, err
		}
		return d.imageRoot.Outputs(ctx)
	}
	outputs, err := apply()
	if err != nil {
		return "", err
	}
	if id := imageID(outputs); id != "" || build == nil || !waits {
		if id == "" {
			return "", errors.New("image output image_id is missing")
		}
		return id, nil
	}

	if err := waiter.WaitForBuild(ctx, d.spec, outputs, d.logger); err != nil {
		return "", err
	}
	var buildID string
	if err := json.Unmarshal(outputs["build_id"], &buildID); err != nil || buildID == "" {
		return "", fmt.Errorf("image output build_id is missing: %v", err)
	}
	if err := os.WriteFile(filepath.Join(d.stateDir, readyBuildFile), []byte(buildID+"\n"), 0o600); err != nil {
		return "", err
	}
	d.logger.Info("The image build is finished: making the image")
	vars["ready_build"] = buildID
	if outputs, err = apply(); err != nil {
		return "", err
	}
	id := imageID(outputs)
	if id == "" {
		return "", errors.New("image output image_id is missing after the build")
	}
	return id, nil
}

// imageID is the image root's image_id output, "" when null or missing.
func imageID(outputs map[string]json.RawMessage) string {
	var id string
	if raw, ok := outputs["image_id"]; ok {
		_ = json.Unmarshal(raw, &id)
	}
	return id
}

// readyBuild is the ID of the build elemental3-deploy saw finished. An image root of an
// earlier version (which waited inside Terraform) has an image but no record: its image is the
// last recorded build's, which is kept rather than imported again.
func (d *Deployment) readyBuild(ctx context.Context, previousBuild string) string {
	if data, err := os.ReadFile(filepath.Join(d.stateDir, readyBuildFile)); err == nil {
		return strings.TrimSpace(string(data))
	}
	if previousBuild == "" || !d.imageRoot.HasState() {
		return ""
	}
	outputs, err := d.imageRoot.Outputs(ctx)
	if err != nil || imageID(outputs) == "" {
		return ""
	}
	return previousBuild[:min(12, len(previousBuild))]
}

// recordedBuildHash is the hash of the last recorded build input, "" if none.
func (d *Deployment) recordedBuildHash() string {
	var last buildInputs
	data, err := os.ReadFile(filepath.Join(d.stateDir, buildInputsFile))
	if err != nil || json.Unmarshal(data, &last) != nil {
		return ""
	}
	return last.Hash
}

// cliName is the command users run, for hints.
const cliName = "elemental3-deploy"

// Watch follows the cluster until it is usable or timeout passes: the Kubernetes API, every
// node Ready, every chart of release.yaml installed and Rancher, if enabled, answering.
func (d *Deployment) Watch(ctx context.Context, timeout time.Duration) error {
	if mp, ok := d.provider.(providers.ManifestProvider); ok {
		return d.watchManifestProvider(ctx, mp, timeout)
	}
	clusterPKI, err := d.clusterPKI(false)
	if err != nil {
		return err
	}
	if clusterPKI == nil {
		return errors.New("this cluster has no CA kept by elemental3-deploy (it was deployed before watch support): " +
			"watch it with kubectl and /etc/rancher/rke2/rke2.yaml from a control-plane node")
	}
	if !d.infra.HasState() {
		return errors.New("the cluster is not deployed yet: run apply first")
	}
	if err := d.infra.Extract(d.module("infra")); err != nil {
		return err
	}
	infra, err := d.infraOutputs(ctx)
	if err != nil {
		return err
	}
	cert, key, err := clusterPKI.ClientCertificate(pki.AdminUser, pki.AdminGroup)
	if err != nil {
		return err
	}
	sel, err := release.ParseSelection([]byte(d.files[configdir.ReleasePath]))
	if err != nil {
		return err
	}
	t := watch.Target{
		Server:     fmt.Sprintf("https://%s:6443", infra.Endpoints.PublicAPIHost),
		ServerCA:   clusterPKI.ServerCA(),
		ClientCert: cert,
		ClientKey:  key,
		Charts:     sel.Charts,
	}
	for _, n := range d.spec.Nodes() {
		t.Nodes = append(t.Nodes, n.Hostname)
	}
	if t.Manifests, err = d.manifestObjects(infra); err != nil {
		return err
	}
	if slices.Contains(sel.Charts, "rancher") {
		host, err := configdir.ChartValue(d.files, "rancher", "hostname", d.spec.Cluster.Name, infra.Endpoints)
		if err != nil {
			return err
		}
		if host == "" {
			host = infra.Endpoints.ServiceHost("rancher")
		}
		t.RancherURL = "https://" + host
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	return watch.Watch(ctx, t, d.logger)
}

// manifestObjects are the objects of the manifests the cluster gets: the configuration's and
// the platform's, with the deployment's variables substituted. Remote manifests
// (cluster.yaml) are not known here and are not watched.
func (d *Deployment) manifestObjects(infra providers.Infra) ([]watch.Object, error) {
	platform, err := d.provider.Platform(d.spec)
	if err != nil {
		return nil, err
	}
	prepared, err := configdir.Prepare(d.files, configdir.Values{
		ClusterName: d.spec.Cluster.Name,
		Endpoints:   infra.Endpoints,
		Files:       platform.Files,
	})
	if err != nil {
		return nil, err
	}
	var objects []watch.Object
	for _, path := range slices.Sorted(maps.Keys(prepared.Files)) {
		if !strings.HasPrefix(path, configdir.ManifestsDir+"/") || !(strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".yml")) {
			continue
		}
		parsed, err := watch.ParseManifest([]byte(prepared.Files[path]))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		objects = append(objects, parsed...)
	}
	return objects, nil
}

// Destroy removes the nodes, the image and the infrastructure. The variables of the last
// apply are reused: destroying must not need a render or a build.
func (d *Deployment) Destroy(ctx context.Context) error {
	if mp, ok := d.provider.(providers.ManifestProvider); ok {
		return d.destroyManifestProvider(ctx, mp)
	}
	stop, err := d.keepSession(ctx)
	if err != nil {
		return err
	}
	defer stop()
	if nm, ok := d.provider.(providers.NodesManager); ok {
		if !d.opts.AutoApprove && !d.confirm(fmt.Sprintf("Deprovision every node of %s (their disks are cleaned)? [y/N] ", d.spec.Cluster.Name)) {
			return errors.New("not destroyed")
		}
		if err := nm.DestroyNodes(ctx, d.spec, d.logger); err != nil {
			return err
		}
	}
	for _, step := range []struct {
		root tf.Root
		name string
	}{{d.nodes, "nodes"}, {d.imageRoot, "image"}} {
		if !step.root.HasState() {
			continue
		}
		d.logger.Info("Destroying the %s", step.name)
		if err := step.root.Extract(d.module(step.name)); err != nil {
			return err
		}
		if err := step.root.Init(ctx); err != nil {
			return err
		}
		if cleaner, ok := d.provider.(providers.ImageCleaner); ok && step.name == "image" {
			outputs, err := step.root.Outputs(ctx)
			if err != nil {
				return err
			}
			if err := cleaner.BeforeImageDestroy(ctx, d.spec, outputs, d.logger); err != nil {
				return err
			}
		}
		if err := step.root.Destroy(ctx, d.opts.AutoApprove); err != nil {
			return err
		}
	}
	if d.infra.HasState() {
		d.logger.Info("Destroying the infrastructure")
		if err := d.initRoot(ctx, d.infra, "infra", d.provider.InfraVars(d.spec)); err != nil {
			return err
		}
		if err := d.infra.Destroy(ctx, d.opts.AutoApprove); err != nil {
			return err
		}
	}
	// The cluster's secrets go with it: a new cluster of the same name gets its own. Only what
	// deploy keeps there is removed (the directory may be a --state-dir with other files).
	if err := d.removeState(stateEntries); err != nil {
		return fmt.Errorf("the cluster is destroyed, but removing its state failed: %w", err)
	}
	_ = os.Remove(d.stateDir) // only if empty
	d.logger.Info("Cluster destroyed; its state and secrets in %s are removed", d.stateDir)
	return nil
}

// confirm asks a yes/no question on the terminal.
func (d *Deployment) confirm(prompt string) bool {
	fmt.Fprint(d.opts.Stderr, prompt)
	in := d.opts.Stdin
	if in == nil {
		in = os.Stdin
	}
	answer, _ := bufio.NewReader(in).ReadString('\n')
	answer = strings.TrimSpace(strings.ToLower(answer))
	return answer == "y" || answer == "yes"
}

// keepSession keeps the provider's credentials valid during a long run, if they can expire.
func (d *Deployment) keepSession(ctx context.Context) (func(), error) {
	if k, ok := d.provider.(providers.SessionKeeper); ok {
		return k.KeepSession(ctx, d.spec, d.logger)
	}
	return func() {}, nil
}

// reportDefaults says where to find what deploy filled in, e.g. Rancher's address and
// bootstrap password.
func (d *Deployment) reportDefaults(defaulted map[string][]string, ep configdir.Endpoints) {
	keys, ok := defaulted["rancher"]
	if !ok {
		return
	}
	if slices.Contains(keys, "hostname") {
		d.logger.Info("Rancher: https://%s, once the cluster is up", ep.ServiceHost("rancher"))
	}
	if slices.Contains(keys, "bootstrapPassword") {
		d.logger.Info("Rancher bootstrap password: in %s", filepath.Join(d.stateDir, rancherPasswordFile))
	}
}

// check validates the configuration against its release before anything is created, and
// points out what a deployment does not apply.
func (d *Deployment) check(ctx context.Context) error {
	sel, err := release.ParseSelection([]byte(d.files[configdir.ReleasePath]))
	if err != nil {
		return err
	}
	catalog, err := d.releaseCatalog(ctx, sel.ManifestURI)
	if err != nil {
		return err
	}
	if err := catalog.Check(sel); err != nil {
		return fmt.Errorf("release.yaml:\n%w", err)
	}

	platform, err := d.provider.Platform(d.spec)
	if err != nil {
		return err
	}
	if !d.spec.Image.Build() {
		ignored, err := configdir.IgnoredInstallSettings(d.files)
		if err != nil {
			return err
		}
		if len(ignored) > 0 {
			d.logger.Warn("install.yaml settings %s are not applied: they are built into the prebuilt image. "+
				"Use an image built with them (e.g. a FIPS image for cryptoPolicy: fips), or image.mode: build",
				strings.Join(ignored, ", "))
		}
	}
	if platform.PrivateNodes && strings.Contains(d.files[configdir.ButanePath], "ssh_authorized_keys") {
		d.logger.Warn("butane.yaml configures SSH keys, but the nodes have no public address and there is no bastion yet: " +
			"SSH will not be reachable from outside the VPC")
	}
	if platform.FiltersSources && len(d.spec.Network.APICIDRs) == 0 {
		d.logger.Warn("network.apiCIDRs in %s is empty: nobody can reach the Kubernetes API from outside", spec.FileName)
	}
	if !platform.FiltersSources && (len(d.spec.Network.APICIDRs) > 0 || len(d.spec.Network.IngressCIDRs) > 0) {
		d.logger.Warn("network.apiCIDRs and network.ingressCIDRs are not enforced by the %s provider", d.provider.Name())
	}

	for key, want := range platform.ServerDefaults {
		got, set, err := configdir.ServerSetting(d.files, key)
		if err != nil {
			return err
		}
		if set && got != want {
			d.logger.Warn("%s sets %s: %v, but the %s load balancers are set up for %v: traffic through them will not reach it",
				configdir.ServerPath, key, got, d.provider.Name(), want)
		}
	}
	return nil
}

func (d *Deployment) releaseCatalog(ctx context.Context, manifestURI string) (*release.Catalog, error) {
	if d.catalog != nil {
		return d.catalog, nil
	}
	cat, err := release.Fetch(ctx, d.manifestURIForFetch(manifestURI))
	if err != nil {
		return nil, err
	}
	d.catalog = cat
	return cat, nil
}

// manifestURIForFetch makes a relative file:// manifest URI relative to the configuration
// directory, as Elemental resolves it.
func (d *Deployment) manifestURIForFetch(uri string) string {
	path, ok := strings.CutPrefix(uri, "file://")
	if !ok || filepath.IsAbs(path) {
		return uri
	}
	abs, err := filepath.Abs(filepath.Join(d.opts.ConfigDir, path))
	if err != nil {
		return uri
	}
	return "file://" + abs
}

func (d *Deployment) image() (spec.Image, error) {
	uri, err := configdir.ManifestURI(d.files)
	if err != nil {
		return spec.Image{}, err
	}
	img, err := images.Resolve(d.provider.Name(), uri, d.spec.Image)
	if err != nil {
		return spec.Image{}, err
	}
	// A relative image path (libvirt provider) is relative to the configuration directory,
	// not to the Terraform working directory.
	if strings.HasPrefix(img.ID, "./") || strings.HasPrefix(img.ID, "../") {
		abs, err := filepath.Abs(filepath.Join(d.opts.ConfigDir, img.ID))
		if err != nil {
			return spec.Image{}, err
		}
		img.ID = abs
	}
	return img, nil
}

func (d *Deployment) module(name string) fs.FS {
	sub, err := fs.Sub(d.provider.Modules(), name)
	if err != nil {
		panic(err)
	}
	return sub
}

func (d *Deployment) initRoot(ctx context.Context, r tf.Root, name string, vars map[string]any) error {
	if err := r.Extract(d.module(name)); err != nil {
		return err
	}
	if err := r.WriteVars(vars); err != nil {
		return err
	}
	return r.Init(ctx)
}

func (d *Deployment) infraOutputs(ctx context.Context) (providers.Infra, error) {
	outputs, err := d.infra.Outputs(ctx)
	if err != nil {
		return providers.Infra{}, err
	}
	return d.provider.Infra(outputs)
}

// configured is the cluster's configuration, ready for the nodes.
type configured struct {
	// userData per hostname, encoded for the provider: the whole configuration with a
	// prebuilt image, only the node's hostname and role with a built one.
	userData map[string]string
	// defaulted lists the chart values deploy filled in, per chart.
	defaulted map[string][]string
	// clusterConfig is the shared configuration the nodes fetch, nil when it is all in their
	// user data.
	clusterConfig []byte
}

// configure prepares the configuration with the infrastructure's endpoints. With a
// prebuilt image, it is rendered into each node's user data, which must fit the platform's
// limit. With a built image, it becomes the build input and the user data only says which
// node is which.
// final is set for the configuration that is deployed (not a check or a plan): only its build
// input is recorded.
func (d *Deployment) configure(ctx context.Context, infra providers.Infra, final bool) (*configured, *providers.Build, error) {
	token, err := d.secret(tokenFile, 32)
	if err != nil {
		return nil, nil, err
	}
	platform, err := d.provider.Platform(d.spec)
	if err != nil {
		return nil, nil, err
	}
	chartValues, err := d.chartValues(infra.Endpoints)
	if err != nil {
		return nil, nil, err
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
		return nil, nil, err
	}

	// The cluster's CAs go to the first server only: the others get them from the cluster.
	var initFiles map[string]pki.File
	clusterPKI, err := d.clusterPKI(true)
	if err != nil {
		return nil, nil, err
	}
	if clusterPKI != nil {
		initFiles = clusterPKI.NodeFiles()
	}
	extra := func(n spec.Node) map[string]pki.File {
		files := map[string]pki.File{}
		if n.Type == spec.NodeTypeServer {
			for path, f := range infra.ServerFiles {
				files[path] = pki.File{Contents: f.Contents, Mode: cmp.Or(f.Mode, 0o644)}
			}
		}
		if n.Init {
			maps.Copy(files, initFiles)
		}
		return files
	}

	var build *providers.Build
	var ignition map[string][]byte
	var clusterConfig []byte
	if d.spec.Image.Build() {
		if build, err = d.buildInput(prepared.Files, infra.Platform, final); err != nil {
			return nil, nil, err
		}
		if ignition, err = nodeIgnition(d.spec.Nodes(), extra); err != nil {
			return nil, nil, err
		}
	} else {
		result, err := d.render(ctx, prepared.Files, infra.Platform, extra, "")
		if err != nil {
			return nil, nil, err
		}
		ignition = result.Nodes
		// Too large for some node's user data: every node fetches the shared configuration
		// from the provider (verified by its hash), and keeps its own files inline.
		if _, sizes := d.encodeUserData(ignition); len(sizes.tooLarge) > 0 && infra.ClusterConfigURL != "" {
			d.logger.Info("The configuration of %s exceeds the %s user data limit: nodes fetch the shared "+
				"configuration from %s", strings.Join(sizes.tooLarge, ", "), d.provider.Name(), infra.ClusterConfigURL)
			if result, err = d.render(ctx, prepared.Files, infra.Platform, extra, infra.ClusterConfigURL); err != nil {
				return nil, nil, err
			}
			ignition, clusterConfig = result.Nodes, result.Cluster
		}
	}

	userData, sizes := d.encodeUserData(ignition)
	limit := d.provider.UserDataLimit()
	for _, n := range d.spec.Nodes() {
		d.logger.Info("%s: %.1f KiB of %.0f KiB user data", n.Hostname, float64(sizes.bytes[n.Hostname])/1024, float64(limit)/1024)
	}
	if err := errors.Join(sizes.errs...); err != nil {
		return nil, nil, fmt.Errorf("the configuration does not fit the user data limit:\n%w", err)
	}
	return &configured{userData: userData, defaulted: prepared.Defaulted, clusterConfig: clusterConfig}, build, nil
}

type userDataSizes struct {
	bytes    map[string]int
	tooLarge []string
	errs     []error
}

// encodeUserData encodes every node's Ignition config for the provider, keyed by hostname.
func (d *Deployment) encodeUserData(ignition map[string][]byte) (map[string]string, userDataSizes) {
	userData := map[string]string{}
	sizes := userDataSizes{bytes: map[string]int{}}
	for _, n := range d.spec.Nodes() {
		encoded, size, err := d.provider.EncodeUserData(ignition[n.Hostname])
		sizes.bytes[n.Hostname] = size
		if err != nil {
			sizes.tooLarge = append(sizes.tooLarge, n.Hostname)
			sizes.errs = append(sizes.errs, fmt.Errorf("%s: %w", n.Hostname, err))
			continue
		}
		userData[n.Hostname] = encoded
	}
	return userData, sizes
}

// render renders every node's configuration as Ignition, each with the files of extra.
// With clusterURL, node configurations fetch the shared configuration from there.
func (d *Deployment) render(ctx context.Context, files map[string]string, platform string, extra nodeFiles, clusterURL string) (*render.Result, error) {
	var nodes []render.Node
	for _, n := range d.spec.Nodes() {
		node := render.Node{Hostname: n.Hostname, Type: n.Type, Init: n.Init}
		nodeFiles := extra(n)
		for _, path := range slices.Sorted(maps.Keys(nodeFiles)) {
			f := nodeFiles[path]
			node.Files = append(node.Files, render.File{Path: path, Contents: f.Contents, Mode: f.Mode})
		}
		nodes = append(nodes, node)
	}
	result, err := render.Render(ctx, render.Options{
		Files:             files,
		Nodes:             nodes,
		NoFileCompression: d.provider.NoFileCompression(),
		Platform:          platform,
		ClusterURL:        clusterURL,
		Logger:            d.logger,
	})
	if err != nil {
		return nil, fmt.Errorf("rendering the configuration: %w", err)
	}
	return result, nil
}

// buildInput is the configuration directory "elemental3 customize" builds the image from:
// the prepared files with an install.yaml for the provider.
func (d *Deployment) buildInput(files map[string]string, platform string, record bool) (*providers.Build, error) {
	p, err := d.provider.Platform(d.spec)
	if err != nil {
		return nil, err
	}
	diskSize := p.ImageDiskSizeGB
	if diskSize == 0 {
		for _, n := range d.spec.Nodes() {
			diskSize = max(diskSize, n.DiskSizeGB)
		}
	}
	rebuilds, err := d.rebuildCounter()
	if err != nil {
		return nil, err
	}
	install, err := configdir.BuildInstall(files, d.provider.IgnitionPlatformID(), diskSize)
	if err != nil {
		return nil, err
	}
	withInstall := maps.Clone(files)
	withInstall[configdir.InstallPath] = install
	bundle, err := configdir.Bundle(withInstall)
	if err != nil {
		return nil, err
	}
	if platform == "" {
		platform = "linux/amd64"
	}
	b := &providers.Build{Bundle: bundle, ElementalImage: d.elementalImage(), Platform: platform}
	sum := sha256.Sum256(fmt.Appendf(append([]byte{}, bundle...), "%s %s %d", b.ElementalImage, b.Platform, rebuilds))
	b.Hash = hex.EncodeToString(sum[:])

	inputs := buildInputs{Hash: b.Hash, ElementalImage: b.ElementalImage, Platform: b.Platform, Rebuilds: rebuilds, Files: map[string]string{}}
	for path, contents := range withInstall {
		fileSum := sha256.Sum256([]byte(contents))
		inputs.Files[path] = hex.EncodeToString(fileSum[:])
	}
	if record {
		if err := d.recordBuildInputs(inputs); err != nil {
			return nil, err
		}
	}
	return b, nil
}

// buildInputs records what an image build was made from, as checksums (the configuration
// holds secrets), to explain the next rebuild.
type buildInputs struct {
	Hash           string            `json:"hash"`
	ElementalImage string            `json:"elementalImage"`
	Platform       string            `json:"platform"`
	Rebuilds       int               `json:"rebuilds"`
	Files          map[string]string `json:"files"`
}

// recordBuildInputs logs what changed since the last recorded build input, if the hash
// changed, and records the new one.
func (d *Deployment) recordBuildInputs(now buildInputs) error {
	path := filepath.Join(d.stateDir, buildInputsFile)
	var last buildInputs
	if data, err := os.ReadFile(path); err == nil && json.Unmarshal(data, &last) == nil && last.Hash != now.Hash {
		var changes []string
		if last.ElementalImage != now.ElementalImage {
			changes = append(changes, fmt.Sprintf("Elemental image %s -> %s", last.ElementalImage, now.ElementalImage))
		}
		if last.Platform != now.Platform {
			changes = append(changes, fmt.Sprintf("platform %s -> %s", last.Platform, now.Platform))
		}
		if last.Rebuilds != now.Rebuilds {
			changes = append(changes, "--rebuild")
		}
		for _, f := range slices.Sorted(maps.Keys(now.Files)) {
			switch old, ok := last.Files[f]; {
			case !ok:
				changes = append(changes, f+" added")
			case old != now.Files[f]:
				changes = append(changes, f+" changed")
			}
		}
		for f := range last.Files {
			if _, ok := now.Files[f]; !ok {
				changes = append(changes, f+" removed")
			}
		}
		d.logger.Info("The image build input changed (%s): a new image will be built", strings.Join(changes, ", "))
	}
	data, err := json.MarshalIndent(now, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

// clusterPKI returns the cluster's CAs, generated for a new cluster when create is set. A
// cluster whose nodes exist without them was deployed before deploy generated CAs: its
// first server made its own, so none are invented for it (nil).
func (d *Deployment) clusterPKI(create bool) (*pki.PKI, error) {
	dir := filepath.Join(d.stateDir, pkiDir)
	p, err := pki.Load(dir)
	if err == nil || !errors.Is(err, fs.ErrNotExist) {
		return p, err
	}
	if !create {
		return nil, nil
	}
	if deployed, err := d.nodesDeployed(context.Background()); err != nil || deployed {
		return nil, err
	}
	return pki.Generate(dir, d.spec.Cluster.Name)
}

// Kubeconfig writes a cluster-admin kubeconfig for the cluster, signed with its client CA:
// no access to the nodes is needed. It reaches the Kubernetes API at its public address.
func (d *Deployment) Kubeconfig(ctx context.Context, w io.Writer) error {
	if mp, ok := d.provider.(providers.ManifestProvider); ok {
		return d.kubeconfigManifestProvider(ctx, mp, w)
	}
	clusterPKI, err := d.clusterPKI(false)
	if err != nil {
		return err
	}
	if clusterPKI == nil {
		return errors.New("this cluster has no CA kept by elemental3-deploy (it was deployed before kubeconfig support): " +
			"copy /etc/rancher/rke2/rke2.yaml from a control-plane node instead")
	}
	if !d.infra.HasState() {
		return errors.New("the cluster is not deployed yet: run apply first")
	}
	if err := d.infra.Extract(d.module("infra")); err != nil {
		return err
	}
	infra, err := d.infraOutputs(ctx)
	if err != nil {
		return err
	}
	data, err := clusterPKI.AdminKubeconfig(d.spec.Cluster.Name, fmt.Sprintf("https://%s:6443", infra.Endpoints.PublicAPIHost))
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

// rebuildCounter feeds the build hash: --rebuild increments it once per run, so the same
// configuration builds again.
func (d *Deployment) rebuildCounter() (int, error) {
	path := filepath.Join(d.stateDir, rebuildFile)
	n := 0
	if data, err := os.ReadFile(path); err == nil {
		n, _ = strconv.Atoi(strings.TrimSpace(string(data)))
	} else if !errors.Is(err, fs.ErrNotExist) {
		return 0, err
	}
	if d.opts.Rebuild && !d.rebuilt {
		n++
		if err := os.WriteFile(path, []byte(strconv.Itoa(n)+"\n"), 0o600); err != nil {
			return 0, err
		}
		d.rebuilt = true
	}
	return n, nil
}

// elementalImage runs customize: the Elemental container image of the version this binary
// renders with, unless deploy.yaml sets one.
func (d *Deployment) elementalImage() string {
	if d.spec.Image.ElementalImage != "" {
		return d.spec.Image.ElementalImage
	}
	return imagebuild.DefaultElementalImage()
}

// chartValues are the Helm values deploy fills in for charts enabled in release.yaml,
// for the keys the configuration does not set, so that they work without a values file.
func (d *Deployment) chartValues(ep configdir.Endpoints) (map[string]map[string]any, error) {
	sel, err := release.ParseSelection([]byte(d.files[configdir.ReleasePath]))
	if err != nil {
		return nil, err
	}
	values := map[string]map[string]any{}
	if slices.Contains(sel.Charts, "rancher") {
		password, err := d.secret(rancherPasswordFile, 16)
		if err != nil {
			return nil, err
		}
		values["rancher"] = map[string]any{"hostname": ep.ServiceHost("rancher"), "bootstrapPassword": password}
	}
	return values, nil
}

// secret returns the secret kept in the state directory under name, generated on first use
// as size random bytes, hex encoded. Secrets must not change between renders: a node added
// later must get the same cluster token, Rancher the same bootstrap password.
func (d *Deployment) secret(name string, size int) (string, error) {
	path := filepath.Join(d.stateDir, name)
	data, err := os.ReadFile(path)
	if err == nil {
		return strings.TrimSpace(string(data)), nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	b := make([]byte, size)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	secret := hex.EncodeToString(b)
	if err := os.WriteFile(path, []byte(secret+"\n"), 0o600); err != nil {
		return "", err
	}
	return secret, nil
}

func describeImage(i spec.Image) string {
	if i.ID != "" {
		return i.ID
	}
	data, _ := json.Marshal(map[string]string{"owner": i.Owner, "name": i.Name})
	return "newest per architecture matching " + string(data)
}
