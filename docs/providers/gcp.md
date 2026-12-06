# GCP provider

Deploys a cluster on Google Compute Engine, as the AI Factory GCP module does. Everything is
created by `elemental3-deploy`: a custom-mode VPC with one regional subnet, Cloud Router and Cloud
NAT on a reserved address, two passthrough Network Load Balancers, firewall rules and the nodes;
with `image.mode: build` also a build host, a disk, a snapshot and the image.

> Experimental: not yet run end to end.

## Prerequisites

1. **A project** with the Compute Engine API enabled, where you may create networks, addresses,
   load balancers, instances, disks, snapshots and images (e.g. Compute Admin):

   ```shell
   gcloud services enable compute.googleapis.com --project <project>
   ```

2. **Application Default Credentials**: OpenTofu/Terraform and elemental3-deploy's own calls (image
   builds, `image upload`) use them. gcloud is only needed to log in:

   ```shell
   gcloud auth login
   gcloud auth application-default login
   ```

   `cloud.project` in `deploy.yaml` selects the project. Credentials never go in `deploy.yaml`.

   **Another account** (e.g. a personal one next to a work one): `cloud.profile` selects a separate
   gcloud configuration directory, with its own login and Application Default Credentials. A name
   means `~/.config/gcloud-<name>`; a path is used as it is. Log in to it once:

   ```shell
   export CLOUDSDK_CONFIG=~/.config/gcloud-personal
   gcloud auth login
   gcloud auth application-default login
   unset CLOUDSDK_CONFIG
   ```

   With `profile: personal` in `deploy.yaml`, every command for the cluster uses its Application
   Default Credentials (Terraform through `GOOGLE_APPLICATION_CREDENTIALS`), whatever the shell's own
   gcloud setup is; `image upload` and `image delete` take `--profile personal`.

3. **Quota** in the region for the nodes' CPUs (per machine family, e.g. `N2_CPUS`), their disks
   (`SSD_TOTAL_GB`), and two static external addresses (the external load balancer and Cloud NAT).
   Build mode adds an `e2-standard-4` and 110 GB of disk while it builds.

## Network

- One regional subnet (`network.vpcCIDR`, default `10.0.0.0/16`) with MTU 1500, what RKE2's canal
  is set up for. Nodes have no public address; Cloud NAT is their way out.
- **Internal** passthrough load balancer on host 10 of the subnet: the cluster's `apiVIP` (6443,
  9345). Nodes join and reach the API through it.
- **External** passthrough load balancer on a reserved address: kubectl (6443) from `apiCIDRs`,
  80/443 from `ingressCIDRs`. Its `sslip.io` names are the API host and the ingress host
  (`rancher-<address>.sslip.io` for Rancher), so nothing needs DNS.
- Backends: one unmanaged instance group per zone holding the control planes.
- Passthrough load balancers keep the client address, so the firewall rules name the clients:
  `apiCIDRs`, `ingressCIDRs`, Google's health check ranges, and the Cloud NAT address (agents reach
  services behind the ingress, e.g. Rancher, through it).
- They also deliver packets with their own address as destination, which the guest must accept.
  On Google's images the guest agent adds local routes; Elemental does not run it, so
  `elemental3-deploy` gives every control plane a script and an `rke2-server` drop-in
  (`/etc/systemd/system/rke2-server.service.d/50-elemental-deploy-local-routes.conf`): the external
  address is routed locally before RKE2 starts, the `apiVIP` once `rke2-server` is up, so that a
  joining control plane reaches the existing servers rather than itself. Both modes get them.
- Ingress: Traefik on the control planes (hostPorts 80/443), health-checked on its `/ping`
  entrypoint (8080). No PROXY protocol: the client address is kept anyway.

## Configuration delivery

The user data (the `user-data` metadata value Ignition reads) is the compressed Ignition wrapper
also used on AWS; a value holds 256 KiB, far more than a configuration needs. Nodes hold no service
account and call no Google API.

## Images

- `prebuilt`: `image.id` is an image name, self link, or family path
  (`projects/<project>/global/images/family/<family>`); `image.owner` and `image.name` are a
  project and a family. Every node boots the same image, so pools must use the control plane's
  architecture. Images need the `UEFI_COMPATIBLE` and `GVNIC` guest OS features (`image upload`
  sets them): nodes use gVNIC.
- `build` (x86_64 only): a build host (openSUSE Leap, no public address, no service account) gets
  the script and the configuration in its metadata, runs `elemental3 customize --type raw`, writes
  the image onto a blank disk attached to it and powers off. Terraform snapshots the disk and makes
  an image of it. `apply` prints the build's log from the serial console. A build
  runs in the first cluster zone and stays there: changing `cloud.zones` later (e.g. after a
  stockout) does not rebuild the image. The image
  is 10 GiB; Elemental grows the root filesystem to each node's `diskSizeGB`.

The build host's metadata holds the configuration, secrets included: anyone who may read the
project's instances can read it, as with node user data.

## Access

`elemental3-deploy kubeconfig` and `watch` reach the API at `https://<address>.sslip.io:6443`
from `apiCIDRs`. Nodes have no SSH access from outside.

## Cost

While a cluster runs: the nodes and their disks, two forwarding rules each for the load balancers
(five rules), Cloud NAT, and two static addresses. During a build, the build host (stopped after
the build) and its disks. `destroy` removes everything; check with:

```shell
gcloud compute instances list --project <project> --filter labels.elemental-cluster=<cluster>
gcloud compute addresses list --project <project> --filter labels.elemental-cluster=<cluster>
```
