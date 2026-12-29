#!/usr/bin/env bash
# Shared deploy target resolution. Source from deploy scripts; do not execute directly.
# XSTATS_HOST: use the existing environment variable when set; otherwise the first
# non-comment line of deploy/host (beside this file).
resolve_xstats_host() {
  if [ -n "${XSTATS_HOST:-}" ]; then
    return 0
  fi
  local deploy_dir host_file line trimmed from_file
  deploy_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
  host_file="$deploy_dir/host"
  if [ ! -f "$host_file" ]; then
    _xstats_host_missing >&2
    exit 1
  fi
  from_file=
  while IFS= read -r line || [ -n "$line" ]; do
    trimmed="${line#"${line%%[![:space:]]*}"}"
    trimmed="${trimmed%"${trimmed##*[![:space:]]}"}"
    [ -z "$trimmed" ] && continue
    case "$trimmed" in
      \#*) continue ;;
    esac
    trimmed="${trimmed%%#*}"
    trimmed="${trimmed#"${trimmed%%[![:space:]]*}"}"
    trimmed="${trimmed%"${trimmed##*[![:space:]]}"}"
    [ -z "$trimmed" ] && continue
    from_file=$trimmed
    break
  done < "$host_file"
  if [ -z "$from_file" ]; then
    _xstats_host_missing >&2
    exit 1
  fi
  XSTATS_HOST=$from_file
  export XSTATS_HOST
}

_xstats_host_missing() {
  cat <<'EOF'
XSTATS_HOST is not set. Configure the deploy SSH target using either:
  export XSTATS_HOST=your-server
  printf '%s\n' 'your-server' > deploy/host   (see deploy/host.example; file is gitignored)
EOF
}