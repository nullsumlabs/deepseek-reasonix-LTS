#!/usr/bin/env bash
# Promote a release out of the npm staging tag. Every dist-tag write is
# 2FA-gated, so the script opens one npm web-auth challenge, prints its link,
# waits for the approval and reuses the returned one-time token for every
# write. Packages already promoted are skipped.
set -euo pipefail

version="${1:-}"
if [[ ! "$version" =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]; then
  echo "usage: $0 MAJOR.MINOR.PATCH" >&2
  exit 1
fi
if [ -z "${NPMJS_AUTH_TOKEN:-}" ]; then
  echo "NPMJS_AUTH_TOKEN is not set" >&2
  exit 1
fi

packages=(
  @nullsumlabs/reasonix-cli
  @nullsumlabs/reasonix-cli-darwin-arm64
  @nullsumlabs/reasonix-cli-darwin-x64
  @nullsumlabs/reasonix-cli-linux-arm64
  @nullsumlabs/reasonix-cli-linux-x64
  @nullsumlabs/reasonix-cli-win32-arm64
  @nullsumlabs/reasonix-cli-win32-x64
)

npm_auth=(env "npm_config_//registry.npmjs.org/:_authToken=$NPMJS_AUTH_TOKEN")

json_field() {
  python3 -c 'import json,sys
try:
    value = json.load(sys.stdin)
    for key in sys.argv[1].split("."):
        value = value[key]
    print(value)
except Exception:
    pass' "$1"
}

add_pkgs=()
rm_pkgs=()
for p in "${packages[@]}"; do
  tags="$(npm view "$p" dist-tags --json 2>/dev/null || echo '{}')"
  latest="$(printf '%s' "$tags" | json_field latest)"
  staging="$(printf '%s' "$tags" | json_field latest-staging)"
  if [ "$latest" != "$version" ]; then add_pkgs+=("$p"); fi
  if [ "$staging" = "$version" ]; then rm_pkgs+=("$p"); fi
done

if [ ${#add_pkgs[@]} -eq 0 ] && [ ${#rm_pkgs[@]} -eq 0 ]; then
  echo "every package already promotes $version; nothing to do"
  exit 0
fi
echo "pending: ${#add_pkgs[@]} latest move(s), ${#rm_pkgs[@]} latest-staging removal(s)"

if [ ${#add_pkgs[@]} -gt 0 ]; then
  challenge="$("${npm_auth[@]}" npm dist-tag add "${add_pkgs[0]}@$version" latest --json < /dev/null 2>/dev/null || true)"
else
  challenge="$("${npm_auth[@]}" npm dist-tag rm "${rm_pkgs[0]}" latest-staging --json < /dev/null 2>/dev/null || true)"
fi

auth_url="$(printf '%s' "$challenge" | json_field error.authUrl)"
done_url="$(printf '%s' "$challenge" | json_field error.doneUrl)"
if [ -z "$done_url" ]; then
  echo "could not open an npm 2FA challenge; npm said:" >&2
  printf '%s\n' "$challenge" | head -c 600 >&2
  echo >&2
  exit 1
fi

echo
echo "Approve this npm 2FA prompt in your browser:"
echo "  $auth_url"
echo
echo "waiting for the approval..."

body="$(mktemp "${TMPDIR:-/tmp}/npm-otp.XXXXXX")"
trap 'rm -f "$body"' EXIT
otp=""
deadline=$((SECONDS + 300))
while [ "$SECONDS" -lt "$deadline" ]; do
  code="$(curl -s -o "$body" -w '%{http_code}' -H "authorization: Bearer $NPMJS_AUTH_TOKEN" "$done_url" || true)"
  if [ "$code" = 200 ]; then
    otp="$(json_field token < "$body")"
    break
  fi
  if [ "$code" != 202 ]; then
    echo "the npm 2FA challenge ended with HTTP $code" >&2
    exit 1
  fi
  sleep 2
done
if [ -z "$otp" ]; then
  echo "timed out waiting for the npm approval" >&2
  exit 1
fi

npm_otp=(env "npm_config_//registry.npmjs.org/:_authToken=$NPMJS_AUTH_TOKEN" "NPM_CONFIG_OTP=$otp" npm)

for p in "${add_pkgs[@]}"; do
  if ! "${npm_otp[@]}" dist-tag add "$p@$version" latest; then
    echo "dist-tag add failed for $p; rerun $0 $version" >&2
    exit 1
  fi
done
for p in "${rm_pkgs[@]}"; do
  if ! "${npm_otp[@]}" dist-tag rm "$p" latest-staging; then
    echo "dist-tag rm failed for $p; rerun $0 $version" >&2
    exit 1
  fi
done

echo "promoted $version to latest on ${#add_pkgs[@]} package(s) and cleared ${#rm_pkgs[@]} staging tag(s)"
