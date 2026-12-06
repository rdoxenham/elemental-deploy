# AWS provider

Deploys a cluster on Amazon EC2. Everything is created by `elemental3-deploy`: the VPC, subnets,
internet and NAT gateways, an internal and a public Network Load Balancer, security groups, and
the nodes; with `image.mode: build` also a private bucket, two IAM roles, a build host and the AMI.
No landing zone, SSH key or pre-built AMI is needed for build mode.

## Prerequisites

1. **An account where you may create** VPCs, internet and NAT gateways, Elastic IPs, load balancers,
   instances, snapshots, AMIs, S3 buckets and IAM roles (with `iam:PassRole`). Organization policies
   (denied regions, required tags, no internet gateways) are the usual blockers in managed accounts.
2. **AWS credentials** where `elemental3-deploy` runs (`AWS_PROFILE`, SSO, environment variables,
   an instance role): OpenTofu/Terraform and elemental3-deploy's own calls (image builds, `image
   upload`) use them through the AWS SDK; the AWS CLI is not needed, except to log in
   (`aws sso login`). Optionally, `cloud.profile` in `deploy.yaml` names the profile of `~/.aws/config` the cluster
   uses, so that it always goes to its own account whatever the shell exports; the profile may
   assume a role (`role_arn` and `source_profile`). Credentials never go in `deploy.yaml`; access
   keys given as environment variables (e.g. in CI) take precedence over the profile.
   `image upload` and `image delete` take `--profile`.

   ```shell
   aws sts get-caller-identity
   ```

3. **vCPU quota** for "Running On-Demand Standard instances" in the region: the nodes, plus 4 for the
   build host while it builds (build mode). And one Elastic IP (NAT gateway).

   ```shell
   aws service-quotas get-service-quota --region <region> --service-code ec2 \
     --quota-code L-1216C47A --query 'Quota.Value'
   ```

4. **Build mode only: subscribe to openSUSE Leap 16 in the AWS Marketplace**, once per account. The
   build host runs the openSUSE project's Leap 16 image (owner `679593333241`), a free Marketplace
   listing. Without the subscription the image step fails with `OptInRequired`. Subscribe in the AWS
   Marketplace console (search "openSUSE Leap 16", "Continue to Subscribe", accept the terms), then
   check with a dry run, which starts nothing:

   ```shell
   ami=$(aws ec2 describe-images --region <region> --owners 679593333241 \
     --filters 'Name=name,Values=openSUSE-Leap-16*' Name=architecture,Values=x86_64 \
     --query 'sort_by(Images,&CreationDate)[-1].ImageId' --output text)
   aws ec2 run-instances --dry-run --region <region> --image-id "$ami" --instance-type c6i.xlarge
   ```

   `DryRunOperation` means the subscription is in place; `OptInRequired` means it is not yet (it can
   take a few minutes after subscribing). Use `architecture,Values=arm64` and `c6g.xlarge` for arm64
   control planes. `jumphost_image` in the image module selects another AMI.

## Configuration delivery

Nodes get their configuration as Ignition user data, limited to 16 KiB by EC2. When it does not
fit (large Helm values, many charts, a big `butane.yaml`), the shared configuration goes to the
cluster's config bucket and the user data points at it, as OpenShift does for its bootstrap node:

- the bucket (`<cluster>-config-<account>-<region>`) is private, encrypted (SSE-S3), TLS-only, and
  deleted with the cluster;
- the VPC has an S3 gateway endpoint, so the nodes reach it without the internet;
- the nodes' instance profile (only attached when the bucket is used) may read `cluster.ign` and
  nothing else, and only through that endpoint: its credentials are useless outside the VPC;
- Ignition verifies the object against the SHA-512 in the user data.

## Access

`network.apiCIDRs` (Kubernetes API, 6443) and `network.ingressCIDRs` (80, 443) filter the public
load balancer; `--allow-from "$(curl -s https://checkip.amazonaws.com)/32"` in `init` allows your
current address. `elemental3-deploy kubeconfig` then works from your machine directly. Nodes have
no public address and no SSH access.

## Hostnames

By default the services behind the ingress share the public load balancer's DNS name: Rancher is
`https://<cluster>-public-<id>.elb.<region>.amazonaws.com`, and a second service with its own
hostname would have to share it (AWS gives a load balancer one name, and no wildcard).

`network.hostnames: sslip` gives the public load balancer an Elastic IP per zone and names the
services after the first one, `<service>-<address>.sslip.io` (`rancher-198.51.100.7.sslip.io`), as on
GCP, OCI and libvirt. Cross-zone load balancing reaches every control plane from that address; only
an outage of that zone's load balancer node takes the names down. The Kubernetes API keeps the load
balancer's DNS name (every zone). It needs one Elastic IP per zone (the default quota is 5 per
region, one more is the NAT gateway's), and switching an existing cluster replaces its public load
balancer.

For production, use your own DNS: point a record of your zone at the load balancer's name and set
the chart's hostname in its values file (e.g. Rancher's `hostname`); deploy only fills in values
that are not set.

## Cost

Roughly, while a single-node cluster runs: one NAT gateway, two Network Load Balancers and the node
(e.g. `m7i.xlarge`), plus EBS; during a build, the build host (`c6i.xlarge`, stopped after the
upload) and the raw image in S3 (expired after a day). `destroy` removes everything; check with:

```shell
aws resourcegroupstaggingapi get-resources --region <region> \
  --tag-filters Key=elemental-cluster,Values=<cluster> --query 'ResourceTagMappingList[].ResourceARN'
```
