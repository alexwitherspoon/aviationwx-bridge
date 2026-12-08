#!/bin/bash
# AviationWX.org Bridge - Container Startup
# Started by systemd after boot-update; also used by aviationwx-supervisor.sh on update/rollback.
# Optional first argument: image tag to run (defaults to /data/aviationwx/last-known-good.txt).
# Version: 2.4
# Features: Dynamic resource limits; AVIATIONWX_TMPFS_SIZE override; optional image tag; /readyz healthcheck; host networking

set -euo pipefail

readonly CONTAINER_NAME="aviationwx-org-bridge"
readonly IMAGE_NAME="ghcr.io/alexwitherspoon/aviationwx-org-bridge"
readonly DATA_DIR="${AVIATIONWX_DATA_DIR:-/data/aviationwx}"

# ============================================================================
# RESOURCE DETECTION
# ============================================================================

# Detect total system memory in MB
get_total_memory_mb() {
    local mem_kb
    mem_kb=$(grep MemTotal /proc/meminfo | awk '{print $2}')
    echo $((mem_kb / 1024))
}

# Detect total CPU cores
get_total_cpus() {
    nproc 2>/dev/null || echo 1
}

# Calculate appropriate Docker memory limit based on total RAM
# Strategy:
#   < 1GB:   Use 60% (be very conservative - below recommended minimum)
#   1-2GB:   Use 65% (still conservative - 1GB boards)
#   2-4GB:   Use 70% (balanced - Pi 4 2GB)
#   4-8GB:   Use 75% (comfortable - Pi 4 4GB)
#   > 8GB:   Use 80% (generous - server / Pi 4 8GB)
calculate_memory_limits() {
    local total_mb=$1
    local docker_limit_mb
    local go_limit_mb
    local tmpfs_mb
    
    if [ "$total_mb" -lt 1024 ]; then
        # < 1GB: Very conservative (below recommended minimum; e.g. 768MB * 0.6 = 460MB)
        docker_limit_mb=$((total_mb * 60 / 100))
        go_limit_mb=$((docker_limit_mb * 85 / 100))  # 85% of Docker limit
        tmpfs_mb=100
    elif [ "$total_mb" -lt 2048 ]; then
        # 1-2GB: Conservative (Pi 3B+: 1GB * 0.65 = 650MB)
        docker_limit_mb=$((total_mb * 65 / 100))
        go_limit_mb=$((docker_limit_mb * 88 / 100))
        tmpfs_mb=150
    elif [ "$total_mb" -lt 4096 ]; then
        # 2-4GB: Balanced (Pi 4 2GB: 2GB * 0.7 = 1.4GB)
        docker_limit_mb=$((total_mb * 70 / 100))
        go_limit_mb=$((docker_limit_mb * 90 / 100))
        tmpfs_mb=200
    elif [ "$total_mb" -lt 8192 ]; then
        # 4-8GB: Comfortable (Pi 4 4GB: 4GB * 0.75 = 3GB)
        docker_limit_mb=$((total_mb * 75 / 100))
        go_limit_mb=$((docker_limit_mb * 90 / 100))
        tmpfs_mb=300
    else
        # > 8GB: Generous (Server/Pi 4 8GB)
        docker_limit_mb=$((total_mb * 80 / 100))
        go_limit_mb=$((docker_limit_mb * 90 / 100))
        tmpfs_mb=500
    fi
    
    # Ensure minimums for stability
    [ "$docker_limit_mb" -lt 200 ] && docker_limit_mb=200
    [ "$go_limit_mb" -lt 170 ] && go_limit_mb=170
    [ "$tmpfs_mb" -lt 50 ] && tmpfs_mb=50
    
    echo "$docker_limit_mb $go_limit_mb $tmpfs_mb"
}

# Calculate appropriate CPU limits
# Strategy: Reserve 1 core for OS on multi-core systems
#   1 core:   Use all (no choice)
#   2 cores:  Use 1.5 (leave 0.5 for OS)
#   3 cores:  Use 2 (leave 1 for OS)
#   4+ cores: Use N-1 (leave 1 core for OS)
calculate_cpu_limits() {
    local total_cpus=$1
    local docker_cpus
    local cpu_shares
    
    if [ "$total_cpus" -eq 1 ]; then
        docker_cpus="1"
        cpu_shares=1024  # Full priority (only core)
    elif [ "$total_cpus" -eq 2 ]; then
        docker_cpus="1.5"
        cpu_shares=768   # 75% priority
    else
        docker_cpus=$((total_cpus - 1))
        cpu_shares=768   # 75% priority (OS gets 100%)
    fi
    
    echo "$docker_cpus $cpu_shares"
}

# Read a single KEY=VALUE from an environment file without executing it.
# Returns the last definition; ignores comments and surrounding quotes and
# strips an inline comment or trailing whitespace. Safer than sourcing the
# file, which would run arbitrary shell as root.
read_env_file_var() {
    local file="$1" key="$2" line val
    [ -f "$file" ] || return 0
    line=$(grep -E "^[[:space:]]*${key}=" "$file" 2>/dev/null | tail -n 1) || true
    [ -n "$line" ] || return 0
    val="${line#*=}"
    val="${val#"${val%%[![:space:]]*}"}"   # trim leading whitespace
    val="${val%%[[:space:]]*}"             # take first token (drops inline comments)
    val="${val#\"}"; val="${val%\"}"       # strip double quotes
    val="${val#\'}"; val="${val%\'}"       # strip single quotes
    printf '%s' "$val"
}

# Resolve the /dev/shm tmpfs size token. Honors an explicit AVIATIONWX_TMPFS_SIZE
# override from the process environment or the data-dir environment file;
# otherwise uses the RAM-derived default. The override is a Docker size token
# such as 200m, 1g, or 512000k; an invalid value is ignored with a warning.
resolve_tmpfs_spec() {
    local default_spec="$1"
    local override="${AVIATIONWX_TMPFS_SIZE:-}"
    if [ -z "$override" ]; then
        override=$(read_env_file_var "${DATA_DIR}/environment" "AVIATIONWX_TMPFS_SIZE")
    fi
    if [ -z "$override" ]; then
        printf '%s' "$default_spec"
        return 0
    fi
    if printf '%s' "$override" | grep -Eq '^[0-9]+[kKmMgG]?$'; then
        printf '%s' "$override"
        return 0
    fi
    echo "[$(date -Iseconds)] WARN: ignoring invalid AVIATIONWX_TMPFS_SIZE='${override}'; using ${default_spec}" >&2
    printf '%s' "$default_spec"
    return 0
}

# ============================================================================
# MAIN STARTUP
# ============================================================================

# resolve_start_version maps floating tags to a concrete tag for docker pull (GitHub for latest).
resolve_start_version() {
    local requested="$1"
    if [[ "$requested" =~ ^[0-9]+\.[0-9]+\.[0-9]+([.-][A-Za-z0-9.]+)?$ ]]; then
        echo "$requested"
        return 0
    fi
    if [ "$requested" = "edge" ]; then
        echo "edge"
        return 0
    fi
    local supervisor="${AVIATIONWX_SUPERVISOR:-/usr/local/bin/aviationwx-supervisor.sh}"
    if [ -x "$supervisor" ]; then
        local resolved
        resolved=$(BOOT_MODE=watchdog "$supervisor" print-target-version 2>/dev/null) || true
        resolved=$(printf '%s\n' "$resolved" | head -1 | tr -d '[:space:]')
        if [[ "$resolved" =~ ^[0-9]+\.[0-9]+\.[0-9]+([.-][A-Za-z0-9.]+)?$ ]]; then
            echo "[$(date -Iseconds)] Resolved floating tag to GitHub release: $resolved" >&2
            echo "$resolved"
            return 0
        fi
    fi
    echo "${requested:-latest}"
}

mkdir -p "${DATA_DIR}"

# Version: optional first argument (supervisor update), else last-known-good from boot-update.
REQUESTED_VERSION="${1:-}"
if [ -z "$REQUESTED_VERSION" ]; then
    REQUESTED_VERSION=$(cat "${DATA_DIR}/last-known-good.txt" 2>/dev/null || echo "latest")
fi
echo "$REQUESTED_VERSION" > "${DATA_DIR}/configured-image-tag.txt"
VERSION=$(resolve_start_version "$REQUESTED_VERSION")

# Detect system resources
TOTAL_MEMORY_MB=$(get_total_memory_mb)
TOTAL_CPUS=$(get_total_cpus)

echo "[$(date -Iseconds)] System resources detected:"
echo "  Total Memory: ${TOTAL_MEMORY_MB} MB"
echo "  Total CPUs: ${TOTAL_CPUS}"

# Calculate resource limits
read -r DOCKER_MEM GO_MEM TMPFS_SIZE <<< "$(calculate_memory_limits "$TOTAL_MEMORY_MB")"
read -r DOCKER_CPUS CPU_SHARES <<< "$(calculate_cpu_limits "$TOTAL_CPUS")"

# tmpfs defaults to the RAM-derived size; an explicit AVIATIONWX_TMPFS_SIZE
# override (process env or the data-dir environment file) takes precedence.
TMPFS_SPEC=$(resolve_tmpfs_spec "${TMPFS_SIZE}m")

echo "[$(date -Iseconds)] Calculated resource limits:"
echo "  Docker Memory Limit: ${DOCKER_MEM} MB"
echo "  Go Memory Limit (GOMEMLIMIT): ${GO_MEM} MB"
echo "  tmpfs Size: ${TMPFS_SPEC} (RAM-derived default ${TMPFS_SIZE}m)"
echo "  Docker CPU Limit: ${DOCKER_CPUS} CPUs"
echo "  CPU Shares: ${CPU_SHARES}"

echo "[$(date -Iseconds)] Starting container with version: $VERSION"

echo "[$(date -Iseconds)] Pulling ${IMAGE_NAME}:${VERSION}..."
if ! docker pull "${IMAGE_NAME}:${VERSION}"; then
    if docker image inspect "${IMAGE_NAME}:${VERSION}" >/dev/null 2>&1; then
        echo "[$(date -Iseconds)] WARN: pull failed; using local image ${IMAGE_NAME}:${VERSION}" >&2
    else
        echo "[$(date -Iseconds)] ERROR: failed to pull ${IMAGE_NAME}:${VERSION} and no local image" >&2
        exit 1
    fi
fi

# Remove existing container if present
docker rm -f "$CONTAINER_NAME" 2>/dev/null || true

# Start container with dynamic resource limits
docker run -d \
    --name "$CONTAINER_NAME" \
    --restart no \
    \
    `# Memory limits (calculated based on system RAM)` \
    --memory="${DOCKER_MEM}m" \
    --memory-reservation="$((DOCKER_MEM * 85 / 100))m" \
    --memory-swap="${DOCKER_MEM}m" \
    --oom-kill-disable=false \
    \
    `# CPU limits (calculated based on system cores)` \
    --cpus="${DOCKER_CPUS}" \
    --cpu-shares="${CPU_SHARES}" \
    \
    `# Process limits (prevent fork bombs)` \
    --pids-limit=200 \
    \
    `# Pass Go memory limit as environment variable` \
    -e "GOMEMLIMIT=${GO_MEM}MiB" \
    \
    `# Web UI one-click updates (host supervisor consumes /data/trigger-update; override with AVIATIONWX_SELF_UPDATE=0)` \
    -e "AVIATIONWX_SELF_UPDATE=${AVIATIONWX_SELF_UPDATE:-1}" \
    \
    `# Host networking: the Tempest hub broadcasts UDP to 255.255.255.255:50222 and the interceptor listens on TCP 8090. The default bridge forwards neither LAN broadcasts nor those ports, so the container would never see them. Host net also means the host's own kernel TCP keepalive values apply; Docker rejects net.* sysctls in host network mode, so they are dropped here.` \
    --network host \
    -v "${DATA_DIR}:/data" \
    --tmpfs "/dev/shm:size=${TMPFS_SPEC}" \
    \
    `# Health check` \
    --health-cmd='wget --no-verbose --tries=1 --spider http://127.0.0.1:1229/readyz || exit 1' \
    --health-interval=30s \
    --health-timeout=5s \
    --health-start-period=30s \
    --health-retries=3 \
    \
    "${IMAGE_NAME}:${VERSION}"

echo "[$(date -Iseconds)] Container started successfully with dynamic resource limits"
