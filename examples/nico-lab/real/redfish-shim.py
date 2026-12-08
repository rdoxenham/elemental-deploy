#!/usr/bin/env python3
"""The lab BMC's Redfish endpoint: sushy-tools behind it, with what NICo reads and sushy-tools
does not serve. Everything else passes through unchanged.

    redfish-shim.py --listen <bmc ip> --port 443 --cert <crt> --key <key>
                    --upstream http://127.0.0.1:<port> --mac <bmc mac>

Added:
  - --serial as the SerialNumber of the system and of every chassis, where sushy-tools gives
    none or its template's: NICo derives the machine's ID from them, and matches the expected
    machine's chassis serial (the VM's SMBIOS serial is the same, for Scout);
  - the manager's EthernetInterfaces: one interface, the BMC's, with --mac (the expected
    machine's BMC identity) and the --listen address. NICo requires them;
  - an empty UpdateService/FirmwareInventory when sushy-tools answers 404 for it.
"""
import argparse
import http.client
import json
import re
import ssl
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlsplit

HOP = {"connection", "keep-alive", "transfer-encoding", "content-length", "host"}
MANAGER = re.compile(r"^/redfish/v1/Managers/([^/]+)/?$")
MANAGER_NICS = re.compile(r"^/redfish/v1/Managers/([^/]+)/EthernetInterfaces/?$")
MANAGER_NIC = re.compile(r"^/redfish/v1/Managers/([^/]+)/EthernetInterfaces/bmc/?$")
SYSTEM = re.compile(r"^/redfish/v1/Systems/([^/]+)/?$")
CHASSIS = re.compile(r"^/redfish/v1/Chassis/([^/]+)/?$")
FW_INVENTORY = re.compile(r"^/redfish/v1/UpdateService/FirmwareInventory/?$")


def nic_collection(mgr):
    base = f"/redfish/v1/Managers/{mgr}/EthernetInterfaces"
    return {"@odata.type": "#EthernetInterfaceCollection.EthernetInterfaceCollection",
            "@odata.id": base, "Name": "Manager Ethernet Interfaces",
            "Members": [{"@odata.id": f"{base}/bmc"}], "Members@odata.count": 1}


def nic(mgr):
    return {"@odata.type": "#EthernetInterface.v1_6_0.EthernetInterface",
            "@odata.id": f"/redfish/v1/Managers/{mgr}/EthernetInterfaces/bmc",
            "Id": "bmc", "Name": "BMC Ethernet interface", "InterfaceEnabled": True,
            "MACAddress": ARGS.mac, "PermanentMACAddress": ARGS.mac,
            "LinkStatus": "LinkUp", "Status": {"State": "Enabled", "Health": "OK"},
            "IPv4Addresses": [{"Address": ARGS.listen, "SubnetMask": ARGS.netmask,
                               "AddressOrigin": "Static", "Gateway": ARGS.gateway}]}


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, fmt, *args):
        if ARGS.verbose:
            super().log_message(fmt, *args)

    def reply(self, status, body, headers=()):
        data = body if isinstance(body, bytes) else json.dumps(body).encode()
        self.send_response(status)
        sent = set()
        for k, v in headers:
            if k.lower() not in HOP:
                self.send_header(k, v)
                sent.add(k.lower())
        if "content-type" not in sent:
            self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(data)

    def upstream(self):
        n = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(n) if n else None
        u = urlsplit(ARGS.upstream)
        conn = http.client.HTTPConnection(u.hostname, u.port, timeout=60)
        headers = {k: v for k, v in self.headers.items() if k.lower() not in HOP}
        conn.request(self.command, self.path, body=body, headers=headers)
        r = conn.getresponse()
        data = r.read()
        conn.close()
        return r.status, r.getheaders(), data

    def handle_any(self):
        path = urlsplit(self.path).path
        if self.command == "GET":
            if m := MANAGER_NICS.match(path):
                return self.reply(200, nic_collection(m.group(1)))
            if m := MANAGER_NIC.match(path):
                return self.reply(200, nic(m.group(1)))
        status, headers, data = self.upstream()
        if self.command == "GET" and status == 200:
            data = self.amend(path, data)
        if self.command == "GET" and status == 404 and FW_INVENTORY.match(path):
            return self.reply(200, {"@odata.type": "#SoftwareInventoryCollection.SoftwareInventoryCollection",
                                    "@odata.id": "/redfish/v1/UpdateService/FirmwareInventory",
                                    "Name": "Firmware Inventory", "Members": [], "Members@odata.count": 0})
        self.reply(status, data, headers)

    def amend(self, path, data):
        """Adds to sushy-tools' own resources what NICo reads from them."""
        m = MANAGER.match(path)
        if not (m or SYSTEM.match(path) or CHASSIS.match(path)):
            return data
        try:
            doc = json.loads(data)
        except ValueError:
            return data
        if m:
            doc["EthernetInterfaces"] = {"@odata.id": f"/redfish/v1/Managers/{m.group(1)}/EthernetInterfaces"}
        elif ARGS.serial:
            doc["SerialNumber"] = ARGS.serial
            doc.setdefault("Manufacturer", "SUSE")
            if SYSTEM.match(path):
                doc.setdefault("Model", "nico-lab")
        return json.dumps(doc).encode()

    do_GET = do_POST = do_PATCH = do_PUT = do_DELETE = do_HEAD = handle_any


def main():
    global ARGS
    p = argparse.ArgumentParser()
    p.add_argument("--listen", required=True)
    p.add_argument("--port", type=int, default=443)
    p.add_argument("--cert")
    p.add_argument("--key")
    p.add_argument("--upstream", required=True)
    p.add_argument("--mac", required=True)
    p.add_argument("--serial", default="", help="the system's and its chassis' serial number")
    p.add_argument("--netmask", default="255.255.255.0")
    p.add_argument("--gateway", default="")
    p.add_argument("--verbose", action="store_true")
    ARGS = p.parse_args()
    srv = ThreadingHTTPServer((ARGS.listen, ARGS.port), Handler)
    if ARGS.cert:
        ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        ctx.load_cert_chain(ARGS.cert, ARGS.key)
        srv.socket = ctx.wrap_socket(srv.socket, server_side=True)
    srv.serve_forever()


if __name__ == "__main__":
    main()
