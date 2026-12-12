<!-- SPDX-License-Identifier: MIT -->
# Deployment examples

Ready-to-run Docker Compose and Kubernetes examples, hardened by default (`read_only`/`readOnlyRootFilesystem`, `cap_drop: [ALL]`, `no-new-privileges`/`allowPrivilegeEscalation: false`, secrets instead of inline tokens).

Every example persists `/data/credentials` (a `portwing-state` volume in Compose, a hostPath in Kubernetes). It holds the agent ID and the signature version locks. The agent checks only that the directory is writable, not that it survives container recreation, so keep it on persistent storage or the ID and locks are lost on replacement. Without a writable directory the agent refuses Ed25519 signature version 3 and serves only version 2 and legacy signatures. Setting `AGENT_ID` does not replace it: the downgrade locks still need the storage (`state-not-writable`). In Kubernetes, run `sudo install -d -m 0700 -o 65532 -g 65532 /var/lib/portwing/credentials` on every node that runs the DaemonSet. Without it, `DirectoryOrCreate` creates a root-owned directory that UID 65532 cannot write.

| File | Mode | When to use |
| ---- | ---- | ----------- |
| [`docker-compose.standard.yml`](docker-compose.standard.yml) | Standard (inbound HTTP on :3000) | Drydock or any client can reach the host directly |
| [`docker-compose.edge.yml`](docker-compose.edge.yml) | Edge (outbound WebSocket, no inbound ports) | Agent is behind NAT/firewall; it dials out to your Drydock instance |
| [`docker-compose.with-sockguard.yml`](docker-compose.with-sockguard.yml) | Standard + [sockguard](https://github.com/CodesWhat/sockguard) socket filter | Two-layer defense: even a compromised agent is constrained to an explicit Docker API allowlist |
| [`docker-compose.edge-with-exec.yml`](docker-compose.edge-with-exec.yml) | Edge + sockguard, exec enabled | Same two-layer defense as above, but pairs with [`sockguard-with-exec.yaml`](sockguard-with-exec.yaml) so Drydock's edge exec feature is actually allowed through the proxy |
| [`sockguard-with-exec.yaml`](sockguard-with-exec.yaml) | Sockguard preset (with-exec) | The policy file `docker-compose.edge-with-exec.yml` mounts; pairs with it, not used standalone |
| [`observability/docker-compose.yml`](observability/docker-compose.yml) | Standard or edge + Prometheus + Fluent Bit | Complete TLS/auth, metrics, readiness, and audit-shipping topology selected with a Compose profile |

> **Exec scope (edge-with-exec):** use Sockguard 2.4.10 or newer in enforce mode (the examples pin 3.5.3, the recommended version; 2.4.10 is only the floor for this rule). It refuses exec into containers labeled `com.sockguard.exec=deny`. The bundle explicitly labels the proxy, including when its image is overridden; preserve that label and apply it to other protected containers. Exec still grants arbitrary commands inside unprotected workloads. Use ownership labels and client profiles when access must be narrower.

Before starting any of them, generate a token in a fresh owner-only directory (`umask 077`, so no other local user can read it, and the command stops rather than overwrite an existing one) and export the Docker socket's group ID (the images run as the non-root `portwing` user, UID 65532, and need `group_add` to reach the socket):

```bash
mkdir -m 0700 portwing-creds && cd portwing-creds &&
  (umask 077 && set -C && openssl rand -hex 32 > portwing_token.txt) &&
  sudo chown 65532:65532 portwing_token.txt && sudo chmod 0400 portwing_token.txt
export DOCKER_SOCK_GID=$(stat -c '%g' /var/run/docker.sock)
```

That leaves you inside `portwing-creds`. Each manifest reads its credential from `./portwing_token.txt` or `./portwing_ed25519.pem` relative to the manifest, so copy the one you're running, and its sockguard policy if it has one, in beside the credential and run Compose from here:

```bash
cp ../docker-compose.standard.yml .
cp ../docker-compose.edge.yml .
cp ../docker-compose.with-sockguard.yml ../sockguard.yaml .
cp ../docker-compose.edge-with-exec.yml ../sockguard-with-exec.yaml .
```

The edge manifests read `./portwing_ed25519.pem` instead of the token. From this same directory (the headers' own `mkdir` and `cd portwing-creds` lines would nest a second `portwing-creds` and leave the key a level below the manifest, so skip them), generate the key here:

```bash
(umask 077 && set -C && portwing keygen -comment "edge-host-01" > portwing_ed25519.pem) &&
  portwing keygen -pub-from portwing_ed25519.pem -comment "edge-host-01" &&
  sudo chown 65532:65532 portwing_ed25519.pem && sudo chmod 0400 portwing_ed25519.pem
```

`keygen` writes both the private key and the authorized_keys line to stdout, so the redirect puts both in the file (the trailing public line is ignored when the key is loaded). The second command prints the public line on its own. That line is the key to register with Drydock; the manifest headers say where. Print it before the `chown`, because afterwards the file is readable only by the container user. Validate a file without starting anything:

```bash
docker compose -f docker-compose.standard.yml config -q
```

## Full observability profile

The observability example pins Prometheus and Fluent Bit by multi-architecture
digest. It uses TLS for standard-mode metrics and gives Prometheus a separate
read-only metrics credential (`PORTWING_METRICS_AUTH_FILE`) that only works on
`/metrics`, never the bearer that controls Docker. It keeps the
edge-mode operations listener on the private Compose network, and forwards the
audit file through Fluent Bit. The example's stdout output is immediately
collectable by Docker; replace its output block with the destination used by
your SIEM or log platform.

Run this from the `examples` directory, not `portwing-creds`; the profile's
manifest reads its credentials from the directory above `observability/`.

```bash
mkdir -p runtime/standard-audit runtime/edge-audit tls
sudo chown -R 65532:65532 runtime

# umask 077 makes every credential owner-only from its first byte; set -C stops
# a rerun from overwriting one that already exists.
(
  umask 077 && set -C &&
  openssl rand -hex 32 > portwing_token.txt &&
  openssl rand -hex 32 > portwing_metrics_auth.txt &&
  portwing keygen -comment "edge-host-01" > portwing_ed25519.pem &&
  openssl req -x509 -newkey ed25519 -nodes -days 30 \
    -subj /CN=portwing-standard \
    -addext subjectAltName=DNS:portwing-standard \
    -keyout tls/portwing.key -out tls/portwing.crt
) &&
  chmod 0400 portwing_token.txt portwing_metrics_auth.txt portwing_ed25519.pem tls/portwing.key &&
  chmod 0444 tls/portwing.crt &&
  sudo chown 65532:65532 portwing_token.txt portwing_metrics_auth.txt portwing_ed25519.pem tls/portwing.*

export DOCKER_SOCK_GID=$(stat -c '%g' /var/run/docker.sock)
docker compose -f observability/docker-compose.yml --profile standard up -d
# Or:
DRYDOCK_URL=https://drydock.example.com \
  docker compose -f observability/docker-compose.yml --profile edge up -d
```

Prometheus is published on loopback at `http://localhost:9090`. On
[Docker Engine releases older than 28.0.0](https://docs.docker.com/engine/network/port-publishing/),
hosts on the same L2 network can also reach ports published to localhost.
Upgrade Docker Engine or enforce independent network access controls before
relying on loopback isolation. Containers on the same Compose network can
still reach Prometheus on port 9090, and it has no authentication of its own.
Portwing standard mode is available on `https://localhost:3000`; edge mode
publishes no host port.

For Ed25519 key-based auth instead of a shared token, see the Authentication section of the main [README](../README.md) and [`docs/security-model.md`](../docs/security-model.md).

## Kubernetes

| File | Mode | When to use |
| ---- | ---- | ----------- |
| [`kubernetes/standard.yaml`](kubernetes/standard.yaml) | Standard (inbound HTTP on :3000) | Cluster nodes can reach Portwing directly; Drydock or another in-cluster client connects on port 3000 |
| [`kubernetes/edge.yaml`](kubernetes/edge.yaml) | Edge (outbound WebSocket, no inbound control port) | Nodes are behind NAT/firewall; the agent dials out to your Drydock instance while its private operations listener stays cluster-isolated |
| [`kubernetes/observability-standard.yaml`](kubernetes/observability-standard.yaml) | Prometheus for standard mode | Authenticated HTTPS scrape using a read-only metrics credential and the TLS certificate |
| [`kubernetes/observability-edge.yaml`](kubernetes/observability-edge.yaml) | Prometheus for edge mode | Headless discovery plus NetworkPolicy for edge connection/backpressure metrics |

Both agent manifests deploy a `DaemonSet` so one agent runs on each
Docker-capable node. They use `/health` for liveness, `/ready` for readiness,
and a pinned Fluent Bit sidecar to forward the audit file into the cluster log
collector. Secrets are deliberately created out of band so applying a manifest
can never replace a real credential with a checked-in placeholder.

Edge mode's operations listener has no inbound authentication and serves
`/_portwing/audit/export` as well as health and metrics. The example uses
loopback exec probes, a headless discovery Service, and a NetworkPolicy that
admits only the labeled Prometheus pod to port 3000. Use a CNI that enforces
NetworkPolicy, and do not replace this with a generally reachable ClusterIP,
`NodePort`, `LoadBalancer`, ingress, or host port without an authenticating
proxy in front.

Before applying, uncomment `supplementalGroups` in the manifest's pod `securityContext` and set it to the Docker socket's group ID on the node (the images run as the non-root `portwing` user, UID 65532, and need supplemental group access to reach the socket; `fsGroup` does not affect a `hostPath`-mounted socket):

```bash
stat -c '%g' /var/run/docker.sock
```

**Create the secret before applying:**

Standard mode:

```bash
kubectl create namespace portwing --dry-run=client -o yaml | kubectl apply -f -
# Stage the credentials in a private temporary directory (mktemp -d is 0700) and
# remove it when the subshell exits, on success or failure. The Secret is the only copy that remains.
(
  staging="$(mktemp -d)" && trap 'rm -rf "$staging"' EXIT &&
  umask 077 &&
  openssl rand -hex 32 > "$staging/portwing_token.txt" &&
  openssl rand -hex 32 > "$staging/portwing_metrics_auth.txt" &&
  openssl req -x509 -newkey ed25519 -nodes -days 30 \
    -subj /CN=portwing.portwing.svc \
    -addext subjectAltName=DNS:portwing.portwing.svc,DNS:portwing \
    -keyout "$staging/portwing.key" -out "$staging/portwing.crt" &&
  kubectl -n portwing create secret generic portwing-token --from-file=token="$staging/portwing_token.txt" &&
  kubectl -n portwing create secret generic portwing-metrics-auth --from-file=credential="$staging/portwing_metrics_auth.txt" &&
  kubectl -n portwing create secret tls portwing-tls --cert="$staging/portwing.crt" --key="$staging/portwing.key"
)
kubectl apply -f kubernetes/standard.yaml
kubectl apply -f kubernetes/observability-standard.yaml
```

Edge mode:

```bash
kubectl create namespace portwing --dry-run=client -o yaml | kubectl apply -f -
# Stage the key in a private temporary directory (mktemp -d is 0700) and remove
# it when the subshell exits, on success or failure. The Secret is the only copy that remains, so the
# public line below is what you register with Drydock (POST /api/v1/portwing/keys).
(
  staging="$(mktemp -d)" && trap 'rm -rf "$staging"' EXIT &&
  umask 077 &&
  portwing keygen -comment "edge-host-01" > "$staging/portwing_ed25519.pem" &&
  portwing keygen -pub-from "$staging/portwing_ed25519.pem" &&
  kubectl -n portwing create secret generic portwing-key --from-file=portwing_ed25519.pem="$staging/portwing_ed25519.pem"
)
kubectl apply -f kubernetes/edge.yaml
kubectl apply -f kubernetes/observability-edge.yaml
```

**Caveat — Docker socket requirement:** Portwing proxies a single host's Docker daemon via `/var/run/docker.sock`. It is not a Kubernetes controller and needs no cluster RBAC permissions. These manifests only work on nodes that actually run Docker and expose that socket. Most modern clusters use containerd or CRI-O, which don't expose it — use the `nodeSelector` (`portwing.dev/docker: "true"`) to target only the nodes where the socket exists. If you only have one Docker node, convert the DaemonSet to a `Deployment` with `replicas: 1` as noted in the file header.
