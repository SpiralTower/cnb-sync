#!/usr/bin/env bash
set -euo pipefail

readonly default_release_base="https://github.com/SpiralTower/cnb-sync/releases"

usage() {
  cat <<'EOF'
Usage: install.sh [--version VERSION]

Environment:
  CNB_SYNC_VERSION       Release version, for example v1.2.3 or 1.2.3
  CNB_SYNC_INSTALL_DIR   Installation directory (default: /usr/local/bin)
EOF
}

version="${CNB_SYNC_VERSION:-}"
install_dir="${CNB_SYNC_INSTALL_DIR:-/usr/local/bin}"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --version)
      if [[ $# -lt 2 ]]; then
        echo "missing value for --version" >&2
        exit 2
      fi
      version="$2"
      shift 2
      ;;
    --version=*)
      version="${1#*=}"
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "unknown argument: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

if [[ "$(uname -s)" != "Linux" ]]; then
  echo "cnb-sync supports Linux only" >&2
  exit 1
fi

case "$(uname -m)" in
  x86_64|amd64)
    arch="amd64"
    ;;
  aarch64|arm64)
    arch="arm64"
    ;;
  *)
    echo "unsupported architecture: $(uname -m)" >&2
    exit 1
    ;;
esac

release_base="${CNB_SYNC_RELEASE_BASE_URL:-$default_release_base}"
if [[ -n "$version" ]]; then
  version="${version#v}"
  if [[ ! "$version" =~ ^[0-9A-Za-z][0-9A-Za-z._-]*$ ]]; then
    echo "invalid version: $version" >&2
    exit 2
  fi
  download_base="${release_base%/}/download/v${version}"
else
  download_base="${release_base%/}/latest/download"
fi

asset="cnb-sync-linux-${arch}"
tmp_dir="$(mktemp -d)"
cleanup() {
  rm -rf -- "$tmp_dir"
}
trap cleanup EXIT

echo "Downloading ${asset}"
curl -fsSL "${download_base}/${asset}" -o "${tmp_dir}/${asset}"
curl -fsSL "${download_base}/checksums.txt" -o "${tmp_dir}/checksums.txt"

expected="$(
  awk -v artifact="$asset" '
    {
      file = $2
      sub(/^\*/, "", file)
      if (file == artifact) {
        print $1
        exit
      }
    }
  ' "${tmp_dir}/checksums.txt"
)"
if [[ -z "$expected" ]]; then
  echo "checksums.txt does not contain ${asset}" >&2
  exit 1
fi

actual="$(sha256sum "${tmp_dir}/${asset}" | awk '{print $1}')"
if [[ "$actual" != "$expected" ]]; then
  echo "SHA-256 verification failed for ${asset}" >&2
  exit 1
fi

mkdir -p -- "$install_dir"
install -m 0755 "${tmp_dir}/${asset}" "${install_dir}/cnb-sync"
echo "Installed cnb-sync to ${install_dir}/cnb-sync"
