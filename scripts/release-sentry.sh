#!/usr/bin/env bash
# Sourced by release.sh. Only the amd64 host package uses this module.
# The read-only build job checks the program it just built. Archive validation
# in the publisher only inspects bytes, ELF headers and Go metadata.

package_sentry() {
  local version="$1" module=github.com/kuasar-sandbox/gvisor
  local dest="$STAGE/bin/gvisor-bin" dir identity
  export GOOS=linux GOARCH=amd64 GOAMD64=v1 CGO_ENABLED=0 GOEXPERIMENT='' GOFLAGS='' GOWORK=off
  [ "$(uname -sm)" = 'Linux x86_64' ] || fail 'Sentry requires a Linux/amd64 builder'
  mkdir -p "$dest"
  (
    cd "$ROOT/sentry"
    [ "$(go env GOVERSION)" = go1.27.5 ] || fail 'Sentry requires go1.27.5'
    go mod tidy -diff
    go mod edit -json | jq -e '(.Replace | length) == 0' >/dev/null || fail 'Sentry disallows module replacements'
    go list -mod=readonly -m -json "$module" > "$WORK/sentry-module.json"
    dir="$(jq -er 'select(.Version and .Sum and (.Replace == null)) | .Dir' "$WORK/sentry-module.json")"
    go mod verify
    identity="$(go run -mod=readonly "$module/cmd/kuasar-build-id")"
    [[ "$identity" =~ ^kuasar-v1-[0-9a-f]{64}$ ]] || fail 'invalid gVisor build identity'
    go build -trimpath -mod=readonly -buildvcs=false \
      -ldflags "-s -w -X $module/runsc/version.version=$identity" \
      -o "$dest/gvisor_sentry" "$module/runsc/cmd/sentry"
    local flags=(-O2 -ffreestanding -fno-stack-protector -nostdlib -static -no-pie)
    gcc "${flags[@]}" -o "$dest/gvisor-sentry-prewarmer" "$dir/runsc/prewarmer/prewarmer.c"
    gcc "${flags[@]}" -o "$dest/gvisor-proc-umounter" "$dir/runsc/procumounter/procumounter.c"
    "$dest/gvisor_sentry" --version > "$WORK/sentry-version"
    [ "$(head -n 1 "$WORK/sentry-version")" = "runsc version $identity" ] || fail 'Sentry build identity differs'
    go env -json GOROOT GOVERSION > "$WORK/sentry-go.json"
    python3 -B "$TOOL_ROOT/scripts/sentry-manifest.py" "$STAGE" "$version" "$ROOT/sentry" --build "$identity"
  )
  RELEASE_MATERIALS_GO_ENV="$WORK/sentry-go.json"
  release_materials_add_go_binary "$dest/gvisor_sentry" bin/gvisor-bin/gvisor_sentry
  # The fork is the main module, so it does not appear in the dep rows.
  # It also supplies both C helpers.
  dir="$(jq -er .Dir "$WORK/sentry-module.json")"
  release_materials_copy_licenses "$dir" gvisor
}

validate_sentry() {
  local extract="$1" version="$2" name
  for name in gvisor_sentry gvisor-sentry-prewarmer gvisor-proc-umounter; do
    local file="$extract/bin/gvisor-bin/$name"
    [ -x "$file" ] || fail "missing Sentry executable: $name"
    check_target_binary "$file" x86_64
    LC_ALL=C readelf -l "$file" | awk '/INTERP|DYNAMIC/ { exit 1 }' || fail "$name must be statically linked"
  done
  release_materials_require_license "$extract" sentry gvisor
  release_materials_validate_go "$extract" sentry bin/gvisor-bin/gvisor_sentry
  python3 -B "$TOOL_ROOT/scripts/sentry-manifest.py" "$extract" "$version" "$ROOT/sentry"
}
