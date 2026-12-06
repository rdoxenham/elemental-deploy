# Getting Started

This walks through creating a cluster configuration and checking it, without creating anything
on a cloud provider yet.

## 1. Create the configuration

`init` creates a configuration directory from a release manifest:

```shell
elemental3-deploy init --provider aws --region eu-west-1 \
  --release registry.suse.com/elemental/rke2/rke2-manifest mycluster
```

Without a tag, the newest version of the release is used, and written to `release.yaml` so that
the cluster stays on it. The directory contains:

```
mycluster/
├── release.yaml   # what runs: the release and the components enabled from it
└── deploy.yaml    # where it runs and how big it is
```

Optional flags fill in the same files: `--control-planes`, `--control-plane-type`,
`--pool <name>=<count>:<instance type>`, `--enable <component>`, `--allow-from <cidr>` and
`--butane <file>`. Run `elemental3-deploy init --help` for all of them. Everything can be changed
later by editing the files.

## 2. Choose what runs: release.yaml

Every Helm chart and systemd extension of the release is listed, with its version and the
components it needs:

```yaml
manifestURI: oci://registry.suse.com/elemental/rke2/rke2-manifest:1.37.2
components:
  kubernetes: {}
  helm:
    # - chart: metallb                           # 307.0.3+up0.16.1
    - chart: elemental-lifecycle-manager         # 0.2.0, required by Elemental, needs cert-manager, elemental-lifecycle-manager-crds, system-upgrade-controller
    # - chart: cert-manager                      # v1.20.3
```

Enable a component by uncommenting its line. Components it needs are enabled automatically.
`elemental-lifecycle-manager` is always enabled: Elemental requires it with Kubernetes.

The release manifest decides what is available; `release.yaml` only selects from it. A
release manifest on disk (`--release file:///path/manifest.yaml`) is copied into the directory,
as Elemental resolves `file://` manifests inside it.

### Charts that work without configuration

Some charts need values only the deployment knows. When `release.yaml` enables them, deploy fills
in the values the configuration does not set:

| Chart | Value | Default |
|---|---|---|
| `rancher` | `hostname` | `rancher-<ingress address>.sslip.io` on libvirt, gcp and oci; the ingress load balancer's hostname on aws |
| `rancher` | `bootstrapPassword` | generated once, kept in the state directory (`rancher-bootstrap-password`) |

The `apply` that creates the cluster ends with Rancher's address and where to find the password
(after the cluster is up, with `--watch`); later `apply`s do not repeat it. To choose them yourself,
reference a values file in `release.yaml` and set them there; deploy only adds the keys it lacks:

```yaml
  helm:
    - chart: rancher
      valuesFile: rancher.yaml   # kubernetes/helm/values/rancher.yaml
```

```yaml
hostname: rancher.example.com
bootstrapPassword: <at least 12 characters>
```

## 3. Choose where it runs: deploy.yaml

`deploy.yaml` sets the region, the control-plane nodes, any agent pools and the image. Two
settings decide who can reach the cluster through its public load balancer:

```yaml
network:
  apiCIDRs: [203.0.113.0/24]      # Kubernetes API (kubectl), port 6443
  ingressCIDRs: [203.0.113.0/24]  # ingress, ports 80 and 443
```

Both are empty unless `--allow-from` is given: nobody can reach the cluster from outside until
they are set.

## 4. Optional configuration

All of these are optional; add them only when needed:

| Path | Purpose |
|---|---|
| `butane.yaml` | Extra OS configuration: users, SSH keys, files, systemd units ([Butane](https://coreos.github.io/butane/)) |
| `kubernetes/helm/values/<file>` | Helm values for a chart, referenced with `valuesFile: <file>` on its line in `release.yaml` |
| `kubernetes/config/server.yaml` | RKE2 server settings, e.g. `cni: calico` |
| `kubernetes/config/agent.yaml` | RKE2 agent settings |

Where the configuration needs the cluster's public address, e.g. an ingress hostname in Helm
values, use these variables. They are replaced when the configuration is rendered:

| Variable | Value |
|---|---|
| `${ELEMENTAL_DEPLOY_INGRESS_HOST}` | Public hostname of the ingress load balancer |
| `${ELEMENTAL_DEPLOY_API_HOST}` | Public hostname of the Kubernetes API |
| `${ELEMENTAL_DEPLOY_CLUSTER_NAME}` | `cluster.name` from `deploy.yaml` |

Leave out what the deployment provides: the `network` section and the nodes of
`kubernetes/cluster.yaml`, the `network/` directory and `install.yaml` (the prebuilt image
decides its disk, bootloader, kernel command line and crypto policy).

## 5. Check the configuration

```shell
cd mycluster
elemental3-deploy plan
```

`plan` checks the configuration and renders it before anything is created:

- `release.yaml` parses, and every enabled component is in the release;
- settings that a deployment does not apply are pointed out;
- the configuration of every node fits the platform's user data limit.

It then shows what Terraform would create. To run only the checks, without Terraform or cloud
credentials, use `TF_BIN=true elemental3-deploy plan`. The image lookup still needs an `image`
entry in `deploy.yaml`, until release manifests list their images.

## 6. Deploy

```shell
elemental3-deploy apply --watch     # or apply, then: elemental3-deploy watch
elemental3-deploy kubeconfig -o mycluster.kubeconfig
elemental3-deploy destroy
```

`apply` returns once the machines exist; `--watch` (or `watch`) follows the cluster until the API,
every node, every chart and Rancher are up.

See the [README](../README.md) for how a deployment works, its state and its secrets.
