"""List RamusNet workspaces through the session extension."""
import argparse
import http.client
import json
import re
import socket
import ssl
import sys

HOST = "ramusnet-session.invalid"


def workspaces(lease_socket, proxy_port, ca):
    context = ssl.create_default_context(cafile=ca)
    with socket.socket(socket.AF_UNIX) as lease:
        lease.settimeout(30)
        lease.connect(lease_socket)
        with lease.makefile("rb") as tickets:
            for operation in ("open", "workspaces"):
                lease.sendall((operation + "\n").encode())
                ticket = tickets.readline(66)
                if not re.fullmatch(b"[0-9a-f]{64}\n", ticket):
                    raise ValueError("invalid ticket")
                conn = http.client.HTTPSConnection("127.0.0.1", proxy_port, context=context, timeout=30)
                try:
                    conn.set_tunnel(HOST, 443)
                    conn.request("POST", "/" + operation, headers={
                        "Host": HOST, "X-Ramus-Ticket": ticket.strip().decode("ascii"),
                    })
                    response = conn.getresponse()
                    if response.status != 200:
                        raise ValueError("operation refused")
                    body = response.read(20 * 1024 * 1024 + 1)
                    if len(body) > 20 * 1024 * 1024:
                        raise ValueError("large response")
                    data = json.loads(body)
                    if operation == "open" and data != {"ready": True}:
                        raise ValueError("invalid open response")
                    if operation == "workspaces":
                        if not isinstance(data, list) or not all(isinstance(row, dict) and
                                set(row) == {"name", "workspaceId", "serverDataSourceId"} for row in data):
                            raise ValueError("invalid workspace response")
                        return data
                finally:
                    conn.close()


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
