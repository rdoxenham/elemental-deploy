#!/usr/bin/env python3
# Copyright © 2026 SUSE LLC
# SPDX-License-Identifier: Apache-2.0
"""A stand-in for an NVIDIA Infra Controller (NICo) site, backed by libvirt VMs.

Two of NICo's services, on one port:

nico-pxe (crates/pxe in NVIDIA/infra-controller):
  * Clients are identified by the source address of the connection, as nico-pxe does.
  * GET /api/v0/pxe/boot.ipxe returns the instance's custom iPXE script ONCE (NICo's default
    one-time custom iPXE), then "exit", so the firmware boots the next device: the disk. The
    script sets ${base-url} and ${tenant-cloudinit-url} as nico-pxe does, then renders the
    operating system like the kernel-initrd template: kernel + initrd + kernel_params.
  * GET /api/v0/cloud-init/tenant/{user-data,meta-data,vendor-data,network-config}: the
    NoCloud data source. user-data is the instance's user data, passed through as is.
  * GET /public/blobs/<path>: boot artifacts. PUT and DELETE below /public/blobs/clusters/:
    where elemental3-deploy puts a cluster configuration too large for the user data.

The REST API (v2, the part elemental3-deploy and CAPNICo use), for one org and tenant:
  GET  /v2/org/<org>/nico/tenant/current
  GET  /v2/org/<org>/nico/operating-system/<id>
  GET  /v2/org/<org>/nico/instance/type/<id>[?includeAllocationStats=true]
  GET  /v2/org/<org>/nico/machine, /machine/<id>
  GET  /v2/org/<org>/nico/instance[?vpcId=&name=&pageNumber=&pageSize=], /instance/<id>
  POST /v2/org/<org>/nico/instance        allocates a machine, stores the user data, arms the
                                           one-time iPXE and power-cycles the VM
  DELETE /v2/org/<org>/nico/instance/<id> powers the VM off, wipes its disk, frees the machine
Instances go Pending -> Provisioning (custom iPXE served) -> Ready (the installed system's
Ignition fetched the user data). Errors are {"source": "nico", "message": ...} as NICo's.

State, in --state:
  machines.json                the machines (written by 04-hosts.sh): id, vm, mac, ip, diskGB,
                               instanceTypeId, labels
  os.json                      the operating system: {"id", "kernel", "initrd", "kernel_params"}
  nico/instances.json          the instances (kept across restarts)
  instances/<ip>/user-data     an instance's user data, meta its "instance-id hostname",
  instances/<ip>/armed         present while its one-time custom iPXE is pending
  events.log                   every request: time, client, path, outcome
"""

import argparse
import json
import os
import shutil
import subprocess
import sys
import threading
import time
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import parse_qs, urlsplit

ARGS = None
LOCK = threading.RLock()
MAX_USER_DATA = 32 * 1024  # NICo's MaxUserDataBytes
TENANT = "lab-tenant"


def now():
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())


def log_event(ip, path, outcome):
    line = f"{time.strftime('%Y-%m-%dT%H:%M:%S')} {ip} {path} {outcome}\n"
    with open(Path(ARGS.state) / "events.log", "a") as f:
        f.write(line)
    sys.stderr.write(line)


# --- state -------------------------------------------------------------------------------------

def machines():
    p = Path(ARGS.state) / "machines.json"
    return json.loads(p.read_text()) if p.exists() else []


def operating_system():
    return json.loads((Path(ARGS.state) / "os.json").read_text())


def instances_file():
    return Path(ARGS.state) / "nico" / "instances.json"


def load_instances():
    p = instances_file()
    return json.loads(p.read_text()) if p.exists() else {}


def save_instances(insts):
    p = instances_file()
    p.parent.mkdir(parents=True, exist_ok=True)
    tmp = p.with_suffix(".tmp")
    tmp.write_text(json.dumps(insts, indent=2))
    tmp.replace(p)


def instance_dir(ip):
    return Path(ARGS.state) / "instances" / ip


def instance_by_ip(insts, ip):
    for inst in insts.values():
        if inst["_ip"] == ip and inst["status"] not in ("Terminating", "Terminated"):
            return inst
    return None


def set_status(inst, status, message):
    inst["status"] = status
    inst["updated"] = now()
    inst["statusHistory"].append({"status": status, "message": message, "created": now()})


def public(inst):
    """The instance as the API returns it (without the lab's private fields)."""
    return {k: v for k, v in inst.items() if not k.startswith("_")}


def machine_view(m, insts):
    used = next((i for i in insts.values() if i.get("machineId") == m["id"]
                 and i["status"] not in ("Terminated",)), None)
    status = "Ready"
    if used:
        status = "Reset" if used["status"] == "Terminating" else "InUse"
    return {
        "id": m["id"], "siteId": "lab-site", "instanceTypeId": m["instanceTypeId"],
        "instanceId": used["id"] if used else None, "tenantId": TENANT if used else None,
        "vendor": "QEMU", "productName": "libvirt VM " + m["vm"], "labels": m.get("labels", {}),
        "machineInterfaces": [{"macAddress": m["mac"], "ipAddresses": [m["ip"]]}],
        "status": status, "isUsableByTenant": True,
    }


# --- libvirt -----------------------------------------------------------------------------------

def virsh(*args, check=False):
    r = subprocess.run(["virsh", "-c", ARGS.libvirt_uri, *args], capture_output=True, text=True)
    if check and r.returncode != 0:
        raise RuntimeError(f"virsh {' '.join(args)}: {r.stderr.strip()}")
    return r


def power_cycle(m):
    """Off and on, as NICo's power cycle through the BMC."""
    virsh("destroy", m["vm"])
    virsh("start", m["vm"], check=True)


def cleanup(inst_id, m):
    """Releases a machine, as NICo does when an instance is deleted: off, disk wiped."""
    try:
        virsh("destroy", m["vm"])
        vol = m["vm"] + ".qcow2"
        virsh("vol-delete", "--pool", ARGS.pool, vol)
        virsh("vol-create-as", ARGS.pool, vol, f"{m.get('diskGB', 40)}G", "--format", "qcow2", check=True)
        shutil.rmtree(instance_dir(m["ip"]), ignore_errors=True)
        log_event(m["ip"], "machine " + m["id"], "cleaned")
    except Exception as e:  # noqa: BLE001 - reported in the log; the instance is gone either way
        log_event(m["ip"], "machine " + m["id"], f"cleanup failed: {e}")
    with LOCK:
        insts = load_instances()
        insts.pop(inst_id, None)
        save_instances(insts)


# --- REST API ----------------------------------------------------------------------------------

class APIError(Exception):
    def __init__(self, status, message):
        super().__init__(message)
        self.status, self.message = status, message


def create_instance(req):
    for field in ("name", "tenantId", "vpcId"):
        if not req.get(field):
            raise APIError(400, f"`{field}` is required")
    if req["tenantId"] != TENANT:
        raise APIError(400, "tenantId does not match the current tenant")
    if req["vpcId"] != ARGS.vpc:
        raise APIError(400, f"VPC {req['vpcId']} not found")
    os_def = operating_system()
    if req.get("operatingSystemId") != os_def["id"]:
        raise APIError(400, f"Operating System {req.get('operatingSystemId')} not found")
    if bool(req.get("instanceTypeId")) == bool(req.get("machineId")):
        raise APIError(400, "exactly one of instanceTypeId or machineId is required")
    if bool(req.get("autoNetwork")) == bool(req.get("interfaces")):
        raise APIError(400, "exactly one of autoNetwork or interfaces is required")
    user_data = req.get("userData") or ""
    if len(user_data.encode()) > MAX_USER_DATA:
        raise APIError(400, f"`userData` must not exceed {MAX_USER_DATA // 1024} KiB")

    with LOCK:
        insts = load_instances()
        if any(i["name"] == req["name"] and i["status"] != "Terminated" for i in insts.values()):
            raise APIError(409, f"an Instance named {req['name']} exists already")
        busy = {i.get("machineId") for i in insts.values()}
        selector = req.get("machineLabelSelector") or {}
        if req.get("machineId"):
            m = next((m for m in machines() if m["id"] == req["machineId"]), None)
            if m is None:
                raise APIError(400, f"Machine {req['machineId']} not found")
            if m["id"] in busy:
                raise APIError(400, "Machine is assigned to an Instance")
            if any(m.get("labels", {}).get(k) != v for k, v in selector.items()):
                raise APIError(400, "Machine specified in request does not match machineLabelSelector")
        else:
            candidates = [m for m in machines()
                          if m["instanceTypeId"] == req["instanceTypeId"] and m["id"] not in busy
                          and all(m.get("labels", {}).get(k) == v for k, v in selector.items())]
            if not any(m["instanceTypeId"] == req["instanceTypeId"] for m in machines()):
                raise APIError(400, f"Instance Type {req['instanceTypeId']} not found")
            if not candidates:
                raise APIError(400, "No Machines are available for specified Instance Type")
            m = sorted(candidates, key=lambda m: m["id"])[0]

        inst_id = str(uuid.uuid4())
        inst = {
            "id": inst_id, "name": req["name"], "description": req.get("description"),
            "tenantId": TENANT, "siteId": "lab-site", "vpcId": req["vpcId"],
            "instanceTypeId": m["instanceTypeId"], "machineId": m["id"],
            "operatingSystemId": req["operatingSystemId"], "userData": user_data,
            "phoneHomeEnabled": bool(req.get("phoneHomeEnabled")), "labels": req.get("labels") or {},
            "autoNetwork": bool(req.get("autoNetwork")),
            "interfaces": [{"vpcId": req["vpcId"], "isPhysical": True, "macAddress": m["mac"],
                            "ipAddresses": [m["ip"]]}],
            "sshKeyGroupIds": req.get("sshKeyGroupIds") or [],
            "status": "Pending", "statusHistory": [], "created": now(), "updated": now(),
            "_ip": m["ip"],
        }
        set_status(inst, "Pending", "Instance is being created")
        d = instance_dir(m["ip"])
        shutil.rmtree(d, ignore_errors=True)
        d.mkdir(parents=True)
        (d / "user-data").write_text(user_data)
        (d / "meta").write_text(f"{inst_id} {req['name']}\n")
        (d / "armed").touch()
        insts[inst_id] = inst
        save_instances(insts)
    try:
        power_cycle(m)
    except RuntimeError as e:
        with LOCK:
            insts = load_instances()
            set_status(insts[inst_id], "Error", f"power cycle failed: {e}")
            save_instances(insts)
    log_event(m["ip"], "instance " + req["name"], f"created on machine {m['id']} ({m['vm']})")
    return public(inst)


def delete_instance(inst_id):
    with LOCK:
        insts = load_instances()
        inst = insts.get(inst_id)
        if inst is None:
            raise APIError(404, f"Instance {inst_id} not found")
        if inst["status"] != "Terminating":
            set_status(inst, "Terminating", "Instance is being deleted")
            save_instances(insts)
            m = next(m for m in machines() if m["id"] == inst["machineId"])
            threading.Thread(target=cleanup, args=(inst_id, m), daemon=True).start()
    return {"message": "Instance deletion has been initiated"}


def instance_type(type_id, with_stats):
    ms = [m for m in machines() if m["instanceTypeId"] == type_id]
    if not ms:
        raise APIError(404, f"Instance Type {type_id} not found")
    busy = {i.get("machineId") for i in load_instances().values()}
    used = sum(1 for m in ms if m["id"] in busy)
    t = {"id": type_id, "name": type_id, "siteId": "lab-site", "status": "Ready"}
    if with_stats:
        t["allocationStats"] = {"total": len(ms), "assigned": len(ms), "used": used,
                                "unused": len(ms) - used, "unusedUsable": len(ms) - used,
                                "maxAllocatable": len(ms) - used}
    return t


def api(method, rest, query, body):
    """rest is the path below /v2/org/<org>/nico."""
    q = {k: v[0] for k, v in query.items()}
    if method == "GET" and rest == "/tenant/current":
        return 200, {"id": TENANT, "org": ARGS.org, "orgDisplayName": "NICo lab"}
    if method == "GET" and rest.startswith("/operating-system/"):
        os_def = operating_system()
        if rest.split("/")[-1] != os_def["id"]:
            raise APIError(404, "Operating System not found")
        return 200, {"id": os_def["id"], "name": os_def["id"], "type": "Templated iPXE",
                     "ipxeTemplateId": "kernel-initrd", "status": "Ready"}
    if method == "GET" and rest.startswith("/instance/type/"):
        return 200, instance_type(rest.split("/")[-1], q.get("includeAllocationStats") == "true")
    if method == "GET" and rest == "/machine":
        insts = load_instances()
        return 200, [machine_view(m, insts) for m in sorted(machines(), key=lambda m: m["id"])]
    if method == "GET" and rest.startswith("/machine/"):
        m = next((m for m in machines() if m["id"] == rest.split("/")[-1]), None)
        if m is None:
            raise APIError(404, "Machine not found")
        return 200, machine_view(m, load_instances())
    if method == "GET" and rest == "/instance":
        items = [public(i) for i in sorted(load_instances().values(), key=lambda i: i["created"])
                 if (not q.get("vpcId") or i["vpcId"] == q["vpcId"]) and (not q.get("name") or i["name"] == q["name"])]
        size = int(q.get("pageSize", 0) or 0) or len(items) or 1
        page = int(q.get("pageNumber", 1) or 1)
        return 200, items[(page - 1) * size: page * size]
    if method == "GET" and rest.startswith("/instance/"):
        inst = load_instances().get(rest.split("/")[-1])
        if inst is None:
            raise APIError(404, "Instance not found")
        return 200, public(inst)
    if method == "POST" and rest == "/instance":
        return 201, create_instance(body or {})
    if method == "DELETE" and rest.startswith("/instance/"):
        return 202, delete_instance(rest.split("/")[-1])
    raise APIError(404, f"no route {method} {rest}")


# --- nico-pxe ----------------------------------------------------------------------------------

def boot_script(ip):
    armed = instance_dir(ip) / "armed"
    if not armed.exists():
        return "local", (
            "#!ipxe\n"
            f"echo NICo lab: no pending custom iPXE for {ip}, exiting to the next boot device\n"
            "exit\n"
        )
    os_def = operating_system()
    armed.unlink()  # one-time, as NICo's custom iPXE unless alwaysBootWithCustomIpxe is set
    with LOCK:
        insts = load_instances()
        inst = instance_by_ip(insts, ip)
        if inst and inst["status"] == "Pending":
            set_status(inst, "Provisioning", "Booting the operating system's custom iPXE")
            save_instances(insts)
    base = f"{ARGS.url}/public/blobs/"
    return "custom", (
        "#!ipxe\n"
        f"set base-url {base}\n"
        f"set nico-service-url {ARGS.url}\n"
        "set tenant-cloudinit-url ${nico-service-url}/api/v0/cloud-init/tenant/\n"
        f"kernel ${{base-url}}{os_def['kernel']} initrd=initrd {os_def['kernel_params']}\n"
        f"initrd --name initrd ${{base-url}}{os_def['initrd']}\n"
        "boot\n"
    )


def user_data_fetched(ip):
    """The installed system's Ignition fetched its user data: the instance is ready."""
    with LOCK:
        insts = load_instances()
        inst = instance_by_ip(insts, ip)
        if inst and inst["status"] in ("Pending", "Provisioning"):
            set_status(inst, "Ready", "Instance is ready")
            save_instances(insts)


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args):  # events.log instead
        pass

    def send_body(self, data, status=200, ctype="text/plain"):
        self.send_response(status)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(data)

    def send_text(self, body, status=200):
        self.send_body(body.encode(), status)

    def send_json(self, obj, status=200):
        self.send_body(json.dumps(obj).encode(), status, "application/json")

    def body(self):
        n = int(self.headers.get("Content-Length") or 0)
        return self.rfile.read(n) if n else b""

    def do_HEAD(self):
        self.do_GET()

    def do_GET(self):
        self.route()

    def do_POST(self):
        self.route()

    def do_PUT(self):
        self.route()

    def do_DELETE(self):
        self.route()

    def route(self):
        ip = self.client_address[0]
        parts = urlsplit(self.path)
        path = parts.path

        org_prefix = f"/v2/org/{ARGS.org}/nico"
        if path.startswith("/v2/org/"):
            if ARGS.token and self.headers.get("Authorization") != f"Bearer {ARGS.token}":
                log_event(ip, f"{self.command} {path}", "401")
                return self.send_json({"source": "nico", "message": "an access token is required"}, 401)
            raw = self.body()
            try:
                if not path.startswith(org_prefix):
                    raise APIError(403, f"not a member of the org of {path}")
                body = json.loads(raw) if raw else None
                status, out = api(self.command, path[len(org_prefix):] or "/", parse_qs(parts.query), body)
            except APIError as e:
                status, out = e.status, {"source": "nico", "message": e.message}
            except json.JSONDecodeError:
                status, out = 400, {"source": "nico", "message": "malformed request body"}
            if self.command != "GET" or status >= 400:
                log_event(ip, f"{self.command} {path[len(org_prefix):]}", str(status))
            return self.send_json(out, status)

        if self.command == "GET" or self.command == "HEAD":
            return self.pxe(ip, path)

        clusters = "/public/blobs/clusters/"
        if path.startswith(clusters) and self.command in ("PUT", "DELETE"):
            root = (Path(ARGS.blobs) / "clusters").resolve()
            f = (root / path[len(clusters):]).resolve()
            if root not in f.parents:
                return self.send_text("forbidden\n", 403)
            if self.command == "PUT":
                data = self.body()
                f.parent.mkdir(parents=True, exist_ok=True)
                f.write_bytes(data)
                os.chmod(f, 0o644)
                log_event(ip, f"PUT {path}", f"{len(data)} bytes")
                return self.send_text("", 201)
            existed = f.exists()
            f.unlink(missing_ok=True)
            log_event(ip, f"DELETE {path}", "deleted" if existed else "404")
            return self.send_text("", 204 if existed else 404)
        self.send_text("method not allowed\n", 405)

    def pxe(self, ip, path):
        inst_dir = instance_dir(ip)
        if path == "/api/v0/pxe/boot.ipxe":
            kind, script = boot_script(ip)
            log_event(ip, path, kind)
            return self.send_text(script)

        prefix = "/api/v0/cloud-init/tenant/"
        if path.startswith(prefix):
            doc = path[len(prefix):]
            if doc == "user-data":
                f = inst_dir / "user-data"
                body = f.read_text() if f.exists() else "{}"
                log_event(ip, path, f"{len(body)} bytes" if f.exists() else "none")
                if f.exists():
                    user_data_fetched(ip)
                return self.send_text(body)
            if doc == "meta-data":
                meta = (inst_dir / "meta").read_text().split() if (inst_dir / "meta").exists() else ["unknown", "unknown"]
                log_event(ip, path, "ok")
                return self.send_text(f"instance-id: {meta[0]}\nlocal-hostname: {meta[1]}\n")
            if doc in ("vendor-data", "network-config"):
                log_event(ip, path, "empty")
                return self.send_text("")
            return self.send_text("not found\n", 404)

        blobs = "/public/blobs/"
        if path.startswith(blobs):
            root = Path(ARGS.blobs).resolve()
            f = (root / path[len(blobs):]).resolve()
            if root not in f.parents or not f.is_file():
                log_event(ip, path, "404")
                return self.send_text("not found\n", 404)
            size = f.stat().st_size
            log_event(ip, path, f"{size} bytes")
            self.send_response(200)
            self.send_header("Content-Type", "application/octet-stream")
            self.send_header("Content-Length", str(size))
            self.end_headers()
            if self.command != "HEAD":
                with open(f, "rb") as src:
                    shutil.copyfileobj(src, self.wfile, 1 << 20)
            return

        log_event(ip, path, "404")
        self.send_text("not found\n", 404)


def main():
    global ARGS
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--listen", required=True, help="address:port")
    p.add_argument("--url", required=True, help="this service's URL as clients reach it")
    p.add_argument("--state", required=True)
    p.add_argument("--blobs", required=True)
    p.add_argument("--org", default="lab", help="the REST API's org")
    p.add_argument("--vpc", default="vpc-lab", help="the tenant's VPC")
    p.add_argument("--token", default="", help="bearer token the REST API requires (default: none)")
    p.add_argument("--libvirt-uri", default="qemu:///system")
    p.add_argument("--pool", default="default", help="libvirt storage pool of the machines' disks")
    ARGS = p.parse_args()
    os.makedirs(Path(ARGS.state) / "instances", exist_ok=True)
    host, port = ARGS.listen.rsplit(":", 1)
    ThreadingHTTPServer((host, int(port)), Handler).serve_forever()


if __name__ == "__main__":
    main()
