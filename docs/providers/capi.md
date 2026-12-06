# capi provider (Cluster API, CAPRKE2)

Deploys a cluster through Cluster API on a management cluster (e.g. Rancher 2.16 with Turtles):
elemental3-deploy renders the configuration directory and translates it into CAPI objects
(`Cluster`, `RKE2ControlPlane`, `RKE2ConfigTemplate`, `MachineDeployment`, and the
infrastructure provider's), applies them, and follows the cluster. CAPI then creates, scales and
replaces the machines; CAPRKE2 installs and configures RKE2 on them.

> Experimental. `metal3` infrastructure was developed against the lab of `examples/metal3-lab`;
> `aws` infrastructure is rendered but not validated (see the notes).

## How the configuration reaches the nodes

Each node boots a generic Elemental image (the same as the metal3 provider's, `image build
--provider metal3`) with CAPRKE2's Ignition bootstrap data, which carries, as
`additionalUserData`, the node's rendered Elemental configuration minus what CAPRKE2 owns:

- **CAPRKE2 owns RKE2**: Elemental images carry RKE2's artifacts and install script in
  `/opt/k8s/install`, and Elemental's first-boot `k8s-config-installer.service` (in the image)
  installs RKE2 into `/opt/rke2`, writes the image's RKE2 configuration as a `config.yaml.d`
  drop-in (which would override CAPRKE2's `config.yaml`) and starts `rke2-server`. On CAPI
  machines a drop-in with a condition that is never true switches that unit off, and the
  `/opt/install.sh` CAPRKE2 runs (`airGapped: true`) does the install part only: the same RKE2
  install script, no configuration, enabling or starting. CAPRKE2 writes the configuration
  (`serverConfig`: the configuration's `server.yaml` settings and TLS SANs; other settings as a
  `config.yaml.d` drop-in), the token, joining and start. Elemental's RKE2 configuration files
  (`server.yaml`, `init.yaml`, `agent.yaml`, `k8s_conf_deploy.sh`) are not sent.
- **Elemental installs the release's charts and manifests** on the control plane that
  initialised the cluster (`k8s-resource-installer.service`, as on every other provider). All
  control planes share one user data, so one Elemental `runtime.env` (`IS_INIT_NODE=true`); a
  drop-in adds a condition that `/etc/rancher/rke2/config.yaml` has no `server:`, which CAPRKE2
  gives only to joining control planes. Later control planes (scale-up, replacements in a
  rollout) therefore do not re-create charts or manifests deleted since. Workers get neither
  installer.
- **The node identity** comes from Metal3's metadata (config drive): hostname, node name and
  `metal3.io/uuid` node label (the BareMetalHost's UID), and the kubelet's provider ID,
  set before RKE2 starts. CAPM3 finds the node by that label and accepts only its own provider
  ID, `metal3://<namespace>/<host>/<machine>`, which it puts in the metadata as `providerid`.
  The preinstall writes it as a `config.yaml.d/40-metal3-provider-id.yaml` drop-in
  (`kubelet-arg+:`); otherwise RKE2's cloud controller would set `rke2://<node>` (and the older
  `metal3://<uuid>` form is rejected too).

## The API address (metal3)

`network.apiVIP` is the `Metal3Cluster` control-plane endpoint, held as on the metal3 and
libvirt providers: Elemental's managed VIP mode adds MetalLB, endpoint-copier-operator and its
`kubernetes-vip` Service (which endpoint-copier fills with the API servers). It answers once the
first control plane has installed them: CAPI, and joining control planes, wait for it. Until
Elemental installs the VIP charts first (see `docs/design.md`), that is after the release's
other charts, so a few minutes. `network.ingressVIP` goes to Traefik through MetalLB.

## deploy.yaml

```yaml
cloud:
  provider: capi
  capi:
    kubeconfig: ~/rancher.kubeconfig   # the management cluster
    namespace: fleet-default
    infrastructure:
      name: metal3
network:
  apiVIP: 192.168.125.20
  ingressVIP: 192.168.125.21
controlPlane:
  count: 1                             # hostSelector optional: CAPM3 picks available hosts
pools:
  - name: worker
    count: 2
    hostSelector: {matchLabels: {cluster-role: worker}}
image:
  mode: prebuilt
  id: http://192.168.125.1:8080/elemental-generic-rancher-rke2-1.37.2-metal3-x86_64.qcow2
  checksum: <sha256>
```

`init --provider capi --capi-infra metal3` writes it from `--capi-kubeconfig`,
`--capi-namespace`, `--api-vip`, `--ingress-vip`, `--image-id`, `--image-checksum`,
`--control-planes`, `--control-plane-selector` and `--pool <name>=<count>:<label>=<value>`.

`apply --dry-run [-o file]` renders the CAPI objects without applying them; `plan` lists them and
checks that the management cluster serves the CAPI, CAPRKE2 and infrastructure APIs. `kubeconfig`
uses the kubeconfig CAPI keeps for the cluster. `watch` (and `apply --watch`) waits until every
machine the configuration asks for (`controlPlane.count` and the pools' counts) is `Running` with
a node, logging each machine's phase as it changes, then until those nodes are `Ready` and the
charts and manifests are installed. `destroy` deletes the `Cluster`, and
CAPI everything under it.

## Notes

- Hosts are CAPI's: with metal3 infrastructure, CAPM3 claims enrolled BareMetalHosts (by
  `hostSelector`); `hosts:` lists are not used.
- `aws` infrastructure (CAPA) is not validated: the ingress hostname is a guess (CAPA creates the
  load balancer), so Rancher's default hostname is wrong there.
- The bootstrap data (Elemental's configuration, chart values and secrets included) lives in CAPI
  objects in the management cluster's namespace: anyone who may read them there can read it.

## Differences from a standard CAPRKE2 setup

Compared with CAPRKE2 + CAPM3 as upstream and SUSE Edge use them:

- **Charts and manifests are rolled out by Elemental, deliberately.** The first control plane's
  `k8s-resource-installer.service` installs the release's charts in order and then the
  manifests, the API VIP's (`k8s-vip.yaml`) included, exactly as in non-CAPI deployments. The
  usual CAPRKE2 way is files in RKE2's auto-deploy directory
  (`/var/lib/rancher/rke2/server/manifests/`), applied by every server. The cost of keeping
  Elemental's rollout: the VIP comes up only after the charts before it are installed, and if
  one fails (each is waited for up to 15 minutes) the script stops before the manifests: the
  VIP never comes up, and CAPI waits. `systemctl restart k8s-resource-installer` on that node
  retries.

## Open issues

- **RKE2 installation is bridged, not native.** CAPRKE2's `airGapped: true` expects RKE2's
  install script as `/opt/install.sh` and its artifacts in `/opt/rke2-artifacts`, as Edge Image
  Builder images ship them. Elemental images keep them in `/opt/k8s/install`, with a first-boot
  `k8s-config-installer.service` that also writes the image's RKE2 configuration and starts
  RKE2. The payload therefore switches that unit off (a drop-in with a condition that is never
  true) and supplies its own `/opt/install.sh` that runs the install step only. Both go away
  with an Elemental image option that lays RKE2 out the way CAPRKE2 expects and leaves out the
  first-boot installer: to propose upstream.
- **No static networking yet.** Nodes get their addresses by DHCP. Edge passes nmstate per host
  (BareMetalHost `preprovisioningNetworkDataName`, `Metal3DataTemplate` `networkData`, applied
  from the config drive's `network_data.json` at first boot).
