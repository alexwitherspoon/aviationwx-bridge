#!/usr/bin/env bats

# Tests for the aviationwx host CLI set-web-password command, with a stubbed docker
# binary and the root check overridden so they run in CI without sudo.

setup() {
    # Override the root check so the tests run in CI without sudo, against a stubbed docker.
    export AVIATIONWX_ALLOW_NON_ROOT=1
    BIN_DIR="${BATS_TEST_TMPDIR}/bin"
    mkdir -p "$BIN_DIR"
    export PATH="${BIN_DIR}:${PATH}"
    export DOCKER_CALLS="${BATS_TEST_TMPDIR}/docker-calls"
    : > "$DOCKER_CALLS"
    cat >"$BIN_DIR/docker" <<'EOF'
#!/bin/bash
if [ "${1:-}" = "ps" ]; then
    echo "aviationwx-org-bridge"
    exit 0
fi
if [ "${1:-}" = "exec" ]; then
    # A current image prints the success marker; MOCK_NO_MARKER simulates an older
    # image whose binary starts a server and exits 0 without changing the password.
    if [ -z "${MOCK_NO_MARKER:-}" ]; then
        echo "Web console password updated."
    fi
    echo "$*" >> "${DOCKER_CALLS}"
    exit 0
fi
echo "$*" >> "${DOCKER_CALLS}"
exit 0
EOF
    chmod +x "$BIN_DIR/docker"
}

@test "set-web-password requires a password argument" {
    run bash "$BATS_TEST_DIRNAME/../aviationwx" set-web-password
    [ "$status" -ne 0 ]
    [[ "$output" == *"Usage: sudo aviationwx set-web-password"* ]]
}

@test "set-web-password runs docker exec and restarts the container" {
    run bash "$BATS_TEST_DIRNAME/../aviationwx" set-web-password 'newpass'
    [ "$status" -eq 0 ]
    grep -q "exec aviationwx-org-bridge /usr/local/bin/bridge set-web-password newpass" "$DOCKER_CALLS"
    grep -q "restart aviationwx-org-bridge" "$DOCKER_CALLS"
}

@test "set-web-password fails loudly when the image does not support it" {
    export MOCK_NO_MARKER=1
    run bash "$BATS_TEST_DIRNAME/../aviationwx" set-web-password 'newpass'
    [ "$status" -eq 1 ]
    [[ "$output" == *"does not support set-web-password"* ]]
    # The container must not be restarted over a no-op.
    ! grep -q "restart aviationwx-org-bridge" "$DOCKER_CALLS"
}
