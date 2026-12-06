# Examples

What the providers were developed and tested with, to retrace those steps.

| Directory | What |
|---|---|
| [`manifests/`](manifests) | `rancher-rke2-1.37.2.yaml`: a release manifest with the RKE2 1.37.2 core platform, cert-manager and Rancher 2.16 (community: no Rancher Prime release supports Kubernetes 1.37 yet). Every test used it. |
| [`metal3-lab/`](metal3-lab) | A Metal3 lab on one libvirt host: a management cluster with the SUSE Edge `metal3` chart, sushy-tools Redfish BMCs, and VMs posing as bare-metal servers, for the `metal3` provider. |
| [`cleanup/`](cleanup) | Scripts that remove what tests left in a GCP project or an OCI compartment, so that nothing keeps costing money. |

## A first cluster

The commands below assume the repository is cloned to `~/elemental-deploy` and built there
(`make build`, giving `~/elemental-deploy/build/elemental3-deploy`); adjust the paths if yours is
elsewhere. `init` copies the `file://` manifest into the configuration directory.

```shell
# libvirt: virtual machines on a KVM host over SSH (docs/providers/libvirt.md)
~/elemental-deploy/build/elemental3-deploy init --provider libvirt --libvirt-uri qemu+ssh://<user>@<kvm-host>/system \
  --release file://$HOME/elemental-deploy/examples/manifests/rancher-rke2-1.37.2.yaml --enable rancher --enable cert-manager --image-mode build lab
cd lab && ~/elemental-deploy/build/elemental3-deploy apply --watch
```

The other providers take the same `--release`, see `docs/providers/<provider>.md`:

```shell
~/elemental-deploy/build/elemental3-deploy init --provider aws --region eu-west-2 --release file://$HOME/elemental-deploy/examples/manifests/rancher-rke2-1.37.2.yaml --enable rancher --enable cert-manager \
  --allow-from "$(curl -s https://checkip.amazonaws.com)/32" --image-mode build aws-test
~/elemental-deploy/build/elemental3-deploy init --provider gcp --project <project> --region europe-west2 --release file://$HOME/elemental-deploy/examples/manifests/rancher-rke2-1.37.2.yaml ... gcp-test
~/elemental-deploy/build/elemental3-deploy init --provider oci --region <region> --compartment <compartment OCID> --release file://$HOME/elemental-deploy/examples/manifests/rancher-rke2-1.37.2.yaml ... oci-test
```

Prebuilt mode instead (the marketplace path): build a generic image, upload it, and set
`image.mode: prebuilt` and `image.id` in `deploy.yaml` (docs/image-build.md):

```shell
~/elemental-deploy/build/elemental3-deploy image build --provider aws --release file://$HOME/elemental-deploy/examples/manifests/rancher-rke2-1.37.2.yaml -o ~/images
~/elemental-deploy/build/elemental3-deploy image upload ~/images/elemental-generic-rancher-rke2-1.37.2-aws-x86_64.vmdk --region eu-west-2 --create-role
```

Tests ran with small clusters (one or three control planes, up to two workers); on a GCP free
trial account, mind its 8 vCPU limit (`--control-plane-type e2-standard-2`).
