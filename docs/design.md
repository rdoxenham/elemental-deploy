# Design

## Goal

Deploy any Elemental release and configuration directory on a cloud provider, from prebuilt
images, without building an image per cluster and without reimplementing Elemental's
configuration in Terraform. It generalises the per-provider Terraform of the SUSE AI Factory
cloud providers project: the infrastructure modules stay, the AI Factory-specific configuration
module is replaced by `elemental3 render`.

## Shape

```
deploy.yaml + configuration directory
        │
        ▼
 infra root module ──outputs──▶ configdir.Prepare ──▶ pkg/render ──▶ user data ──▶ nodes root module
 (network, LBs,                 (endpoints, tls-san,   (Ignition per                (instances, LB
  firewall)                      token, ${vars})        node)                        targets)
```

- **Two root modules per provider, render in between.** The configuration needs values that only
  exist once the infrastructure does (load balancer names and addresses). Rendering in-process
  between two applies avoids a Terraform provider for rendering: nothing to publish to a registry,
  the renderer is always the Elemental version this binary is built with, and render warnings
  reach the user directly. The nodes module reads the infra outputs from the infra state
  (`terraform_remote_state`, local backend).
- **Terraform/OpenTofu is run, not embedded.** The root modules are embedded with `go:embed`,
  extracted to the state directory and run with the `terraform` or `tofu` binary (`TF_BIN`).
  A plain `os/exec` wrapper is enough for `init`, `plan`, `apply`, `destroy` and `output -json`,
  and works with both tools. Whether a SUSE product may run or bundle Terraform (BSL) or should
  standardise on OpenTofu (MPL) is a decision for SUSE, not this code.
- **The provider interface** (`internal/providers`) is small: variables for each root module, the
  infra outputs as endpoints, user data encoding and its limit, and the `deploy.yaml` template.
  Adding a provider is a package with two root modules.
- **Out of tree.** `elemental3`'s command line is in `internal/`, so another module cannot add a
  command to it. This repository builds `elemental3-deploy`; a small, generic change to
  `elemental3` (run `elemental3-<name>` from `PATH` for unknown commands; built-in commands always
  win) makes it `elemental3 deploy`. Only `pkg/render` is imported.

## Decisions

- **The configuration directory stays Elemental's.** Cluster shape (pools, instance types, CIDRs)
  is in `deploy.yaml`; everything that runs on the cluster is in the configuration directory and
  works with `customize` too. `network` and `nodes` in `cluster.yaml` are rejected rather than
  silently overridden.
- **Substitution is opt-in and narrow**: only `${ELEMENTAL_DEPLOY_*}` names are replaced, an
  unknown one is an error, everything else (shell variables in scripts) is untouched.
- **The cluster token is generated once and persisted.** Elemental generates (and logs) a random
  token on every render when `server.yaml` has none, so a re-render for a new node would give it a
  token the cluster does not know.
- **Running nodes are never replaced by a re-render or a newer image.** Ignition only runs on first
  boot; changing user data on a running node would do nothing but trigger a replacement.
- **Image lookup is a stand-in** (`internal/images/images.yaml`) with the shape the release manifest
  could adopt: per provider, a name pattern and owner rather than image IDs, resolved per node
  architecture. Moving to the release manifest only changes where the lookup reads from.
- **The render platform** is the control plane's architecture. It only selects the variant of the
  release manifest image; the rendered configuration is the same for x86_64 and arm64 nodes.
- **AWS networking** follows the AI Factory AWS module: an internal NLB on a static private
  address as `apiVIP` (Elemental only writes a join URL for an IP), a public NLB for kubectl and
  ingress, `preserve_client_ip = false` against hairpinning.

- **`init` builds the configuration from the release manifest**, not from `elemental3 init`'s
  image-building template: what a release offers (charts, extensions, versions, dependencies) is
  listed in the generated `release.yaml`, so selecting features is uncommenting lines. The same
  manifest data checks `release.yaml` before every `plan` and `apply`.

- **The release manifest is the only source of components.** `release.yaml` selects from it;
  deploy never adds a chart. What deploy adds is configuration: values for enabled charts that
  only the deployment knows (`configdir.Values.ChartValues`, filled only where the user's values
  file is silent), and per-provider platform settings (`providers.Platform`) that make the cluster
  work with the infrastructure, such as the ingress controller matching the load balancer.
- **kubeconfig without node access**: deploy generates the RKE2 CAs (the set RKE2 accepts from
  disk on the first server's first start: server, client, request-header, etcd peer and server
  CAs, and the service-account key) and adds them to the init node's Ignition in both image
  modes; it signs `system:masters` client certificates with the client CA. Only new clusters get
  them: CAs are never invented for a cluster whose nodes already exist. Cost on AWS: about 3.5
  KiB of the init node's 16 KiB user data.
- **Large configurations on AWS** go to a per-cluster bucket (OpenShift's bootstrap approach):
  every node's user data becomes a `pkg/render` `ClusterURL` pointer (`s3://` URL + SHA-512) plus its
  own files. Chosen automatically when any node's user data would exceed the limit, for all nodes
  at once. The node role may read the one object only through the VPC's S3 gateway endpoint
  (a condition on the role rather than a bucket policy, so that Terraform can still manage it).
- **Generated secrets are persisted** in the state directory (cluster token, Rancher bootstrap
  password): every render must produce the same values, or later nodes and re-renders diverge.
- **AWS ingress** follows the AI Factory AWS module: Traefik on the control planes with
  hostPorts and PROXY protocol trusted from the VPC, target groups with `proxy_protocol_v2` and a
  health check on Traefik's `/ping` (8080).

- **Two image modes, one configuration.** `prebuilt` (render into user data; the marketplace
  path, and the reason `pkg/render` exists) and `build` (`customize` with the configuration
  embedded; nodes get a hostname and role only, like the AI Factory modules). Both prepare the
  configuration the same way; only delivery differs. A provider may add an `image` root module
  between infra and nodes; its `image_id` output becomes the nodes' image.
- **AWS build mode** ports the AI Factory build chain as the AWS `image` root module: build host
  with inline user data, raw image to a private bucket, `aws_ebs_snapshot_import`, `aws_ami`.
  Differences: the host has no SSH access and powers off after the upload (it is not a bastion),
  a failed build uploads its log tail for `apply` to print, and `--rebuild` replaces the
  persisted rebuild counter of `deploy.sh --rebuild`.
- **libvirt provider** (libvirt over SSH, usually a remote host): Elemental's managed VIP mode
  (MetalLB, added by Elemental itself) instead of cloud load balancers, an ingress address from
  MetalLB for Traefik (as the AI Factory Harvester module does), Ignition through QEMU `fw_cfg`,
  builds on the libvirt host over SSH.
- **One user data encoding for the clouds**: aws, gcp and oci all get a small Ignition config whose
  `ignition.config.replace` source is the whole configuration, gzipped (`providers.CompressedConfig`).
  Ignition unzips config sources on every platform, user data on none of these three; compressing
  the whole config is far smaller than compressing each file.
- **No cloud CLIs at runtime** (2026-12-06): image uploads, following image builds, emptying the
  OCI build bucket and the OCI session refresh use the AWS SDK, Google's REST clients and the OCI
  SDK, with the credentials `deploy.yaml` selects (`cloud.profile`). Build-mode waits moved out of
  Terraform `local-exec`: the image root is applied twice (build host, then — once deploy saw the
  build finish — the import), gated by its `ready_build` variable, with `moved` blocks for existing
  state. What remains is OpenTofu/Terraform and its providers, and the CLIs' browser logins.
  The binary grew from 37 to 113 MB (81 MB stripped), the EC2 client being the largest part.
- **metal3 provider** (2026-12-06): BareMetalHosts are enrolled by an admin and only
  provisioned and deprovisioned by elemental3-deploy, so they are not Terraform resources (a
  `destroy` must not delete them): the provider manages them from Go (`providers.NodesManager`)
  through a small Kubernetes client (`internal/kube`, kubeconfig with a certificate or a token),
  with a label, an annotation and a consumer reference marking a cluster's hosts. Its infra root
  only records the VIPs. Prebuilt images only (a URL and a checksum).
- **capi provider** (2026-12-06): no Terraform: the provider renders Cluster API objects
  (`Cluster`, `Metal3Cluster`, `RKE2ControlPlane`, `Metal3MachineTemplate`/`Metal3DataTemplate`,
  `MachineDeployment`/`RKE2ConfigTemplate`) and server-side applies them to a management cluster
  (`providers.ManifestProvider`); CAPRKE2 owns RKE2's configuration, joining and start, CAPM3
  claims enrolled hosts by `hostSelector`. Each node's rendered Elemental Ignition is translated
  into Butane `additionalUserData`, minus Elemental's RKE2 configuration step; the charts and
  manifests (the API VIP's included) keep Elemental's own rollout, on the initialising control
  plane, for consistency with the other providers. See docs/providers/capi.md for what differs
  from a standard CAPRKE2 setup and the open issues.
- **Platform files on control planes** (`Infra.ServerFiles`): what the infrastructure needs on the
  nodes behind its load balancers is written through each control plane's own Ignition config, in
  both image modes, so the user's `butane.yaml` and the image stay untouched (GCP's local routes).

## Upstream findings

- Elemental requires `elemental-lifecycle-manager` whenever Kubernetes is enabled (validation
  `lcmrequired`); `init` enables it and `plan` explains it. A release manifest field marking
  required charts would let tools learn this from the release instead.
- `file://` manifest URIs are always resolved inside the configuration directory, even absolute
  ones; `init` copies a local manifest there.

- `config.Parse` requires `install.yaml` for its `schema` field, although rendering uses nothing
  else from it. `pkg/render` could default the schema; until then deploy adds `schema: v0` in memory.
- The release manifest check runs only when rendering; a public "what does this release offer"
  API (what `release-info` prints) would save tools from reading the manifest themselves.
- Rendering logs `Kubernetes config file '' does not exist` for each absent optional RKE2 config file.

- `pkg/render` users must stamp `github.com/suse/elemental/v3/version.version` at build time, or the
  release manifest check fails with `incompatible versions`. Upstream could fall back to the module
  version from the build info when Elemental is used as a library.
- Rendering as a normal user needs SUSE/elemental#684 (rootless unpack of the release manifest image).
- Plugin dispatch in `elemental3` (above), to make this `elemental3 deploy`.
- Release manifests listing cloud images per provider and architecture.

## Release findings

- SUSE AI Factory 2.4.0 (`aif-operator-2.4.0`): its core platform `rke2-manifest:1.36.4-13.1` boots,
  but console login with a Butane-configured password failed (an Ignition issue of that older SLES,
  fixed with the 1.37 core on SLES 16.1). Its Rancher 2.14.3 requires Kubernetes `< 1.36.0-0`, so it
  cannot install on that core's RKE2 1.36.4.
- No Rancher Prime release supports Kubernetes 1.37 yet (2.15.x: `< 1.37.0-0`); the community
  2.16.0 does (`< 1.38.0-0`). Checking chart `kubeVersion` constraints at plan time would catch
  such mismatches before deploying.

- Ignition on EC2 (SLES 16.1) does not decompress gzipped user data (`invalid character '\x1f'`):
  cloud-init does, which is what the AI Factory build host relies on. The nodes' user data is
  therefore a small config with a gzip-compressed `ignition.config.replace` data URL.

## Open items

- **libvirt provider: first end-to-end run passed** (2026-12-05, openSUSE Tumbleweed host, build
  mode, one control plane): image built on the host with rootless podman, Ignition through `fw_cfg` from the default pool
  with SELinux enforcing, API on the
  managed VIP, Traefik on the ingress VIP. Host prerequisites found on the way are in
  docs/providers/libvirt.md. Scaling out passed too: adding a worker pool did not rebuild the
  image or touch the control plane, and the worker joined through the VIP with the persisted
  token. Prebuilt mode passed too: one generic qcow2 (release + ignition.platform.id=qemu, no
  cluster configuration) as a shared pool volume (`image.id: volume:<name>`), and a cluster of
  three control planes and two workers deployed from it with the whole configuration rendered
  at boot, the local equivalent of a marketplace image with user data. Build mode with a user
  `install.yaml` (`cryptoPolicy: fips`, extra kernel arguments, `raw.diskSize: 64G`) passed: FIPS
  mode and policy active on the nodes, the user's kernel arguments kept with
  `ignition.platform.id=qemu` appended, the node disk at the requested size. `kubeconfig` passed: the API's serving certificate is issued by
  the pre-generated server CA (`CN=lab-server-ca@elemental-deploy`), and a kubeconfig signed
  without node access authenticates as `elemental-deploy-admin` in `system:masters`. Not yet run: scale-down;
  HA failover is Elemental's MetalLB + endpoint-copier-operator setup and was not re-tested.
- **AWS: build mode run end to end** (eu-west-2): build host, snapshot import, AMI, nodes booting
  RKE2 with the compressed Ignition wrapper. `image build` + `image upload` produced a generic AMI;
  a prebuilt deployment from it is next.
- **GCP: build mode run end to end** (2026-12-05, europe-west2, one `e2-standard-4` control plane, Rancher 2.16 on RKE2 1.37.2): image built and snapshotted, API and Rancher through the external load balancer (local route before RKE2), ready in under 6 minutes. Three control planes (`e2-standard-2`) joined through the internal VIP too, so the apiVIP route after rke2-server is up works as intended (joins took ~2-3 minutes each on the small machines). Prebuilt mode from an `image upload`ed image passed too. **OCI: run end to end** (2026-12-05, uk-london-1, session token auth): build mode, then prebuilt with three control planes from an `image upload`ed image (API up within a minute of the nodes). Found on the way: the namespace lookup returned empty with a compartment (now asked without), the capability schema CLI commands were misnamed, and OCI refuses a firmware override at launch: an uploaded image without its UEFI schema boots BIOS and never starts (plan now warns). Both ported 2026-12-05. Unit tests, the rendering integration test and
  `tofu validate` of all six roots pass. From the AI Factory modules, with these differences: the
  compressed Ignition wrapper instead of per-file compression (OCI: ~16 KiB of the 30 KiB base64
  budget for a three-node Rancher cluster); no SSH keys in OCI metadata; GCP's local routes come
  as a script and an `rke2-server` drop-in on control planes (per-node files, both modes) instead
  of units in the image's butane; GCP's VPC MTU is 1500 rather than lowering canal's MTU; the GCP
  build host reports through its serial console (read with gcloud) instead of guest attributes,
  and has no public address; the OCI build host sits in the private subnet and uploads its log
  through a PAR. Unverified details to watch on the first runs: GCP — `ExecStartPost` of
  rke2-server (Type=notify) firing once a joining server is up, gVNIC on uploaded images; OCI —
  the OCI CLI capability-schema commands in `image upload`, availability domains listed with a
  compartment OCID, the destroy-time bucket emptying. No object-storage fallback for oversized
  configurations on either yet; GCP builds are x86_64 only; every node boots one image (pools
  must share the control plane's architecture).
- **Bare metal through Metal3: spike passed** (2026-12-06, lab: SUSE Edge
  Metal3 chart on a one-node management cluster deployed by elemental3-deploy, sushy-tools
  Redfish BMCs for libvirt VMs). Enrolment (registering, inspecting through the agent ISO on
  virtual media, available) took ~3 minutes per host. An Elemental qcow2 built with
  `ignition.platform.id=openstack`, set as the BareMetalHost's `image` with an Ignition config as
  `userData`, was written by Ironic and configured itself at first boot from the `config-2`
  partition Ironic adds (hostname, files, root password); the root filesystem grew to the disk.
  So the cloud model carries over: a generic image plus per-node user data, `pkg/render`
  unchanged. Note: the config drive stays on the disk (64 MiB partition) with the user data,
  secrets included, as cloud user data stays readable from the metadata service.
- **FIPS with prebuilt images**: FIPS is built into the image (`fips-mode-setup` and `fips=1` on
  the kernel command line), so prebuilt mode needs a FIPS image variant per release and
  architecture. Today `cryptoPolicy: fips` only warns in prebuilt mode (build mode applies it).
- **Quieter output**: deploy passes Terraform's output through. A concise default could use the
  `-json` event stream (`plan -out` → summary and our own prompt → `apply <plan> -json`, one line
  per finished resource, provisioner output and errors kept), with today's output under `--debug`.
- **Fewer prompts**: ask only when a plan replaces or destroys something (`plan -out`, then the
  plan's actions from `show -json`; creations and in-place updates proceed), `destroy` always;
  shares the plan-file flow with the quieter output above.
- **Scale-down** removes instances without draining or removing the Kubernetes node.
- **Existing VPCs, remote state backends, more providers** (Harvester next, reusing the libvirt
  provider's MetalLB VIPs; then Azure; exoscale, vultr and evroc need two-pass applies).
- **No AWS-side cost or quota checks** before apply.
- **Own DNS zones** (`network.domain`, Route 53 / Cloud DNS / OCI DNS): records for the API and a
  wildcard for the ingress, in place of load balancer names and sslip.io, with the API name in the
  certificate. Today users point their own records at the load balancer and set chart hostnames.
- **Configuration size:** AWS falls back to a private config bucket (`pkg/render`'s `ClusterURL`).
  OCI (30 KiB) has no fallback yet: a short-lived read PAR would work but is a bearer URL; GCP's
  256 KiB makes one unnecessary.
