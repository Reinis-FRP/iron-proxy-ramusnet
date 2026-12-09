# RamusNet session extension for iron-proxy

Read RamusNet accounts, documents, and financial reports through iron-proxy. The daemon handles login and keeps the password, bearer token and session cookies. Local clients use the packaged Python helper to select a workspace and financial period and request accounting data.

## Install on OpenBSD

### 1. Build or install the package

To build the package, run these commands in the private ports overlay. The port fetches the tagged Go module and its dependencies and checks them against `distinfo`. If you already have the package, skip to the signing block.

```sh
cd /usr/ports/mystuff/net/iron-proxy-ramusnet
make package
```

Use your local package-signing key to sign the package, then verify it and preview the installation. The example uses a key pair named `my-pkg`.

```sh
cd /usr/ports/mystuff/net/iron-proxy-ramusnet
pkgfile=$(make show=PKGFILE)
unset TRUSTED_PKG_PATH
doas pkg_sign -s signify2 -s /etc/signify/my-pkg.sec -o "$(dirname "$pkgfile")" "$pkgfile" &&
    signify -Vz -p /etc/signify/my-pkg.pub -x "$pkgfile" -m /dev/null &&
    pkg_add -n "$pkgfile" &&
    doas pkg_add "$pkgfile"
```

Verify package ownership of the installed executable.

```sh
pkg_info -E /usr/local/sbin/ramusnet-session
```

The owner should be the installed `iron-proxy-ramusnet` package. Its local setup notes are in `/usr/local/share/doc/pkg-readmes/iron-proxy-ramusnet`.

### 2. Grant your login access to the accounting helper

The package creates the private service account `_ramusnet`, the helper group `_ramusread`, and `/etc/ramusnet-session` owned by `root:_ramusnet` with mode 0750. Confirm these and add your login to the helper group.

```sh
id _ramusnet
ls -ld /etc/ramusnet-session
doas usermod -G _ramusread "$(id -un)"
```

OpenBSD's `usermod -G` appends a group. Log out and back in, then run `id -Gn` and check for `_ramusread` before using the helper. Any process running under that login can use the helper to read accounting data in the workspaces available to the configured RamusNet account. The credential files are readable by the separate service account.

### 3. Enter the RamusNet username and password

This step uses the installed OpenBSD bash package for hidden input. Paste the block into a terminal you control. At the two prompts, type the real values and press Enter. Both prompts hide input. The block writes the exact bytes with no trailing newline. Rerunning it **replaces both stored credentials**.

```sh
doas /usr/local/bin/bash <<'SET_CREDENTIALS'
set -eu
set +x
umask 077
cd /etc/ramusnet-session
stage=$(mktemp -d .new.XXXXXXXX)
trap 'rm -f "$stage/user" "$stage/password"; rmdir "$stage"' EXIT

IFS= read -rs -p 'RamusNet username: ' ramus_login </dev/tty
printf '\n' >/dev/tty
IFS= read -rs -p 'RamusNet password: ' ramus_password </dev/tty
printf '\n' >/dev/tty
if [[ -z $ramus_login || -z $ramus_password ]]; then
    echo 'Both values are required. Existing files are unchanged.' >&2
    exit 1
fi

printf '%s' "$ramus_login" > "$stage/user"
printf '%s' "$ramus_password" > "$stage/password"
unset ramus_login ramus_password
chgrp _ramusnet "$stage/user" "$stage/password"
chmod 0640 "$stage/user" "$stage/password"
mv -f "$stage/user" user
mv -f "$stage/password" password
SET_CREDENTIALS
```

Verify access as the service account. This check reads only file metadata and prints a confirmation on success.

```sh
doas -u _ramusnet sh -c 'cd /etc/ramusnet-session && test -r user && test -s user && test -r password && test -s password && echo "Both credential files are readable and nonempty"'
```

### 4. Start the session service and verify both sockets

```sh
doas rcctl enable ramusnet_session
doas rcctl start ramusnet_session
rcctl check ramusnet_session
doas ls -l /var/run/ramusnet/proxy/transform.sock /var/run/ramusnet/helpers/lease.sock
```

Expect `ramusnet_session(ok)`. Both sockets should show `srw-rw----` and owner `_ramusnet`. The group should be `_ironproxy` for `transform.sock` and `_ramusread` for `lease.sock`. The service script creates the runtime directories on every start, including after a reboot. Starting the service validates the credential files locally. The first upstream login happens in step 6.

If startup fails, check `doas tail -n 50 /var/log/daemon | grep ramusnet_session`. The rebuilt daemon names the affected file and reports a missing file, permission error, empty value or line ending. For permission errors, check the directory mode and file ownership from steps 2 and 3. For an empty file or line ending, repeat step 3. After rotating credentials on a running service, run `doas rcctl restart ramusnet_session` to load both new values.

### 5. Add the route to the existing iron-proxy configuration

Back up the active configuration and open it in your editor. Keep the backup path in this shell until the check succeeds.

```sh
proxy_backup=/etc/iron-proxy/proxy.yaml.before-ramusnet.$(date +%Y%m%d%H%M%S)
doas cp -p /etc/iron-proxy/proxy.yaml "$proxy_backup"
doas vi /etc/iron-proxy/proxy.yaml
```

Find `- name: allowlist` under `transforms`. Inside its `config`, add the following `rules` key at the same indentation as `domains`. If `rules` already exists, append only the two list items under it. Preserve all existing provider entries.

```yaml
      rules:
        - host: ramusnet-session.invalid
          methods: ["CONNECT"]
        - host: ramusnet-session.invalid
          methods: ["POST"]
          paths: ["/open", "/workspaces", "/read"]
```

In that same `transforms` list, append this item after the existing transforms. Align `- name: grpc` with `- name: allowlist`. The hostname is literal. The proxy handles it locally and the daemon connects to RamusNet over verified HTTPS.

```yaml
  - name: grpc
    config:
      name: ramusnet
      target: unix:///var/run/ramusnet/proxy/transform.sock
      rules:
        - host: ramusnet-session.invalid
          methods: ["POST"]
```

Restart and check the proxy. This briefly interrupts other clients of the same proxy.

```sh
doas rcctl restart iron_proxy
rcctl check iron_proxy
```

Expect `iron_proxy(ok)`. If the edit prevents startup, restore the saved configuration with `doas cp -p "$proxy_backup" /etc/iron-proxy/proxy.yaml` and run `doas rcctl restart iron_proxy`.

### 6. Run the first live workspace lookup

Add this table to `/etc/iron-proxy/services.toml` if it is missing. The existing `[proxy]` table supplies the CONNECT listener and the public CA path for all clients.

```toml
[services.ramusnet]
method = "POST"
url = "https://ramusnet-session.invalid"
lease_socket = "/var/run/ramusnet/helpers/lease.sock"
```

Run the packaged helper as your ordinary user. This initiates a real login to RamusNet and prints a JSON list containing private workspace information.

```sh
python3 /usr/local/share/iron-proxy-ramusnet/workspaces.py
```

The helper reads the registry on startup. It uses the referenced CA file directly. The `--lease-socket`, `--proxy-port`, and `--ca` options override individual settings; passing all three also supports isolated tests.

## Development with go install

For a personal build, run these as your own user from the extension checkout.

```sh
go test -count=1 -v ./... && go install .
gobin=$(go env GOBIN)
"${gobin:-$(go env GOPATH)/bin}/iron-proxy-ramusnet" -help
```

Go names the executable `iron-proxy-ramusnet` after the module. The tests exercise the login flow with dummy credentials. Keep this user-writable binary for development. Pointing a credential service at it would let the helper user replace the code that reads the password on the next service start.

## Accounting reads

The installed Python helper also exposes `Session` for the finance skill.
Keep one session open through workspace discovery, period selection and all
pages of a read or report. Close it in a `finally` block. Read arguments are
bound to single-use tickets on the lease socket. The daemon accepts named
accounting operations and constructs the upstream requests. Adding `/read`
to the synthetic host's POST allowlist enables these operations for members
of the helper group. Workspace selection may update the last-used context.
Report preparation creates temporary server-side jobs.

## How sessions work

A helper keeps its lease socket open and obtains a single-use ticket for each call to `POST /open`, `POST /workspaces` or `POST /read`. It presents each ticket through iron-proxy to `ramusnet-session.invalid`. The daemon makes the upstream requests and holds a separate cookie jar and bearer per lease. Closing the socket revokes pending tickets and discards local session state. Upstream expiry follows RamusNet's policy. Leases have a five-minute maximum lifetime, with up to 32 simultaneous leases.

Ticket headers are credentials until consumed or revoked. Keep them out of wire dumps and logs. In iron-proxy 0.61.0, an audit action of `reject` alongside HTTP 200 means the extension supplied the response directly. The generated gRPC bindings in `internal/transformv1` are from that release and include its license.
