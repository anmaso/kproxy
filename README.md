# Kproxy

Kproxy captures the HTTP traffic of a Kubernetes pod with [mitmproxy](https://mitmproxy.org) without restarting it. It runs as just another pod in your namespace and gives you a simple UI: pick a Deployment, a Service or a pod, enter the port and click **Capture**. Then open mitmweb from the same UI to view, replay and edit requests.

## How it works

Kproxy is a control plane written in Go. Its permissions are limited to one namespace. It has two ways to intercept traffic.

### Ephemeral container mode (default)

1. Kproxy adds an [ephemeral container](https://kubernetes.io/docs/concepts/workloads/pods/ephemeral-containers/) running the `kproxy-mitm` image to the pod. The pod is not restarted.
2. The agent shares the pod's network and installs `iptables` rules:
   - **Inbound:** traffic arriving on the chosen port is redirected to mitmproxy in transparent mode, which forwards it to the application.
   - **Outbound:** the application's connections to the listed ports (`80` by default) also go through mitmproxy.
3. mitmproxy runs under its own uid (2307), which is excluded from redirection to avoid loops.
4. When stopped, the agent removes the rules and exits.

This mode needs the `NET_ADMIN` capability. Two Kubernetes limitations are worth knowing:

- An ephemeral container **cannot be removed**. After the capture stops, it stays terminated in the pod until the pod is recreated. It uses no resources.
- Clusters enforcing the `restricted` (or `baseline`) Pod Security level do not allow `NET_ADMIN`. In that case Service mode is used.

### Service mode (fallback, no special permissions)

1. Kproxy creates a "shadow" Service (`kproxy-<id>-orig`) with the original selector, pointing at the application's pods.
2. It creates a `kproxy-<id>-mitm` pod running mitmproxy as a reverse proxy to the shadow Service. The pod complies with the `restricted` Pod Security level.
3. Once that pod is ready, it changes the Service's selector and `targetPort`s so they point at mitmproxy. The original state is saved in the `kproxy.io/original-service` annotation.
4. When stopped, it restores the Service and deletes the pod and the shadow Service.

In this mode you only see traffic that comes in **through the Service**. The chosen port is captured as HTTP; the Service's other ports are forwarded as TCP and not shown.

If the Service is managed by Helm, Argo CD or Flux, they may revert the change while the capture is active.

### Automatic mode

This is the UI's default. It tries the ephemeral container and, if that fails (for example, because `NET_ADMIN` is missing), switches to Service mode when a Service exposes that port.

### Viewing traffic

Kproxy proxies each capture's mitmweb. The **View traffic** button opens mitmweb at the same address as Kproxy, with no extra `port-forward`. A bar at the bottom right shows which capture you are viewing and takes you back. In mitmweb you can:

- view requests and responses;
- replay a request (`r` key);
- edit it and send it again (`e` key, then `r`);
- intercept requests on the fly with a filter in *Intercept*.

## Installation

### Quick start (Docker Hub images)

One command installs Kproxy into the namespace you want to watch, using the images published on Docker Hub (`docker.io/anmaso/kproxy` and `docker.io/anmaso/kproxy-mitm`, for `linux/amd64` and `linux/arm64`):

```sh
kubectl apply -n my-namespace -f https://raw.githubusercontent.com/anmaso/kproxy/main/deploy/kproxy-dockerhub.yaml
```

Then open the UI:

```sh
kubectl -n my-namespace port-forward svc/kproxy 8080:80
# http://localhost:8080
```

The namespace must already exist (`kubectl create namespace my-namespace`). Kproxy only sees and changes resources in that namespace.

To remove it:

```sh
kubectl delete -n my-namespace -f https://raw.githubusercontent.com/anmaso/kproxy/main/deploy/kproxy-dockerhub.yaml
```

Stop your captures from the UI first, so that redirected Services are restored and mitmproxy pods are deleted.

`deploy/kproxy-dockerhub.yaml` is generated from `deploy/kproxy.yaml` by `hack/gen-dockerhub-manifest.sh`. Edit `deploy/kproxy.yaml` and run the script; CI checks that both files match.

### With kustomize (GHCR images)

```sh
# Choose the namespace you want to watch
cd deploy && kustomize edit set namespace my-namespace && cd ..
kubectl apply -k deploy/

# Open the UI
kubectl -n my-namespace port-forward svc/kproxy 8080:80
# http://localhost:8080
```

If you would rather not use kustomize, edit `namespace` in `deploy/kustomization.yaml`.

### Password

To protect the UI with a password, create a `kproxy` Secret with a `password` key and uncomment `KPROXY_PASSWORD` in the manifest you apply. Any username works.

### Images

The images are published in two places:

- **GHCR**, by the GitHub Actions workflow on every push to `main`: `ghcr.io/anmaso/kproxy` and `ghcr.io/anmaso/kproxy-mitm`. If the GHCR packages end up private, make them public or add an `imagePullSecret`.
- **Docker Hub**, by hand with Podman (see below): `docker.io/anmaso/kproxy` and `docker.io/anmaso/kproxy-mitm`.

`kproxy` is the control plane. `kproxy-mitm` is mitmproxy 11.0.2 with `iptables` and the agent (`images/mitm`).

### Building multi-arch images with Podman

`hack/podman-push.sh` builds both images for `linux/amd64` and `linux/arm64` and pushes them as multi-arch manifest lists:

```sh
podman login docker.io
hack/podman-push.sh                               # docker.io/anmaso/*:latest
REPO=docker.io/someone TAG=v0.1.0 hack/podman-push.sh
```

It runs these steps for each image:

```sh
podman manifest rm docker.io/anmaso/kproxy:latest 2>/dev/null || true   # --manifest appends to an existing list
podman build --platform linux/amd64,linux/arm64 --manifest docker.io/anmaso/kproxy:latest .
podman manifest push --all docker.io/anmaso/kproxy:latest docker://docker.io/anmaso/kproxy:latest

podman manifest rm docker.io/anmaso/kproxy-mitm:latest 2>/dev/null || true
podman build --platform linux/amd64,linux/arm64 --manifest docker.io/anmaso/kproxy-mitm:latest images/mitm
podman manifest push --all docker.io/anmaso/kproxy-mitm:latest docker://docker.io/anmaso/kproxy-mitm:latest
```

Notes:

- The control plane `Dockerfile` cross-compiles: the Go stage runs on the build machine's own platform (`--platform=$BUILDPLATFORM`) and sets `GOOS`/`GOARCH` from `TARGETOS`/`TARGETARCH`. Go never runs under QEMU emulation, which is slow and can crash (for example, `go mod download` exiting with status 2 on an Apple Silicon Mac).
- The `kproxy-mitm` image still runs `apt-get` for the foreign architecture, so that step needs emulation. Podman machine on macOS includes it. On Linux, install `qemu-user-static` (with binfmt) first.
- To check the result: `podman manifest inspect docker.io/anmaso/kproxy:latest` should list both `amd64` and `arm64`.
- If you push to another repository, run the quick start command with your own manifest, or change both `image:` and `KPROXY_MITM_IMAGE` in it.

## Configuration

| Variable | Default | Description |
|---|---|---|
| `KPROXY_NAMESPACE` | the pod's namespace | Namespace to watch |
| `KPROXY_MITM_IMAGE` | `ghcr.io/anmaso/kproxy-mitm:latest` | Agent image |
| `KPROXY_PASSWORD` | empty | UI password (basic authentication) |
| `KPROXY_DEFAULT_OUTBOUND_PORTS` | `80` | Outbound ports captured when the request does not list any |
| `KPROXY_AGENT_PROXY_PORT` / `_WEB_PORT` / `_CONTROL_PORT` | `15080` / `15081` / `15082` | Agent ports inside the pod. Change them if they clash with your application's ports |
| `KPROXY_REVERSE_PORT_BASE` | `15100` | First port of the mitmproxy pod in Service mode |
| `KPROXY_LISTEN` | `:8080` | Listen address |

## Network requirements

Kproxy talks to the agent directly on the pod IP (ports `15081` and `15082`). If the namespace has NetworkPolicies, allow that traffic from the Kproxy pod.

## API

The UI uses a JSON API under `/_kproxy/api/`:

- `GET /targets`: the namespace's pods, Deployments and Services.
- `GET /captures`: captures and their status.
- `POST /captures`: `{"kind":"deployment","name":"web","port":8080,"mode":"auto","outboundPorts":[80]}`. `pod` is optional.
- `DELETE /captures/{id}`: stops the capture and undoes its changes.

State is stored in the `kproxy-state` ConfigMap. If Kproxy restarts, captures keep running; if it restarts while a capture is starting or stopping, that capture is undone. On startup it also restores any Service left redirected without an active capture.

## Limitations of this version

- Plain HTTP only. TLS comes later.
- One capture per pod in ephemeral mode and one per Service in Service mode.
- mitmweb has no authentication of its own: it is reachable from inside the cluster on the pod IP while the capture lasts.
- The `iptables` rules use the nf_tables backend. Pods that already have iptables-legacy rules in their network (for example, with some service meshes) may not work in ephemeral mode.

## Development

```sh
go test ./...
go run ./cmd/kproxy     # uses your kubeconfig when running outside the cluster
```

`internal/server` includes a test against a real mitmweb: `KPROXY_TEST_MITMWEB=ip:15081 go test ./internal/server -run RealMitmweb`.
