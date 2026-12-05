"""List RamusNet workspaces through the session extension."""
import argparse
import base64
import http.client
import json
import re
import socket
import ssl
import sys

HOST = "ramusnet-session.invalid"


class Session:
    def __init__(self, lease_socket="/var/run/ramusnet/helpers/lease.sock",
                 proxy_port=8080, ca="/etc/ssl/iron-proxy-ca.crt"):
        self.context = ssl.create_default_context(cafile=ca)
        self.port = proxy_port
        self.lease = socket.socket(socket.AF_UNIX)
        try:
            self.lease.settimeout(30)
            self.lease.connect(lease_socket)
            self.tickets = self.lease.makefile("rb")
            if self.operation("open") != {"ready": True}:
                raise ValueError("invalid open response")
        except BaseException:
            self.close()
            raise

    def close(self):
        if hasattr(self, "tickets"):
            self.tickets.close()
        self.lease.close()

    def operation(self, route, request=None):
        line = route
        if request is not None:
            line += " " + json.dumps(request, separators=(",", ":"))
        encoded = line.encode("ascii")
        if len(encoded) >= 32768:
            raise ValueError("request exceeds lease limit")
        self.lease.sendall(encoded + b"\n")
        ticket = self.tickets.readline(66)
        if not re.fullmatch(b"[0-9a-f]{64}\n", ticket):
            raise ValueError("lease unavailable or operation unsupported")
        conn = http.client.HTTPSConnection("127.0.0.1", self.port,
                                           context=self.context, timeout=30)
        try:
            conn.set_tunnel(HOST, 443)
            conn.request("POST", "/" + route, headers={
                "Host": HOST, "X-Ramus-Ticket": ticket.strip().decode("ascii"),
            })
            response = conn.getresponse()
            if response.status != 200:
                raise ValueError(f"{route} refused (HTTP {response.status})")
            body = response.read(4 * 1024 * 1024 + 1)
            if len(body) > 4 * 1024 * 1024:
                raise ValueError("large response frame")
            return json.loads(body)
        finally:
            conn.close()

    def workspaces(self):
        data = self.operation("workspaces")
        if not isinstance(data, list) or not all(isinstance(row, dict) and
                set(row) == {"name", "workspaceId", "serverDataSourceId"} for row in data):
            raise ValueError("invalid workspace response")
        return data

    def read(self, op, params):
        request = {"op": op, "params": params}
        result = bytearray()
        while True:
            frame = self.operation("read", request)
            if (not isinstance(frame, dict) or type(frame.get("more")) is not bool
                    or not isinstance(frame.get("data"), str)):
                raise ValueError("invalid read response")
            chunk = base64.b64decode(frame["data"], validate=True)
            if len(chunk) > 1024 * 1024 or (frame["more"] and not chunk):
                raise ValueError("invalid read chunk")
            result.extend(chunk)
            if len(result) > 20 * 1024 * 1024:
                raise ValueError("large export")
            if not frame["more"]:
                return bytes(result)
            request = {"op": "next"}


def workspaces(lease_socket, proxy_port, ca):
    session = Session(lease_socket, proxy_port, ca)
    try:
        return session.workspaces()
    finally:
        session.close()


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--lease-socket", required=True)
    parser.add_argument("--proxy-port", type=int, default=8080)
    parser.add_argument("--ca", default="/etc/ssl/iron-proxy-ca.crt")
    args = parser.parse_args()
    try:
        print(json.dumps(workspaces(args.lease_socket, args.proxy_port, args.ca), ensure_ascii=False))
    except (OSError, ValueError, http.client.HTTPException):
        sys.exit("Workspace listing failed. Check the lease socket, proxy, CA, and upstream login.")
