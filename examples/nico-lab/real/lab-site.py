#!/usr/bin/env python3
"""Turn NICo's Tilt stack into the lab's zero-DPU site (stage B). Run on nico-ctl:

    lab-site.py <values.yaml> <Tiltfile> <lab prefix, e.g. 192.168.126> <nico-ctl address>

values.yaml (nico-api's site config and the DHCP hook):
  - the admin network moves from 192.168.64.0/18, which contains the lab's /24, to 10.64.0.0/18:
    NICo refuses overlapping network prefixes;
  - the lab's /24 becomes a HostInband network (the servers' NICs and their BMCs, as NICo's
    "shared HostInband" topology for hosts without managed DPUs), addresses from .50;
  - the site explorer ignores DPUs and gives hosts without DPUs HostInband admin attachments;
  - the DHCP hook sends the lab's DNS (the libvirt host), and nico-ctl as provisioning server;
  - BMCs without a Redfish SessionService (sushy-tools) get basic auth.
Tiltfile: machine-a-tron and its services are not deployed (nor the SSH console, which waits
for machine-a-tron).

Safe to run again; prints what it changed. Exits 1 if NICo's files no longer look as expected.
"""
import re
import sys

values_path, tilt_path, prefix, nico_ip = sys.argv[1:5]
gateway = f"{prefix}.1"
changed = []


def need(cond, what):
    if not cond:
        sys.exit(f"lab-site: {what}: NICo's Tilt files have changed upstream; edit them by hand")


values = open(values_path).read()

# 1. The admin network.
if 'prefix = "192.168.64.0/18"' in values:
    values = values.replace('prefix = "192.168.64.0/18"', 'prefix = "10.64.0.0/18"', 1)
    values = values.replace('gateway = "192.168.64.1"', 'gateway = "10.64.0.1"', 1)
    changed.append("admin network 192.168.64.0/18 -> 10.64.0.0/18")
need('prefix = "10.64.0.0/18"' in values, "the [networks.admin] prefix")

# 2. The site explorer.
m = re.search(r"(?m)^( *)\[site_explorer\]\n", values)
need(m, "the [site_explorer] table")
indent = m.group(1)
if "dpu_policy" not in values:
    add = f'{indent}dpu_policy = "ignore"\n{indent}admin_segment_type_non_dpu = true\n'
    values = values[: m.end()] + add + values[m.end():]
    changed.append('site_explorer: dpu_policy = "ignore", admin_segment_type_non_dpu = true')

# 3. The lab's HostInband network, after the admin network's table.
if "[networks.lab-inband]" not in values:
    m = re.search(r"(?m)^( *)\[networks\.admin\]\n(?:\1[^\[\n].*\n)*", values)
    need(m, "the [networks.admin] table")
    i = m.group(1)
    block = (f"\n{i}# The lab: servers and their BMCs (sushy-tools) on one network, no DPUs.\n"
             f"{i}[networks.lab-inband]\n{i}type = \"hostinband\"\n{i}prefix = \"{prefix}.0/24\"\n"
             f"{i}gateway = \"{gateway}\"\n{i}mtu = 1500\n{i}reserve_first = 50\n")
    values = values[: m.end()].rstrip("\n") + "\n" + block + "\n" + values[m.end():]
    changed.append(f"HostInband network lab-inband {prefix}.0/24 (gateway {gateway}, from .50)")

# 3b. sushy-tools has no Redfish SessionService: NICo's BMC proxy then uses basic auth (sushy
#     checks none). Real BMCs (GB200's included) have one: lab only. A top-level key, so before
#     the first table.
if "allow_bmc_basic_auth_fallback" not in values:
    m = re.search(r"(?m)^( *)allow_insecure_discovery = true\n", values)
    need(m, "allow_insecure_discovery in the site config")
    values = values[: m.end()] + f"{m.group(1)}allow_bmc_basic_auth_fallback = true\n" + values[m.end():]
    changed.append("allow_bmc_basic_auth_fallback = true (sushy-tools has no SessionService)")

# 4. The DHCP hook: DNS and NTP from the libvirt host, PXE from nico-ctl.
for key, value in (("nameservers", gateway), ("ntpServer", gateway), ("provisioningServer", nico_ip)):
    pat = re.compile(rf"(?m)^(\s+{key}: )(\S+)$")
    m = pat.search(values)
    need(m, f"the DHCP hook parameter {key}")
    if m.group(2) != value:
        values = values[: m.start(2)] + value + values[m.end(2):]
        changed.append(f"DHCP hook {key}: {value}")
open(values_path, "w").write(values)

# 5. No machine-a-tron.
tilt = open(tilt_path).read()
for res in ("nico-dhcp-machine-a-tron", "nico-machine-a-tron-dhcp-relay", "nico-machine-a-tron",
            "nico-machine-a-tron-ssh", "nico-ssh-console-rs"):
    line = f"    '{res}',\n"
    start = tilt.find("enabled_resources = [")
    need(start >= 0, "enabled_resources")
    end = tilt.find("]", start)
    if line in tilt[start:end]:
        tilt = tilt[:start] + tilt[start:end].replace(line, "", 1) + tilt[end:]
        changed.append(f"Tilt: {res} not deployed")
open(tilt_path, "w").write(tilt)

for c in changed:
    print(f"lab-site: {c}")
if not changed:
    print("lab-site: already the lab's site")
