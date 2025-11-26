#!/usr/bin/env bash

set -euo pipefail

# Avoid macOS打包时写入扩展属性，解压时减少无关告警。
export COPYFILE_DISABLE=1

# Optional: override APP_NAME to change output binary name.
APP_NAME="${APP_NAME:-logmonitoring}"
CONFIG_SAMPLE="config.example.yaml"
# Use local build cache by default to避免宿主环境权限问题，可通过 GOCACHE 覆盖。
export GOCACHE="${GOCACHE:-$(pwd)/.cache}"

# GOOS/GOARCH pairs to build. Extend as needed.
MATRIX=(
  "linux amd64"
  "linux arm64"
  "darwin amd64"
  "darwin arm64"
)

mkdir -p dist

if [[ ! -f "${CONFIG_SAMPLE}" ]]; then
  echo "Missing ${CONFIG_SAMPLE}, aborting." >&2
  exit 1
fi

for pair in "${MATRIX[@]}"; do
	read -r GOOS GOARCH <<<"${pair}"
	echo "Building ${GOOS}/${GOARCH}..."
	ext=""
	if [[ "${GOOS}" == "windows" ]]; then
    ext=".exe"
  fi
  target_dir="dist/${GOOS}/${GOARCH}"
  mkdir -p "${target_dir}"

  bin_path="${target_dir}/${APP_NAME}${ext}"
  GOOS="${GOOS}" GOARCH="${GOARCH}" CGO_ENABLED=0 go build -o "${bin_path}" .

  pkg_base="${APP_NAME}_${GOOS}_${GOARCH}"
  staging_dir="dist/${pkg_base}"
  rm -rf "${staging_dir}"
  mkdir -p "${staging_dir}"
  cp "${bin_path}" "${staging_dir}/"
  cp "${CONFIG_SAMPLE}" "${staging_dir}/"

  # Package binary + default config into an archive, keeping a top-level directory.
  if [[ "${GOOS}" == "windows" ]]; then
    (cd dist && zip -qr "${pkg_base}.zip" "${pkg_base}")
  else
    (cd dist && tar -czf "${pkg_base}.tar.gz" "${pkg_base}")
  fi

	rm -rf "${staging_dir}"
	rm -rf "${target_dir}"
done

# 清理构建过程产生的空目录（保留 dist 本身）。
find dist -mindepth 1 -maxdepth 1 -type d -empty -delete

echo "Build artifacts are in ./dist"
