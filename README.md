# elemental-deploy

> **Proof of concept.** A mock of a future `suse/elemental-deploy`. Nothing here is a supported
> SUSE product, and the AWS flow has not been run end to end yet.

`elemental3-deploy` deploys a cluster on a cloud provider from an Elemental
[configuration directory](https://github.com/SUSE/elemental/blob/main/docs/configuration-directory.md):

1. it creates the infrastructure (network, load balancers, firewall) with Terraform or OpenTofu;
2. it renders the configuration as Ignition with `elemental3 render`'s library (`pkg/render`),
   adding what only the infrastructure knows: the API address, the public hostname, the token;
3. it boots prebuilt Elemental images with the rendered configuration as user data.

No image is built per cluster and no configuration is reimplemented in Terraform: the same
configuration directory works with `elemental3 customize` and with `elemental3-deploy`.

It is meant to run as `elemental3 deploy`, once `elemental3` runs `elemental3-<name>` binaries
for commands it does not know (like `kubectl` and `git` plugins). Until then, call it directly.

## Requirements

- Go 1.26, and Terraform >= 1.6 or OpenTofu (`TF_BIN` selects one; default: `terraform`, else `tofu`).
- Nothing else to check out: the Elemental code this builds against, including two unmerged pull
  requests, comes from a fork through `go.mod` (see below).
- `init` and `plan` read the release manifest from its registry (anonymous, or with your
  container registry credentials).
- Cloud credentials the usual way (e.g. `AWS_PROFILE`). They are never read from or written to `deploy.yaml`.
  No cloud CLI is needed, except to log in.
- podman, for `image build` (on macOS, podman machine).
- A prebuilt Elemental image for the release, per architecture, with the platform's
  `ignition.platform.id` in its kernel command line (see [Images](#images)).

```shell
make build     # build/elemental3-deploy, stamped with the Elemental version (see below)
make test
```

**How the unmerged Elemental code gets in:** `go.mod` replaces `github.com/suse/elemental/v3` with
a commit of the fork `github.com/rdoxenham/elemental` (branch `poc/deploy-base`): Elemental v3.1.0
plus

- [SUSE/elemental#685](https://github.com/SUSE/elemental/pull/685), `elemental3 render` /
  `pkg/render`, which renders every node's Ignition configuration, and
- [SUSE/elemental#684](https://github.com/SUSE/elemental/pull/684), rootless unpack: without it,
  rendering as a normal user fails with `failed to Lchown ... operation not permitted`.

Once both are merged and released, the `replace` goes and `go.mod` requires that release. To build
against a local Elemental checkout instead: `go mod edit -replace github.com/suse/elemental/v3=../elemental`.
Build mode's `customize` does not use this code: it runs from the Elemental container image
(`image.elementalImage`).

The binary must carry the version of the Elemental it renders with: `make build` stamps
`ELEMENTAL_VERSION`, by default `v3.1.0` (the fork's base; `ELEMENTAL_VERSION=... make build` to
override). An unstamped binary rejects current release manifests with `incompatible versions`.

## Usage

[`examples/`](examples) has the release manifest every test used, a Metal3 lab for the `metal3`
provider, a NICo lab for the `nico` provider, and cleanup scripts for test accounts; [examples/README.md](examples/README.md) walks
through a first cluster.

New here? Start with [Getting Started](docs/getting-started.md).

```shell
# 1. Create the cluster's configuration from a release
elemental3-deploy init --provider aws --region eu-west-1 \
  --release registry.suse.com/elemental/rke2/rke2-manifest \
  --control-planes 3 --pool worker=2:m7g.xlarge \
  --enable elemental-lifecycle-manager \
  --butane my-butane.yaml \
  --allow-from 203.0.113.0/24 \
  mycluster

# 2. Optionally adjust it: uncomment components in release.yaml, add Helm values, RKE2 settings...
# 3. Deploy
elemental3-deploy plan  -c mycluster
elemental3-deploy apply -c mycluster
elemental3-deploy watch -c mycluster          # or: apply --watch
elemental3-deploy kubeconfig -c mycluster -o mycluster.kubeconfig
elemental3-deploy destroy -c mycluster
```

`init` reads the release manifest (the newest version tag unless one is given) and writes:

- `release.yaml`: Kubernetes enabled, every chart and systemd extension of the release listed
  with its version and dependencies, the `--enable`d ones enabled and the others commented out.
  Enabling a feature later is uncommenting a line.
- `deploy.yaml`: region, node counts and instance types, and who may reach the cluster
  (`--allow-from`; default: nobody).
- `butane.yaml`, with `--butane`: extra OS configuration (users, SSH keys, files, units).

Nothing else is needed: no `install.yaml` (the image's build settings), no `kubernetes/` directory
unless you add Helm values or RKE2 settings. Without `--release`, `init` only adds `deploy.yaml` to an
existing configuration directory.

`plan` checks the configuration first and explains problems before anything is created:
`release.yaml` syntax, components the release does not have (with the list of those it has),
`install.yaml` settings that the prebuilt image decides, SSH keys that cannot be reached, a cluster
nobody may reach. It then renders the configuration (with placeholder endpoints before the first
`apply`), reports each node's user data size against the platform limit and shows the
infrastructure plan. Nodes are planned during `apply`, once the infrastructure exists. `apply`
and `destroy` ask for confirmation at each step unless `--yes` is given.

### deploy.yaml

`deploy.yaml` sits in the configuration directory and says where the cluster runs and how big it
is. Everything that runs on it stays in the Elemental configuration.

```yaml
cluster:
  name: demo                  # 1-20 characters: [a-z0-9-]
cloud:
  provider: aws
  region: eu-west-1
  # profile: sandbox          # optional: a profile of ~/.aws/config (may assume a role); default: the environment's
  # zones: [...]              # default: the first zones, up to 3 and at most one per control-plane node
network:
  vpcCIDR: 10.0.0.0/16        # default
  apiCIDRs: [203.0.113.0/24]  # may reach the Kubernetes API through the public load balancer
  ingressCIDRs: [0.0.0.0/0]   # may reach 80/443; empty lists mean nobody
controlPlane:
  count: 3                    # odd
  instanceType: m7i.xlarge
  diskSizeGB: 100             # default
pools:
  - name: gpu                 # nodes are named demo-gpu-01, ...
    count: 2
    instanceType: g6.xlarge
image:                        # optional, see Images
  id: ami-0123456789abcdef0
tags: {team: platform}
```

### The configuration directory

The configuration is used as is, with these differences:

- **Leave `network` and `nodes` out of `kubernetes/cluster.yaml`.** The deployment sets the
  network section (the internal load balancer as `apiVIP`, `apiVIPMode: external`) and the nodes
  come from `deploy.yaml`.
- **`install.yaml` is optional** and its settings (disk, bootloader, kernel command line, crypto
  policy) are not applied: they are built into the prebuilt image. Only its `schema` is used.
- **`network/` and `custom/scripts/` are not applied**, as with `elemental3 render`: the platform
  configures the network.
- **Variables** can be used in any file for values only the infrastructure knows:

  | Variable | Value |
  |---|---|
  | `${ELEMENTAL_DEPLOY_INGRESS_HOST}` | public hostname of the ingress load balancer, e.g. as a Helm chart's ingress host (on AWS a load balancer name has no wildcard subdomains: use it as is, or point your own DNS name at it) |
  | `${ELEMENTAL_DEPLOY_API_HOST}` | public hostname of the Kubernetes API |
  | `${ELEMENTAL_DEPLOY_CLUSTER_NAME}` | `cluster.name` |

  Other `${...}` references (e.g. in shell scripts) are left alone; an unknown `${ELEMENTAL_DEPLOY_*}`
  is an error.
- **Defaults for enabled charts**, for values only the deployment knows: Rancher gets the
  ingress hostname and a generated bootstrap password unless its values file sets them (see
  [Getting Started](docs/getting-started.md#charts-that-work-without-configuration)).
- **Platform settings:** on AWS, RKE2 uses Traefik (`ingress-controller: traefik` unless
  `server.yaml` sets another, which is warned about) and a Traefik configuration is added so that
  the public load balancer reaches it.
- **Token:** unless `kubernetes/config/server.yaml` sets `token`, a random token is generated once
  and kept in the state directory, so nodes added later can join.
- The public API hostname is added to `tls-san` in `server.yaml`.

Files on disk are never modified: all of this happens on an in-memory copy.

### Images

Until release manifests list their cloud images, `internal/images/images.yaml` (embedded in the
binary) maps a release manifest URI to an image per provider. `image` in `deploy.yaml` overrides it:

- `id`: one image for every node (all pools must have its architecture);
- `owner` and `name` (a pattern): the newest image matching each node's architecture, so
  x86_64 and arm64 pools can be mixed. This also works for regional copies and Marketplace AMIs.

### watch

`apply` ends once the nodes are created; the cluster then takes 10-30 minutes to come up.
`apply --watch`, or `elemental3-deploy watch` afterwards, follows it from your machine with the
cluster's admin credentials until it is usable:

- the Kubernetes API answers, and every node of `deploy.yaml` is Ready;
- every chart enabled in `release.yaml` is installed (its HelmChart job completed; failing jobs are
  named, they retry) and its Deployments, StatefulSets and DaemonSets are available (found by
  Helm's release annotation);
- every object of the manifests exists: those in `kubernetes/manifests/` and those deploy adds
  (e.g. the ingress `IPAddressPool`); remote manifests from `cluster.yaml` are not checked;
- Rancher, if enabled, answers `/ping` at its hostname, which also proves the ingress path.

Only changes are printed. It exits when the cluster is ready, or with what is missing after
`--timeout` / `--watch-timeout` (default 45 minutes). The API must be reachable from your machine: `network.apiCIDRs` on aws,
sshuttle for libvirt.

### kubeconfig

`elemental3-deploy kubeconfig` prints a cluster-admin kubeconfig (`-o <file>` writes it with mode
0600). It needs no access to the nodes: for a new cluster, deploy generates the RKE2 certificate
authorities before the first boot and gives them to the first server only (RKE2 uses CAs it finds
in `/var/lib/rancher/rke2/server/tls` on its first start; the other servers get them from the
cluster), and keeps them in the state directory to sign client certificates (`system:masters`,
valid one year; run the command again for a new one). The kubeconfig reaches the Kubernetes API at
its public address: on aws from `network.apiCIDRs`, on libvirt from the libvirt host.

Clusters deployed before this existed have their own CAs: copy `/etc/rancher/rke2/rke2.yaml` from a
control plane instead.

### State and secrets

State lives outside the configuration directory, in `$XDG_STATE_HOME/elemental-deploy/<cluster>`
(default `~/.local/state/...`, `--state-dir` to change), mode `0700`:

```
owner.json                      0600  the configuration directory and provider of the cluster
cluster-token                   0600
rancher-bootstrap-password      0600  when Rancher is enabled and its values do not set one
build-inputs.json               0600  checksums of the last image build's inputs (build mode), to explain rebuilds
pki/                            0700  the cluster's CAs (keys 0600): full control of the cluster
infra/  terraform.tfstate, elemental-deploy.auto.tfvars.json
nodes/  terraform.tfstate, elemental-deploy.auto.tfvars.json   (contains the rendered user data)
```

The nodes' state and variables contain the rendered configuration, including the token and any
registry credentials. Treat the whole directory as a secret. Remote backends are not supported yet.

The directory belongs to one cluster: `owner.json` records its configuration directory and
provider, and another configuration directory with the same `cluster.name` is refused while the
cluster exists. A successful `destroy` removes what deploy kept there, so a new cluster of the same
name gets a new token, CAs and Rancher password.

## Image modes

`image.mode` in `deploy.yaml` selects how nodes get their software and configuration:

- **`prebuilt`** (default): nodes boot a generic image built once per release, e.g. a cloud
  marketplace listing, and get the whole configuration at boot from `pkg/render`. This is the path
  marketplace deployments use.
- **`build`**: `elemental3 customize` builds an image for the cluster with the configuration
  embedded; nodes only get their hostname and role at boot. For users who want their own image,
  and platforms without a prebuilt one. The configuration is prepared exactly as for `prebuilt`
  (endpoints, token, platform settings, chart defaults); `install.yaml` is used, with the
  provider's `ignition.platform.id` added to the kernel command line.

| Provider | prebuilt | build |
|---|---|---|
| `aws` | yes | yes: a build host, S3 and a snapshot import make a private AMI (as in the AI Factory modules) |
| `gcp` | yes | yes (x86_64): a build host writes a disk, snapshotted into an image |
| `oci` | yes | yes: a build host uploads a qcow2 through pre-authenticated requests, imported as a custom image |
| `libvirt` | yes | yes, on the libvirt host |
| `metal3` | yes (an image URL) | not yet |
| `nico` | yes (a NICo operating system) | not yet |

A build runs when the configuration changes; scaling pools does not rebuild. After a failed
build, `elemental3-deploy apply --rebuild` builds again.

Generic images for prebuilt mode come from `elemental3-deploy image build`, and
`image upload` / `image delete` put them where clusters find them (an AMI, a Compute Engine image, an
OCI custom image, a pool volume); see
[docs/image-build.md](docs/image-build.md). Official images come from the release build system.

## Providers

- `aws`: below, and prerequisites in [docs/providers/aws.md](docs/providers/aws.md) (build mode needs
  a one-time openSUSE Leap 16 subscription in the AWS Marketplace).
- `gcp` (experimental): Compute Engine with internal and external passthrough load balancers, see
  [docs/providers/gcp.md](docs/providers/gcp.md).
- `oci` (experimental): Oracle Cloud with one public Network Load Balancer, see
  [docs/providers/oci.md](docs/providers/oci.md).
- `capi` (experimental): Cluster API with CAPRKE2 on a management cluster (e.g. Rancher with
  Turtles), Metal3 infrastructure, see [docs/providers/capi.md](docs/providers/capi.md).
- `metal3` (experimental): servers enrolled in a Metal3 management cluster (SUSE Edge style),
  provisioned with Ironic, see [docs/providers/metal3.md](docs/providers/metal3.md).
- `nico` (experimental): bare-metal servers managed by NVIDIA Infra Controller (NICo), provisioned
  as NICo instances through its REST API, see [docs/providers/nico.md](docs/providers/nico.md).
- `libvirt`: virtual machines on a libvirt host over SSH, see [docs/providers/libvirt.md](docs/providers/libvirt.md).

## AWS

- VPC with public and private subnets per zone, one NAT gateway, nodes in the private subnets
  without public addresses.
- Internal Network Load Balancer on a static address (host 10 of the first private subnet): the
  cluster's `apiVIP`. Elemental needs an IP there to write the nodes' join URL.
- Public Network Load Balancer: kubectl (6443) from `apiCIDRs`, 80/443 from `ingressCIDRs`.
  Services behind the ingress share its DNS name, or with `network.hostnames: sslip` get their own
  `<service>-<address>.sslip.io` names from an Elastic IP per zone (see
  [docs/providers/aws.md](docs/providers/aws.md#hostnames)).
- All control-plane nodes are targets of both; agents are not.
- Ingress: Traefik runs on the control planes with hostPorts 80/443 and accepts PROXY protocol
  from the VPC; the 80/443 target groups send it and health-check Traefik's `/ping` on 8080.
- User data is a small Ignition config whose `ignition.config.replace` source is the node's
  configuration, gzipped (Ignition on EC2 does not unzip user data itself, but accepts compressed
  config sources); EC2's limit is 16 KiB. A three-node Rancher cluster's first server uses about
  12.5 KiB. When any node's would exceed 16 KiB, every node instead fetches the shared configuration
  from a private, encrypted bucket of the cluster (`s3://…/cluster.ign`, verified by its SHA-512),
  keeping only its own files (hostname, role, the first server's CAs) inline; `plan` and `apply`
  say so. The bucket is reached through an S3 gateway endpoint in the VPC, and the nodes' role
  (attached only then) may read that one object, only through that endpoint. Instance metadata
  requires IMDSv2.
- A changed configuration or image never replaces running nodes (`ignore_changes`): Ignition only
  runs on first boot, and upgrades are Elemental's job. New nodes get the new configuration.

### AWS image builds

With `image.mode: build`, the image step:

- starts a build host (openSUSE Leap 16 from the AWS Marketplace: **subscribe once per account**,
  see [docs/providers/aws.md](docs/providers/aws.md#prerequisites), or the build fails with
  `OptInRequired`; `c6i.xlarge`, or `c6g.xlarge` for arm64 control planes) in a public subnet, with no
  inbound access, its script and the configuration inline in its user data;
- runs `elemental3 customize --type raw` for the control planes' architecture and uploads the
  raw image to a private bucket of the cluster (expired after a day); the host then powers off;
- imports it as an EBS snapshot (VM Import, with a `vmimport` role scoped to the bucket) and
  registers a private AMI the nodes boot.

`apply` creates the build host, follows the build (its console log and the bucket), then imports
the image in a second apply (15-30 minutes usually). A failed
build uploads the end of its log, which `apply` prints. The image is 8 GiB; Elemental grows the
root filesystem to each node's `diskSizeGB` at first boot.

## Known gaps

See [docs/design.md](docs/design.md#open-items).
