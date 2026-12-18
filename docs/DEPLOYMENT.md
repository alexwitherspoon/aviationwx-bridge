# Deployment Guide

This guide covers deploying AviationWX.org Bridge to production.

## Deployment Options

Choose the deployment method that matches your environment:

| Method | Best For | Updates |
|--------|----------|---------|
| [Supervised Install (SBC)](#supervised-install-recommended) | Set-and-forget remote single-board computers | Automatic with rollback |
| [Docker (IT-Managed)](#docker-it-managed) | Professional environments | Manual via your tooling |

---

## Supervised Install (Recommended)

Runs on a Raspberry Pi or a comparable single-board computer (SBC). Run one command and the bridge looks after itself: a host supervisor checks for updates on boot and daily, applies new GitHub releases when the installed version is behind, rolls back a bad update when health checks fail, and restarts on its own after a crash or capture stall. This is the recommended path for most installs. See [Recommended hardware](#recommended-hardware) for board options.

### One-Command Installation

```bash
curl -fsSL https://raw.githubusercontent.com/alexwitherspoon/aviationwx-bridge/main/scripts/install.sh | sudo bash
```

This script:
1. Installs Docker (if not present)
2. Installs the update supervisor
3. Pulls and starts the AviationWX.org Bridge container
4. Configures automatic security updates
5. Sets up automatic restart on boot

The script targets Debian- or Ubuntu-based systems with `systemd`, which covers Raspberry Pi OS and most SBC vendor images.

### Recommended hardware

The supervised install needs a Linux host with Docker and systemd (Raspberry Pi OS or most SBC vendor images). The image itself is multi-arch (ARM64 or x86-64, or 32-bit ARMv7) and is built for small, low-power single-board computers, though it also runs on a mini-PC or VM. RAM is the binding constraint, not CPU. (For a non-Linux host, use the [Docker path](#docker-it-managed), which has no supervisor.)

| Tier | Specs | Notes |
|------|-------|-------|
| Minimum | 1GB RAM, quad-core Pi 4-class CPU (Cortex-A72 at ~1.5 GHz or a comparable x86 such as Intel N100), 8GB storage | Single camera, conservative intervals. |
| Strongly recommended | 3GB or more RAM, 16GB+ storage, wired ethernet | Headroom for multiple cameras and higher resolutions. |

**CPU floor:** A board in the class of the Raspberry Pi 4 or newer. Older or slower boards (for example the Raspberry Pi 3 or Pi Zero 2 W) are below the floor and not recommended, even where the bridge still starts.

**Example boards:** The Raspberry Pi 4 and 5 are the best-documented choices. Comparable single-board computers also work, including the Radxa ROCK series, Orange Pi 5 series, Libre Computer boards, or an Intel N100-class mini-PC. These are examples, not endorsements; any board that runs 64-bit Linux with Docker and meets the minimum above is a good fit. The Raspberry Pi has the broadest community and OS support, while other boards often offer more RAM, storage, or I/O. SD-card-backed boards benefit from the RAM-based logging the install script configures (see below).

### After Installation

- **Web Console**: `http://<device-ip>:1229`
- **Default Username / Password**: `admin` / `aviationwx` (change immediately!)
- **Health Check**: `http://<device-ip>:1229/readyz` (process readiness; `/healthz` for aggregated status)

### Network exposure

AviationWX.org Bridge is a **local LAN utility**: the web console and health endpoints are for trusted local operators and on-device scripts, not for the public internet. **Do not** expose port `1229` to the WAN (avoid router port forwarding and public binding). Use normal firewall or router rules so only your intended LAN (or VPN) can reach the device, consistent with any other admin UI on a small embedded host.

Weather station ingest is the same trust boundary. Keep the ingest-only ports LAN-only: the Tempest UDP listener (default `0.0.0.0:50222`) and the HTTP interceptor listener (default `0.0.0.0:8090`) accept unauthenticated traffic by design, so anyone who can reach them can inject observations that get uploaded as the site's weather. MQTT brokers, Davis consoles, and WeatherLinkIP loggers are reached over the LAN from the bridge (outbound), so keep those devices and broker on the trusted network too. See [CONFIG_SCHEMA.md](CONFIG_SCHEMA.md) for per-station listen addresses and transport options.

The shipped container deployments run in **host network mode** for one reason: the Tempest hub announces itself with UDP broadcasts to `255.255.255.255:50222`, and a Docker bridge with published ports forwards neither LAN broadcasts nor the interceptor's TCP `8090` traffic into the container. Host networking lets the container bind those listeners on the host's own interfaces, so it actually receives station data. This does not change the trust boundary above, but it does move enforcement onto you: with the listeners bound directly on the host's interfaces, Docker's published-port isolation no longer sits in front of them, so your firewall or router must keep UDP `50222` and TCP `8090` reachable only from the trusted LAN (or VPN), not the WAN. The ingest listeners are still LAN-only and unauthenticated by design; host networking does not expose them to the WAN on its own, but it also does not block them. This networking change applies to **new installs**; an existing install that wants Tempest or interceptor ingest should re-run the installer to pick up the host-networking start script (there is no in-place migration).

### Automatic Updates

The supervisor checks for updates **on every boot** (`aviationwx-boot-update.service`) and **once per day** (`aviationwx-daily-update.timer`: midnight local time, with up to 30 minutes jitter).

The in-bridge update checker polls GitHub **hourly** for the web console banner only; it does not apply updates.

| When | Behavior |
|------|----------|
| Boot / daily | Supervisor compares installed semver to the GitHub release for your channel (`update_channel` in `global.json`, default `latest`). When behind, it pulls the image and recreates the container. |
| Manual | `sudo aviationwx update` or web UI Update skips the release cache and the 2-hour release age gate. |
| Rollback | Failed post-update health checks roll back to `last-known-good.txt`. |

| Gate | Detail |
|------|--------|
| Release age | `MIN_RELEASE_AGE_HOURS=2` in `aviationwx-supervisor.sh`. Releases younger than 2 hours are skipped on normal boot/daily checks. Overridden by `force-update`, web UI trigger, or boot after watchdog recovery. |
| Release metadata | Supervisor parses `min_host_version` and `deprecates` from `AVIATIONWX_RELEASE_META` in the GitHub release body. `critical` and `force_update` in release notes are informational; the supervisor does not branch on them today. |

### Self-recovery (no nightly restart required)

Install enables layered recovery instead of a blind daily container restart:

| Mechanism | Interval | Action |
|-----------|----------|--------|
| **Watchdog** | Every 1 min | NTP/network/Docker fixes; restarts **exited** container; runs capture-restart on process-level `/readyz` failures (Docker **unhealthy** uses same rate limits, ~5 min to restart on 503) |
| **Capture-restart timer** | Every 5 min | Same script as watchdog backup; slower streak accumulation (~25 min to restart on 503) |
| **Bridge (in-process)** | Continuous | Queue resume after drain/space recovery; hourly SFTP probe per empty camera queue; camera retry/restart every 15 min |

Docker health checks use **`/readyz`** for process-level readiness. A down camera or weather
source does not mark the container unhealthy; the workers retry on their own and source health
is reported per source in `/api/status` and the console. The container is unhealthy only when
the scheduler is not running, or the app is hung or unreachable.

For fleet-level capture health, the outbound health heartbeat carries per-subsystem status: the
cameras subsystem degrades when any source is backing off or errored. `/readyz` is process-only,
so a monitor that watches only `/readyz` or Docker health will not see a camera outage. Alert on
the heartbeat's camera subsystem, or per-source `/api/status`, for source-level failures.

Do not add a nightly container restart cron unless you have a specific ops reason; capture-restart targets stale state without disrupting healthy sites.

**Existing supervised installs:** `aviationwx-capture-restart.timer` is enabled automatically on the next `boot-update` / daily update once supervisor v2.2+ is deployed (no `install.sh` rerun). Verify with `systemctl is-enabled aviationwx-capture-restart.timer`.

**Recovery cap exhausted:** After 6 container restarts in 24h, the host writes `/data/aviationwx/recovery-exhausted.json` (visible in the web UI status and `/healthz` as unhealthy). Cleared when `/readyz` returns 200 or a restart succeeds. Requires manual intervention until the condition clears.

**Manual update:**
```bash
sudo aviationwx update
```

Supervisor **upgrade checks** compare the running bridge semver and the **GitHub release** for your channel (not the Docker `:latest` tag alone). The web UI still shows the configured local image tag from `configured-image-tag.txt` / `last-known-good.txt` when it differs from the running version.

**Check status:**
```bash
sudo /usr/local/bin/aviationwx-supervisor.sh status
```

**Rollback** (recreate container from last-known-good):
```bash
sudo /usr/local/bin/aviationwx-container-start.sh "$(cat /data/aviationwx/last-known-good.txt)"
```

---

## Docker (IT-Managed)

For environments with existing Docker infrastructure. The image is a standard multi-arch Linux container, so it runs anywhere Docker runs Linux containers - Linux, macOS, or Windows (Docker Desktop / WSL2).

### Basic Deployment

```bash
docker pull ghcr.io/alexwitherspoon/aviationwx-org-bridge:latest

docker run -d \
  --name aviationwx-org-bridge \
  --restart=unless-stopped \
  --network host \
  -v /opt/aviationwx/data:/data \
  --tmpfs /dev/shm:size=200m \
  ghcr.io/alexwitherspoon/aviationwx-org-bridge:latest
```

### Docker Compose

```yaml
services:
  aviationwx-org-bridge:
    image: ghcr.io/alexwitherspoon/aviationwx-org-bridge:latest
    container_name: aviationwx-org-bridge
    restart: unless-stopped
    network_mode: host
    volumes:
      - ./data:/data
    tmpfs:
      - /dev/shm:size=200m
    environment:
      - LOG_LEVEL=info
```

### Version Pinning

For production stability:

```yaml
# Pin to specific version
image: ghcr.io/alexwitherspoon/aviationwx-org-bridge:1.0.0

# Or pin to minor version (gets patches)
image: ghcr.io/alexwitherspoon/aviationwx-org-bridge:1.0
```

### Updating

```bash
docker pull ghcr.io/alexwitherspoon/aviationwx-org-bridge:latest
docker stop aviationwx-org-bridge
docker rm aviationwx-org-bridge
docker run -d ... # same run command
```

Or use your existing update tooling (Watchtower, Portainer, ArgoCD, etc.)

### Web console update banner

The bridge checks GitHub for new releases in all deployments. **Applying** an update from the web UI requires the supervised install path:

| Deployment | `AVIATIONWX_SELF_UPDATE` | Web UI behavior |
|------------|--------------------------|-----------------|
| Supervised install (`install.sh` + supervisor) | `1` (default in `aviationwx-container-start.sh`; set `AVIATIONWX_SELF_UPDATE=0` to disable) | Banner applies update via host supervisor |
| Docker / docker-compose (IT-managed) | unset (default) | Banner shows version availability and links to release notes; `POST /api/update` returns 409 |

Do not mount the Docker socket into the bridge container to enable in-container updates.

---

## Configuration

### Initial Setup

1. Open web console at `http://<ip>:1229`
2. Log in with default username/password (`admin` / `aviationwx`)
3. **Change the password immediately**
4. Set your timezone
5. Add cameras with their SFTP credentials

### Forgot the console password

The console password is stored as a bcrypt hash on the device. If you forget it, reset
it over SSH. On a supervised install the bridge runs in Docker, and the CLI runs the
reset inside the container and restarts it:

```bash
ssh <your-device-ip>
sudo aviationwx set-web-password 'a new password'
```

The login screen's "Sign in" card shows the same command as a hint. The reset requires a
bridge image that supports `set-web-password` (it runs inside the container); if the
image is older, update the bridge first, otherwise the command reports an error instead
of silently succeeding. Fresh installs and password changes store only a bcrypt hash in
the live config; an install upgraded from an older version keeps its previous value in
the config until the password is next changed, and the reset keeps a backup copy
(`global.json.bak`) that can retain that previous value. The password also appears on
the command line and in the login shell's history for the moment you run the reset. The
bridge container must be running for the reset; if it is down, bring it up first with
`sudo aviationwx recovery` or by restarting the supervised service.

Hashed console auth costs CPU per attempt, so failed console logins are throttled per
source IP (a short lockout after repeated failures) to keep brute force slow and bounded
on low-power devices. The budget is per source IP, so every operator behind one shared
egress IP (for example a corporate VPN or NAT) shares a single failed-login budget and
collectively lock each other out for a minute.

### Get SFTP Credentials

Contact [contact@aviationwx.org](mailto:contact@aviationwx.org) to obtain upload credentials for your cameras.

### Example Configuration

```json
{
  "version": 2,
  "timezone": "America/Chicago",
  "cameras": [
    {
      "id": "kord-west",
      "name": "KORD West Runway",
      "type": "http",
      "enabled": true,
      "snapshot_url": "http://192.168.1.100/snapshot.jpg",
      "capture_interval_seconds": 60,
      "upload": {
        "host": "upload.aviationwx.org",
        "port": 2222,
        "username": "your-username",
        "password": "your-password",
        "base_path": "/files"
      }
    }
  ],
  "web_console": {
    "enabled": true,
    "port": 1229,
    "password": "your-secure-password"
  }
}
```

---

## Security

### Hardening Checklist

- [ ] Change default web console password
- [ ] Use HTTPS proxy if exposing to internet (Caddy, nginx, Tailscale)
- [ ] Restrict file permissions: `chmod 600 /data/aviationwx/global.json` and `chmod 600 /data/aviationwx/cameras/*.json`
- [ ] Enable firewall, allow only necessary ports
- [ ] Keep system and Docker updated

### Remote Access

**Recommended: Tailscale**

```bash
# Install Tailscale on host
curl -fsSL https://tailscale.com/install.sh | sh
sudo tailscale up

# Access via Tailscale IP (no port forwarding needed)
http://100.x.x.x:1229
```

**Alternative: Reverse Proxy with HTTPS**

```bash
# Example with Caddy
# Caddyfile
aviationwx.yourdomain.com {
    reverse_proxy localhost:1229
}
```

---

## Monitoring

### Health Endpoints

| Endpoint | Purpose |
|----------|---------|
| `/readyz` | Process readiness (Docker health check; 503 when the scheduler is not running) |
| `/healthz` | Process and orchestrator status (503 when the scheduler is not running) |
| `/api/status` | Detailed system status (JSON) |

```bash
# Process readiness (matches Docker HEALTHCHECK)
curl -s -o /dev/null -w "%{http_code}\n" http://localhost:1229/readyz

# Process health
curl http://localhost:1229/healthz

# Detailed status
curl http://localhost:1229/api/status | jq
```

### Logs

```bash
# Docker logs
docker logs aviationwx-org-bridge -f

# Last 100 lines
docker logs aviationwx-org-bridge --tail=100

# Supervisor logs (supervised install only)
cat /data/aviationwx/supervisor.log
```

### Metrics (Status Response)

```json
{
  "version": "1.0.0",
  "git_commit": "abc1234",
  "running": true,
  "uptime_seconds": 86400,
  "cameras": [...],
  "upload_stats": {
    "total": 1440,
    "success": 1438,
    "failed": 2
  },
  "ntp_healthy": true,
  "update": {
    "available": false,
    "latest_version": "1.0.0"
  }
}
```

---

## Queue Storage Configuration

The bridge uses a RAM-based filesystem (tmpfs) to store images waiting for upload. This protects SD cards from write wear and provides fast I/O, but the size must be configured appropriately for your setup.

### Why This Matters

Images queue up when:
- Upload connection is temporarily unavailable
- Network is slower than capture rate
- SFTP server is briefly unreachable

The queue must be large enough to hold images during these periods without losing data.

### Sizing Recommendations

| Setup | Image Size (typical) | 10-min Backlog | Recommended tmpfs |
|-------|---------------------|----------------|-------------------|
| 1-2 cameras @ 1080p | ~1 MB | ~20 images | `100m` |
| 3-4 cameras @ 1080p | ~1 MB | ~40 images | `200m` (default) |
| 1-2 cameras @ 4K | ~3-5 MB | ~20 images | `200m` |
| 3-4 cameras @ 4K | ~3-5 MB | ~40 images | `300m` or higher |

**Note**: tmpfs is RAM. The supervised install sizes it from available RAM (smaller on ~1GB boards); the Docker path defaults to `200m`. Either way it sits alongside application memory (typically 150-300MB); raise it only for more cameras or higher resolution.

### Checking Current Usage

The web UI dashboard shows queue storage usage in real-time:
- **Healthy** (green): Under 50% capacity
- **Catching Up** (yellow): 50-80% capacity  
- **Critical** (red): Over 80% capacity

You can also check via API:
```bash
curl http://localhost:1229/api/status | jq '.orchestrator.queue_storage'
```

### Changing the tmpfs Size

The tmpfs size is set at container startup and cannot be changed without restarting the container.

#### Supervised install (install script)

By default the supervised install sizes tmpfs automatically from available RAM (smaller on ~1GB boards, larger on roomier ones). To pin a specific size, set `AVIATIONWX_TMPFS_SIZE` in the environment file, then restart:

```bash
# Edit the environment file
sudo nano /data/aviationwx/environment

# Uncomment and set a Docker size token (e.g. 200m, 1g):
AVIATIONWX_TMPFS_SIZE=300m

# Restart to re-read the environment file and apply
sudo systemctl restart aviationwx-container.service
```

An invalid value is ignored and the automatic RAM-derived size is used.

#### Docker Run

Change the `--tmpfs` size parameter:

```bash
docker stop aviationwx-org-bridge
docker rm aviationwx-org-bridge
docker run -d \
  --name aviationwx-org-bridge \
  --restart=unless-stopped \
  --network host \
  -v /data/aviationwx:/data \
  --tmpfs /dev/shm:size=300m \
  ghcr.io/alexwitherspoon/aviationwx-org-bridge:latest
```

#### Docker Compose

Update the `tmpfs` size in your compose file:

```yaml
services:
  aviationwx-org-bridge:
    # ... other config ...
    tmpfs:
      - /dev/shm:size=300m  # Increased from default 200m
```

Then recreate the container:
```bash
docker-compose down
docker-compose up -d
```

#### Using Environment Variable (Docker Compose)

For easier management, use the `AVIATIONWX_TMPFS_SIZE` environment variable:

```yaml
services:
  aviationwx-org-bridge:
    # ... other config ...
    tmpfs:
      - /dev/shm:size=${AVIATIONWX_TMPFS_SIZE:-200m}
```

Then set in your `.env` file:
```bash
AVIATIONWX_TMPFS_SIZE=300m
```

### Application-Level Queue Settings

In addition to the tmpfs size (filesystem limit), the application has its own queue limits in `global.json` (`queue` object):

```json
{
  "queue": {
    "max_total_size_mb": 100,    // Max total queue size (all cameras)
    "max_heap_mb": 400           // Trigger emergency thin if heap exceeds this
  }
}
```

The `max_total_size_mb` should be less than or equal to your tmpfs size. If you increase tmpfs, you may also want to increase this setting.

---

## Resource Limits

### Low-memory boards (1GB)

The bridge is optimized for low memory:

- Queue stored in tmpfs (RAM): 200MB default
- Heap limit: 400MB
- Typical usage: 150-300MB total

```yaml
# Optional: enforce limits in Docker
deploy:
  resources:
    limits:
      memory: 400M
```

### Disk Usage

Config and logs stored in `/data` volume (~10MB typical).

Queue stored in tmpfs (`/dev/shm`) - no SD card wear.

---

## Backup & Recovery

### Backup Config

Supervised installs store config under `/data/aviationwx/` on the host (mounted at `/data` in the container): `global.json`, `cameras/*.json`, plus SSH host key files (`ssh_known_hosts`, `upload_ssh_trusted_keys.json`).

```bash
# Manual backup (supervised install host paths)
sudo tar czf ~/aviationwx-config-backup.tar.gz -C /data aviationwx

# Or via Docker volume name
docker run --rm \
  -v aviationwx-data:/data \
  -v $(pwd):/backup \
  alpine tar czf /backup/aviationwx-backup.tar.gz -C /data .
```

### Restore Config

```bash
# Extract backup (adjust archive path)
sudo tar xzf ~/aviationwx-config-backup.tar.gz -C /data

# Restart
docker restart aviationwx-org-bridge
```

### Complete Recovery

If device fails:

1. Flash a fresh OS image for your board (for example Raspberry Pi OS, or your SBC vendor's Debian/Ubuntu image)
2. Run install script: `curl ... | sudo bash`
3. Restore config backup
4. Cameras will resume uploading

---

## Troubleshooting

### Container Won't Start

```bash
# Check logs
docker logs aviationwx-org-bridge

# Validate global config (supervised install host path)
python3 -m json.tool /data/aviationwx/global.json

# Check resources
free -h
df -h
```

### Camera Capture Fails

```bash
# Test camera URL from host
curl -v http://192.168.1.100/snapshot.jpg

# Check camera auth in config
# Verify network connectivity to camera
```

### Upload Fails

```bash
# Check SFTP credentials
# Check firewall allows outbound port 2222

# Test connection
ssh -p 2222 your-username@upload.aviationwx.org

# Compare live SSH host key with HTTPS roster (requires aviationwx.org roster endpoint deployed)
UPLOAD_HOST=upload.aviationwx.org
curl -fsS "https://${UPLOAD_HOST}/.well-known/aviationwx-upload-ssh-host-keys.json" | jq .
ssh-keyscan -p 2222 -t rsa,ed25519 "${UPLOAD_HOST}" 2>/dev/null | ssh-keygen -lf -

# On the bridge (container paths; same files under /data/aviationwx/ on the supervised host)
cat /data/ssh_known_hosts
cat /data/upload_ssh_trusted_keys.json
```

Settings → Upload Configuration → **SFTP server identity** shows live server key, pinned key, and trusted roster status. A `Mismatch` status with a trusted roster usually clears after the bridge refreshes the roster and reconnects. Do not delete `ssh_known_hosts` unless support directs it; trusted rotations update the pin automatically when the new key is in the roster.

### Memory Issues

```bash
# Check container memory
docker stats aviationwx-org-bridge

# Check queue storage usage
curl http://localhost:1229/api/status | jq '.orchestrator.queue_storage'
```

If memory usage is consistently high:
- Check queue storage in web UI - if it's backing up, investigate upload issues
- Reduce image resolution via camera settings or `image.max_width` in config
- Increase capture interval to reduce queue buildup
- If queue is healthy but memory is high, tmpfs may be oversized

If queue shows "Critical" status frequently:
- Increase tmpfs size (see [Queue Storage Configuration](#queue-storage-configuration))
- Check upload connection stability
- Reduce image quality to decrease file sizes

---

## Support

- **Documentation**: [github.com/alexwitherspoon/aviationwx-bridge](https://github.com/alexwitherspoon/aviationwx-bridge)
- **Issues**: [GitHub Issues](https://github.com/alexwitherspoon/aviationwx-bridge/issues)
- **Credentials**: [contact@aviationwx.org](mailto:contact@aviationwx.org)
