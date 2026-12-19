# Running `stscale` in a container (StealthScale)

!!! warning "StealthScale defaults — keep VLESS+Reality on :443"

    The authoritative guide is [StealthScale Install & deploy](../../stealthscale/install.md). By default `xray.listen_port` and `xray.max_listen_port` are both `443`, so every node shares one VLESS+Reality listener on `443/tcp` and is selected by its deterministic VLESS UUID after the handshake. The control plane is also served behind that same Reality/TLS front (HTTP requests are dispatched after the handshake), so clients can reach `/key` and the Web UI API on `:443` without a separate plaintext control port. Expose `443:443`. A wider port range (for example `10001`–`10100`) is for development only and is fingerprintable. `xray.secret` is required explicitly for Postgres (for SQLite it is auto-generated to `.xray_secret`). The embedded Web UI is at `/web` and `/admin` (hardened by default: `enforce_control:true` → `401` without API key).

A container runtime (Docker/Podman) is required. Images are at (alpha.4 enables full Docker compatibility via `kos`):

- GitHub Container Registry (canonical): `ghcr.io/tomiwebpro/stealthscale:<VERSION>` — use this.
  Tags: `latest`/`stable` for stable releases, `unstable` for prereleases (`alpha.4` → `unstable`, `sha-<commit>` always), and `:debug` variants (distroless vs busybox).
  Supported platforms: `linux/amd64` and `linux/arm64` (distroless `base-debian13`).
- Docker Hub: `docker.io/stealthscale/stealthscale:<VERSION>` (legacy name)
- Manual: `docker build -t stealthscale:local -f Dockerfile --build-arg VERSION=dev .`

## Configure and run

1. Create host directories for config and DB (which will also hold `.xray_secret`):

    ```shell
    mkdir -p ./stscale/{config,lib}
    cd ./stscale
    ```

1. Download `config-example.yaml` for your version as `$(pwd)/config/config.yaml` and edit `server_url`, keep `xray.enabled:true` / `reality_xtls` / `listen_port: 443` / `max_listen_port: 443`, set `xray.secret` explicitly for Postgres, and ensure `listen_addr`/`xray.listen_addr` are reachable. See [Configuration](../../ref/configuration.md) and [XRay/VLESS reference](../../ref/xray-vless.md).

1. Start (exposing the shared VLESS+Reality port `443/tcp`, plus control/health and DERP ports):

    ```shell
    docker run \
      --name stscale \
      --detach \
      --read-only \
      --tmpfs /var/run/stealthscale \
      --volume "$(pwd)/config:/etc/stealthscale:ro" \
      --volume "$(pwd)/lib:/var/lib/stealthscale" \
      --publish 443:443 \
      --publish 8080:8080 \
      --publish 9090:9090 \
      --publish 3478:3478/udp \
      ghcr.io/tomiwebpro/stealthscale:<VERSION> \
      serve
    ```

    Or `docker-compose.yaml`:

    ```yaml
    services:
      stscale:
        image: ghcr.io/tomiwebpro/stealthscale:<VERSION>
        restart: unless-stopped
        read_only: true
        tmpfs: ["/var/run/stealthscale"]
        ports:
          - "443:443"
          - "8080:8080"
          - "9090:9090"
          - "3478:3478/udp"
        volumes:
          - ./config:/etc/stealthscale:ro
          - ./lib:/var/lib/stealthscale
        command: serve
        healthcheck: { test: ["CMD", "stscale", "health"] }
    ```

1. Verify:

    ```shell
    docker logs --follow stscale
    curl http://127.0.0.1:8080/health
    curl http://127.0.0.1:8080/web | head
    ```

For debug variant use `:<VERSION>-debug` (distroless vs busybox, `ls /ko-app`).

Continue at [StealthScale clients](../../stealthscale/clients.md). For one-command discovery against the shared Reality front, pass the front parameters from any node's VLESS URI when joining a new node:

```shell
stscale up --coordinator https://ctl.example.com:443 \
  --pbk <reality-pbk> --sid <short-id> --node-id 1 --authkey <key>
```

See [StealthScale Install & deploy](../../stealthscale/install.md) for backup of `.xray_secret` and threat model notes.
