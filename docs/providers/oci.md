# OCI provider

Deploys a cluster on Oracle Cloud Infrastructure, as the AI Factory OCI module does. Everything is
created by `elemental3-deploy`: a VCN with a public and a private subnet, internet and NAT
gateways, network security groups, a public Network Load Balancer on a reserved address and the
nodes; with `image.mode: build` also a bucket, pre-authenticated requests, a build host and a
custom image.

> Experimental: not yet run end to end.

## Prerequisites

1. **A compartment** where you may create networking, load balancers, instances, Object Storage
   buckets and custom images. `cloud.compartment` is its OCID.
2. **Credentials** in `~/.oci/config`; `cloud.profile` selects a profile (default `DEFAULT`). Either
   an API key (`oci setup config`: user OCID, key file, fingerprint) or a session token from a
   browser login, as with SSO (`oci session authenticate`: the profile has a `security_token_file`
   and no `user`). elemental3-deploy detects which and sets Terraform's `auth` accordingly; its own
   calls use the OCI SDK. A session token lasts an hour: `apply`, `destroy` and `image upload` check
   it first (an expired one fails before anything is created, with the login command) and refresh
   it every 10 minutes while they run (as `oci session refresh` does), so an image build and import
   longer than an hour goes through. Refreshing works up to 24 hours after the browser login; then
   log in again (the OCI CLI is only needed for that):

   ```shell
   oci session authenticate --profile-name <profile> --region <region>
   ```

   `image upload` and `image delete` take `--profile`.

3. **Service limits** in the region for the nodes' shapes (e.g. `VM.Standard.E5.Flex` cores and
   memory), one reserved public IP and one Network Load Balancer. Build mode adds a
   `VM.Standard.E5.Flex` (2 OCPUs, 16 GB) while it builds.

## Network

- The VCN (`network.vpcCIDR`) is split in a public half (load balancer) and a private half (nodes,
  no public address, egress through the NAT gateway). Subnets are regional; nodes spread over the
  availability domains (`cloud.zones`: `ad-1`... default: the first ones, up to 3) and within each
  over its three fault domains.
- One public Network Load Balancer on a reserved address serves the API (6443), the supervisor
  (9345) and the ingress (80, 443). That address is the cluster's `apiVIP`: nodes join through it,
  reaching it through the NAT gateway. Its `sslip.io` names are the API host and the ingress host
  (`rancher-<address>.sslip.io` for Rancher).
- No listener preserves the client address (control planes dial the load balancer they back); its
  network security group filters clients: `apiCIDRs` on 6443, `ingressCIDRs` on 80/443, and the NAT
  gateway's address on every port.
- Ingress: Traefik on the control planes (hostPorts 80/443), health-checked on its `/ping`
  entrypoint (8080).

## Configuration delivery

Instance metadata is limited to 32000 bytes, with `user_data` in base64. The user data is the
compressed Ignition wrapper also used on AWS; a three-node Rancher cluster's first server uses
about 16 KiB of the 30 KiB budget. There is no fallback to Object Storage for larger configurations
yet. No SSH keys are put in the metadata: Elemental reads users and keys from `butane.yaml`.

## Images

- `prebuilt`: `image.id` is an image OCID. Every node boots the same image, so pools must use the
  control plane's architecture. The image must boot with UEFI: Elemental images have an EFI system
  partition only, imported images default to BIOS, and OCI does not allow overriding the firmware
  at launch. `image upload` sets the image's capability schema to UEFI; `plan` and `apply` warn when
  the image has none in the compartment.
- `build`: a build host (Oracle Linux 9 in the private subnet, no credentials) gets the script and
  the configuration in its user data, runs `elemental3 customize --type raw`, converts the result to
  qcow2 and uploads it to the cluster's bucket through write-only pre-authenticated requests, with
  its log every minute (`apply` prints it). Terraform imports it as a custom image and sets it to
  UEFI. The image is 10 GiB; Elemental grows the root filesystem to each node's `diskSizeGB` (at
  least 50, OCI's smallest boot volume).

## Access

`elemental3-deploy kubeconfig` and `watch` reach the API at `https://<address>.sslip.io:6443`
from `apiCIDRs`. Nodes have no SSH access from outside.

## Cost

While a cluster runs: the nodes and their boot volumes, the Network Load Balancer, the NAT gateway
and the reserved address. During a build, the build host (stopped after the upload) and the qcow2
in the bucket. `destroy` removes everything; check with:

```shell
oci search resource structured-search --query-text \
  "query all resources where (freeformTags.key = 'elemental-cluster' && freeformTags.value = '<cluster>')"
```
