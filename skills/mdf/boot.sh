#!/bin/sh
# MDF v4 thin entry bootstrapper (POSIX sh).
MDF_VERSION="__MDF_VERSION__"
MDF_CHECKSUMS_SHA256="__MDF_CHECKSUMS_SHA256__"

set -eu

work_tmp=""
stage_dir=""

fail() {
  printf 'mdf: [%s] %s\n' "$1" "$2" >&2
  exit 1
}

cleanup() {
  if [ -n "${work_tmp:-}" ] && [ -d "$work_tmp" ]; then
    rm -rf "$work_tmp"
  fi
  if [ -n "${stage_dir:-}" ] && [ -d "$stage_dir" ]; then
    rm -rf "$stage_dir"
  fi
}

trap cleanup EXIT INT TERM HUP

CR=$(printf '\r')
TAB=$(printf '\t')

trim_ws() {
  _t="$1"
  _t="${_t#"${_t%%[!" $TAB"]*}"}"
  _t="${_t%"${_t##*[!" $TAB"]}"}"
}

is_lower_hex_len() {
  s="$1"
  want="$2"
  [ "${#s}" -eq "$want" ] || return 1
  case "$s" in
    *[!0-9a-f]*) return 1 ;;
    *) return 0 ;;
  esac
}

is_strict_num_id() {
  p="$1"
  [ -n "$p" ] || return 1
  case "$p" in
    *[!0-9]*) return 1 ;;
    0?*) return 1 ;;
    *) return 0 ;;
  esac
}

parse_strict_semver() {
  raw="$1"
  s="${raw#v}"
  [ -n "$s" ] || return 1
  case "$s" in
    *+*) return 1 ;;
  esac
  core="${s%%-*}"
  if [ "$core" != "$s" ]; then
    pre="${s#*-}"
    [ -n "$pre" ] || return 1
    rem="$pre."
    while [ -n "$rem" ]; do
      id="${rem%%.*}"
      rem="${rem#*.}"
      [ -n "$id" ] || return 1
      case "$id" in
        *[!0-9A-Za-z-]*) return 1 ;;
      esac
      case "$id" in
        *[!0-9]*) ;;
        0?*) return 1 ;;
      esac
    done
  fi
  case "$core" in
    *.*.*.*) return 1 ;;
    *.*.*) ;;
    *) return 1 ;;
  esac
  p1="${core%%.*}"
  r1="${core#*.}"
  p2="${r1%%.*}"
  p3="${r1#*.}"
  is_strict_num_id "$p1" && is_strict_num_id "$p2" && is_strict_num_id "$p3" || return 1
  canon_ver="v$s"
  return 0
}

parse_yaml_scalar() {
  trim_ws "$1"
  v="$_t"
  [ -n "$v" ] || return 1
  case "$v" in
    \"*)
      rest="${v#\"}"
      case "$rest" in
        *\"*)
          val="${rest%%\"*}"
          trim_ws "${rest#*\"}"
          tail="$_t"
          case "$tail" in
            ""|\#*) _s="$val"; return 0 ;;
            *) return 1 ;;
          esac
          ;;
        *) return 1 ;;
      esac
      ;;
    \'*)
      rest="${v#\'}"
      case "$rest" in
        *\'*)
          val="${rest%%\'*}"
          trim_ws "${rest#*\'}"
          tail="$_t"
          case "$tail" in
            ""|\#*) _s="$val"; return 0 ;;
            *) return 1 ;;
          esac
          ;;
        *) return 1 ;;
      esac
      ;;
    \#*)
      return 1
      ;;
    *)
      val="$v"
      case "$val" in
        *" #"*) val="${val%% \#*}" ;;
      esac
      case "$val" in
        *"$TAB#"*) val="${val%%"$TAB#"*}" ;;
      esac
      trim_ws "$val"
      val="$_t"
      [ -n "$val" ] || return 1
      _s="$val"
      return 0
      ;;
  esac
}

parse_assign_literal() {
  trim_ws "$1"
  v="$_t"
  [ -n "$v" ] || return 1
  case "$v" in
    \"*)
      rest="${v#\"}"
      case "$rest" in
        *\"*)
          val="${rest%%\"*}"
          trim_ws "${rest#*\"}"
          tail="$_t"
          case "$tail" in
            ""|\#*) ;;
            *) return 1 ;;
          esac
          ;;
        *) return 1 ;;
      esac
      ;;
    \'*)
      rest="${v#\'}"
      case "$rest" in
        *\'*)
          val="${rest%%\'*}"
          trim_ws "${rest#*\'}"
          tail="$_t"
          case "$tail" in
            ""|\#*) ;;
            *) return 1 ;;
          esac
          ;;
        *) return 1 ;;
      esac
      ;;
    *)
      val="$v"
      case "$val" in
        *" #"*) val="${val%% \#*}" ;;
      esac
      case "$val" in
        *"$TAB#"*) val="${val%%"$TAB#"*}" ;;
      esac
      trim_ws "$val"
      val="$_t"
      case "$val" in
        ""|*" "*|*"$TAB"*|*\"*|*\'*) return 1 ;;
      esac
      ;;
  esac
  case "$val" in
    *\$*|*\`*) return 1 ;;
  esac
  _s="$val"
  return 0
}

# Resolve script physical path and repository root while preserving caller PWD.
orig_pwd="$PWD"
script_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)
script_name=$(basename -- "$0")
script_path="$script_dir/$script_name"
if [ -L "$script_path" ] || [ ! -f "$script_path" ]; then
  fail ERR_PIN_MISMATCH "boot.sh must be a regular non-symlink file"
fi
repo_root=$(CDPATH= cd -- "$script_dir/../../.." && pwd -P)
cfg_path="$repo_root/.mdf/config.yaml"
ps1_path="$repo_root/.agents/skills/mdf/boot.ps1"

# Verify self (boot.sh) has unique top-header anchors and no duplicate assignments.
k_sh_ver="MDF_""VERSION"
k_sh_sum="MDF_""CHECKSUMS_SHA256"
sh_in_header=1
sh_ver_count=0
sh_sum_count=0
sh_ver=""
sh_sum=""
while IFS= read -r raw_line || [ -n "$raw_line" ]; do
  line="${raw_line%"$CR"}"
  trim_ws "$line"
  trimmed="$_t"
  case "$trimmed" in
    ""|\#*) continue ;;
  esac
  if [ "$sh_in_header" -eq 1 ]; then
    case "$trimmed" in
      "$k_sh_ver"=*)
        sh_ver_count=$((sh_ver_count + 1))
        parse_assign_literal "${trimmed#"$k_sh_ver="}" || fail ERR_PIN_MISMATCH "invalid $k_sh_ver anchor in boot.sh"
        sh_ver="$_s"
        continue
        ;;
      "$k_sh_sum"=*)
        sh_sum_count=$((sh_sum_count + 1))
        parse_assign_literal "${trimmed#"$k_sh_sum="}" || fail ERR_PIN_MISMATCH "invalid $k_sh_sum anchor in boot.sh"
        sh_sum="$_s"
        continue
        ;;
      *)
        sh_in_header=0
        ;;
    esac
  fi
  case "$trimmed" in
    "$k_sh_ver"=*|*" $k_sh_ver"=*|*"${TAB}$k_sh_ver"=*|*";$k_sh_ver"=*|*"&$k_sh_ver"=*|*"|$k_sh_ver"=*|*"($k_sh_ver"=*)
      fail ERR_PIN_MISMATCH "duplicate or out-of-header $k_sh_ver assignment in boot.sh"
      ;;
    "$k_sh_sum"=*|*" $k_sh_sum"=*|*"${TAB}$k_sh_sum"=*|*";$k_sh_sum"=*|*"&$k_sh_sum"=*|*"|$k_sh_sum"=*|*"($k_sh_sum"=*)
      fail ERR_PIN_MISMATCH "duplicate or out-of-header $k_sh_sum assignment in boot.sh"
      ;;
  esac
done < "$script_path"

if [ "$sh_ver_count" -ne 1 ] || [ "$sh_sum_count" -ne 1 ] || [ "$sh_ver" != "$MDF_VERSION" ] || [ "$sh_sum" != "$MDF_CHECKSUMS_SHA256" ]; then
  fail ERR_PIN_MISMATCH "boot.sh pin anchors are missing, duplicated, or invalid"
fi

# Verify .mdf/config.yaml top-level unique pin keys (zero YAML parser dependency).
if [ -L "$cfg_path" ] || [ ! -f "$cfg_path" ]; then
  fail ERR_PIN_MISMATCH ".mdf/config.yaml is missing or not a regular file"
fi
cfg_ver_count=0
cfg_sum_count=0
cfg_ver=""
cfg_sum=""
while IFS= read -r raw_line || [ -n "$raw_line" ]; do
  line="${raw_line%"$CR"}"
  case "$line" in
    ""|\#*) continue ;;
    " "*|"$TAB"*)
      trim_ws "$line"
      trimmed="$_t"
      case "$trimmed" in
        mdf_version:*|mdf_checksums_sha256:*)
          fail ERR_PIN_MISMATCH "indented pin key in .mdf/config.yaml is forbidden"
          ;;
      esac
      continue
      ;;
    mdf_version:*)
      cfg_ver_count=$((cfg_ver_count + 1))
      parse_yaml_scalar "${line#mdf_version:}" || fail ERR_PIN_MISMATCH "invalid mdf_version in .mdf/config.yaml"
      cfg_ver="$_s"
      ;;
    mdf_checksums_sha256:*)
      cfg_sum_count=$((cfg_sum_count + 1))
      parse_yaml_scalar "${line#mdf_checksums_sha256:}" || fail ERR_PIN_MISMATCH "invalid mdf_checksums_sha256 in .mdf/config.yaml"
      cfg_sum="$_s"
      ;;
  esac
done < "$cfg_path"

if [ "$cfg_ver_count" -ne 1 ] || [ "$cfg_sum_count" -ne 1 ]; then
  fail ERR_PIN_MISMATCH ".mdf/config.yaml must declare unique top-level mdf_version and mdf_checksums_sha256"
fi
if [ "$cfg_ver" != "$MDF_VERSION" ] || [ "$cfg_sum" != "$MDF_CHECKSUMS_SHA256" ]; then
  fail ERR_PIN_MISMATCH "boot.sh pin does not match .mdf/config.yaml"
fi

# Verify .agents/skills/mdf/boot.ps1 symmetric pin anchors (case-insensitive variable scan).
if [ -L "$ps1_path" ] || [ ! -f "$ps1_path" ]; then
  fail ERR_PIN_MISMATCH "boot.ps1 is missing or not a regular file"
fi
ps_in_header=1
ps_ver_count=0
ps_sum_count=0
ps_ver=""
ps_sum=""
while IFS= read -r raw_line || [ -n "$raw_line" ]; do
  line="${raw_line%"$CR"}"
  trim_ws "$line"
  trimmed="$_t"
  case "$trimmed" in
    ""|\#*) continue ;;
  esac
  if [ "$ps_in_header" -eq 1 ]; then
    case "$trimmed" in
      \$[Mm][Dd][Ff][Vv][Ee][Rr][Ss][Ii][Oo][Nn]*)
        trim_ws "${trimmed#\$[Mm][Dd][Ff][Vv][Ee][Rr][Ss][Ii][Oo][Nn]}"
        rest="$_t"
        case "$rest" in
          =*)
            ps_ver_count=$((ps_ver_count + 1))
            parse_assign_literal "${rest#=}" || fail ERR_PIN_MISMATCH "invalid \$MdfVersion anchor in boot.ps1"
            ps_ver="$_s"
            continue
            ;;
        esac
        ps_in_header=0
        ;;
      \$[Mm][Dd][Ff][Cc][Hh][Ee][Cc][Kk][Ss][Uu][Mm][Ss][Ss][Hh][Aa]256*)
        trim_ws "${trimmed#\$[Mm][Dd][Ff][Cc][Hh][Ee][Cc][Kk][Ss][Uu][Mm][Ss][Ss][Hh][Aa]256}"
        rest="$_t"
        case "$rest" in
          =*)
            ps_sum_count=$((ps_sum_count + 1))
            parse_assign_literal "${rest#=}" || fail ERR_PIN_MISMATCH "invalid \$MdfChecksumsSha256 anchor in boot.ps1"
            ps_sum="$_s"
            continue
            ;;
        esac
        ps_in_header=0
        ;;
      *)
        ps_in_header=0
        ;;
    esac
  fi
  scan="$trimmed"
  while :; do
    case "$scan" in
      *\$[Mm][Dd][Ff][Vv][Ee][Rr][Ss][Ii][Oo][Nn]*=*)
        scan="${scan#*\$[Mm][Dd][Ff][Vv][Ee][Rr][Ss][Ii][Oo][Nn]}"
        trim_ws "$scan"
        case "$_t" in
          ==*) ;;
          =*) fail ERR_PIN_MISMATCH "duplicate or out-of-header \$MdfVersion assignment in boot.ps1" ;;
        esac
        ;;
      *) break ;;
    esac
  done
  scan="$trimmed"
  while :; do
    case "$scan" in
      *\$[Mm][Dd][Ff][Cc][Hh][Ee][Cc][Kk][Ss][Uu][Mm][Ss][Ss][Hh][Aa]256*=*)
        scan="${scan#*\$[Mm][Dd][Ff][Cc][Hh][Ee][Cc][Kk][Ss][Uu][Mm][Ss][Ss][Hh][Aa]256}"
        trim_ws "$scan"
        case "$_t" in
          ==*) ;;
          =*) fail ERR_PIN_MISMATCH "duplicate or out-of-header \$MdfChecksumsSha256 assignment in boot.ps1" ;;
        esac
        ;;
      *) break ;;
    esac
  done
done < "$ps1_path"

if [ "$ps_ver_count" -ne 1 ] || [ "$ps_sum_count" -ne 1 ] || [ "$ps_ver" != "$MDF_VERSION" ] || [ "$ps_sum" != "$MDF_CHECKSUMS_SHA256" ]; then
  fail ERR_PIN_MISMATCH "boot.ps1 pin does not match .mdf/config.yaml"
fi

# Validate strict dual-track pin format.
track=""
canon_ver=""
slot_key=""
if is_lower_hex_len "$MDF_VERSION" 40; then
  if [ "$MDF_CHECKSUMS_SHA256" != "source:$MDF_VERSION" ]; then
    fail ERR_PIN_MISMATCH "source-track checksums must equal source:$MDF_VERSION"
  fi
  track="source"
  canon_ver="$MDF_VERSION"
  slot_key="$MDF_VERSION"
elif parse_strict_semver "$MDF_VERSION"; then
  if ! is_lower_hex_len "$MDF_CHECKSUMS_SHA256" 64; then
    fail ERR_PIN_MISMATCH "release-track checksums must be 64 lowercase hex chars"
  fi
  track="release"
  slot_key=$(printf '%.16s' "$MDF_CHECKSUMS_SHA256")
else
  fail ERR_PIN_MISMATCH "invalid mdf_version format: $MDF_VERSION"
fi

# Prefer installed mdf shim delegation unless disabled or already delegated.
if [ "${MDF_NO_SHIM:-}" != "1" ] && [ "${MDF_BOOT_DELEGATED:-}" != "1" ]; then
  shim=""
  if [ -n "${MDF_SHIM:-}" ]; then
    if [ -x "$MDF_SHIM" ] && [ ! -d "$MDF_SHIM" ]; then
      shim="$MDF_SHIM"
    else
      fail ERR_DIST_TOOLCHAIN_MISSING "MDF_SHIM is not executable: $MDF_SHIM"
    fi
  elif shim_found=$(command -v mdf 2>/dev/null); then
    shim="$shim_found"
  fi
  if [ -n "$shim" ]; then
    shim_dir=$(CDPATH= cd -- "$(dirname -- "$shim")" 2>/dev/null && pwd -P || true)
    shim_real="$shim_dir/$(basename -- "$shim")"
    if [ "$shim_real" != "$script_path" ]; then
      MDF_BOOT_DELEGATED=1
      export MDF_BOOT_DELEGATED
      exec "$shim" __dist exec --repo "$repo_root" --version "$MDF_VERSION" --checksums-sha256 "$MDF_CHECKSUMS_SHA256" -- "$@"
    fi
  fi
fi

# Resolve OS/Arch and cache slot directory.
case "$(uname -s)" in
  Darwin) goos="darwin" ;;
  Linux)  goos="linux" ;;
  *)      fail ERR_DIST_UNSUPPORTED_PLATFORM "unsupported OS: $(uname -s)" ;;
esac
case "$(uname -m)" in
  x86_64|amd64)  goarch="amd64" ;;
  arm64|aarch64) goarch="arm64" ;;
  *)             fail ERR_DIST_UNSUPPORTED_PLATFORM "unsupported arch: $(uname -m)" ;;
esac

if [ -n "${MDF_CACHE_HOME:-}" ]; then
  cache_root="$MDF_CACHE_HOME"
elif [ -n "${XDG_CACHE_HOME:-}" ]; then
  cache_root="$XDG_CACHE_HOME/mdf"
elif [ -n "${HOME:-}" ]; then
  cache_root="$HOME/.cache/mdf"
else
  fail ERR_INTERNAL "cannot resolve user home for MDF cache root"
fi

if [ "$track" = "release" ]; then
  slot_dir="$cache_root/versions/$canon_ver/$goos-$goarch/$slot_key"
else
  slot_dir="$cache_root/versions/source/$goos-$goarch/$slot_key"
fi

# Inspect hot cache slot (.ready full-field verification + regular non-empty artifacts).
inspect_hot_slot() {
  dir="$1"
  [ -d "$dir" ] && [ ! -L "$dir" ] || return 1
  ready="$dir/.ready"
  [ -f "$ready" ] && [ ! -L "$ready" ] || return 1
  r_schema="" r_track="" r_ver="" r_pin="" r_bin="" r_skill="" r_yaml="" r_goos="" r_goarch=""
  ready_lines=$(tr '{},' '\n\n\n' < "$ready")
  old_ifs="$IFS"
  IFS='
'
  for raw_entry in $ready_lines; do
    trim_ws "${raw_entry%"$CR"}"
    entry="$_t"
    case "$entry" in
      \"schema_version\"*)
        trim_ws "${entry#*:}"
        r_schema="$_t"
        ;;
      \"track\"*)
        parse_yaml_scalar "${entry#*:}" && r_track="$_s" || true
        ;;
      \"version\"*)
        parse_yaml_scalar "${entry#*:}" && r_ver="$_s" || true
        ;;
      \"pin_checksums_sha256\"*)
        parse_yaml_scalar "${entry#*:}" && r_pin="$_s" || true
        ;;
      \"binary_sha256\"*)
        parse_yaml_scalar "${entry#*:}" && r_bin="$_s" || true
        ;;
      \"skill_md_sha256\"*)
        parse_yaml_scalar "${entry#*:}" && r_skill="$_s" || true
        ;;
      \"openai_yaml_sha256\"*)
        parse_yaml_scalar "${entry#*:}" && r_yaml="$_s" || true
        ;;
      \"goos\"*)
        parse_yaml_scalar "${entry#*:}" && r_goos="$_s" || true
        ;;
      \"goarch\"*)
        parse_yaml_scalar "${entry#*:}" && r_goarch="$_s" || true
        ;;
    esac
  done
  IFS="$old_ifs"

  if [ "$r_schema" != "1" ]; then
    return 1
  fi
  if [ -n "$r_pin" ] && [ "$r_pin" != "$MDF_CHECKSUMS_SHA256" ]; then
    fail ERR_DIST_CHECKSUM_MISMATCH "cache slot digest collision at $dir"
  fi
  if [ "$r_track" != "$track" ] || [ "$r_ver" != "$canon_ver" ] || [ "$r_pin" != "$MDF_CHECKSUMS_SHA256" ] || [ "$r_goos" != "$goos" ] || [ "$r_goarch" != "$goarch" ]; then
    return 1
  fi
  is_lower_hex_len "$r_bin" 64 || return 1
  is_lower_hex_len "$r_skill" 64 || return 1
  is_lower_hex_len "$r_yaml" 64 || return 1
  [ -f "$dir/mdf" ] && [ ! -L "$dir/mdf" ] && [ -s "$dir/mdf" ] && [ -x "$dir/mdf" ] || return 1
  [ -f "$dir/skill/SKILL.md" ] && [ ! -L "$dir/skill/SKILL.md" ] && [ -s "$dir/skill/SKILL.md" ] || return 1
  [ -f "$dir/skill/agents/openai.yaml" ] && [ ! -L "$dir/skill/agents/openai.yaml" ] && [ -s "$dir/skill/agents/openai.yaml" ] || return 1
  return 0
}

if inspect_hot_slot "$slot_dir"; then
  cleanup
  exec "$slot_dir/mdf" "$@"
fi

sha256_file() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | { read -r sum _; printf '%s' "$sum"; }
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | { read -r sum _; printf '%s' "$sum"; }
  else
    return 1
  fi
}

slot_parent=$(dirname -- "$slot_dir")

if [ "$track" = "release" ]; then
  command -v curl >/dev/null 2>&1 || fail ERR_DIST_TOOLCHAIN_MISSING "release track requires curl in PATH"
  if ! command -v sha256sum >/dev/null 2>&1 && ! command -v shasum >/dev/null 2>&1; then
    fail ERR_DIST_TOOLCHAIN_MISSING "release track requires sha256sum or shasum in PATH"
  fi

  base_url="${MDF_RELEASE_BASE_URL:-https://github.com/no7mks/mdf/releases/download/$canon_ver}"
  base_url="${base_url%/}"

  work_tmp=$(mktemp -d "${TMPDIR:-/tmp}/mdf-boot-work.XXXXXX")
  sum_file="$work_tmp/checksums.txt"

  if ! curl -fsSL "$base_url/checksums.txt" -o "$sum_file" 2>/dev/null; then
    fail ERR_DIST_FETCH_FAILED "failed to fetch $base_url/checksums.txt"
  fi
  sum_bytes=$(wc -c < "$sum_file")
  trim_ws "$sum_bytes"
  sum_bytes="$_t"
  if [ "$sum_bytes" -le 0 ] || [ "$sum_bytes" -gt 1048576 ]; then
    fail ERR_DIST_FETCH_FAILED "checksums.txt size out of bounds ($sum_bytes bytes)"
  fi

  got_sum=$(sha256_file "$sum_file") || fail ERR_DIST_TOOLCHAIN_MISSING "sha256 tool unavailable"
  if [ "$got_sum" != "$MDF_CHECKSUMS_SHA256" ]; then
    fail ERR_DIST_CHECKSUM_MISMATCH "Level 1 checksums.txt sha256 mismatch: got $got_sum, want $MDF_CHECKSUMS_SHA256"
  fi

  asset_name="mdf-$goos-$goarch"
  want_bin_sha=""
  while IFS= read -r sum_line; do
    case "$sum_line" in
      *"$CR"*) fail ERR_DIST_CHECKSUM_MISMATCH "checksums.txt must use LF line endings only" ;;
    esac
    case "$sum_line" in
      *"  $asset_name")
        cand="${sum_line%%  *}"
        if [ "$sum_line" = "$cand  $asset_name" ] && is_lower_hex_len "$cand" 64; then
          want_bin_sha="$cand"
          break
        fi
        ;;
    esac
  done < "$sum_file"
  if [ -z "$want_bin_sha" ]; then
    fail ERR_DIST_CHECKSUM_MISMATCH "checksums.txt missing valid entry for $asset_name"
  fi

  if ! curl -fsSL "$base_url/$asset_name" -o "$work_tmp/mdf" 2>/dev/null; then
    fail ERR_DIST_FETCH_FAILED "failed to fetch $base_url/$asset_name"
  fi
  got_bin_sha=$(sha256_file "$work_tmp/mdf") || fail ERR_DIST_TOOLCHAIN_MISSING "sha256 tool unavailable"
  if [ "$got_bin_sha" != "$want_bin_sha" ]; then
    fail ERR_DIST_CHECKSUM_MISMATCH "Level 2 binary $asset_name sha256 mismatch: got $got_bin_sha, want $want_bin_sha"
  fi
  chmod 755 "$work_tmp/mdf"

  mkdir -p "$slot_parent"
  stage_dir=$(mktemp -d "$slot_parent/.tmp.$$.XXXXXXXX")
  cp "$work_tmp/mdf" "$stage_dir/mdf"
  chmod 755 "$stage_dir/mdf"

  if ! "$stage_dir/mdf" __dist stage-slot \
    --dir "$stage_dir" \
    --track release \
    --version "$canon_ver" \
    --checksums-sha256 "$MDF_CHECKSUMS_SHA256" \
    --binary-sha256 "$want_bin_sha" \
    --goos "$goos" \
    --goarch "$goarch" \
    --publish-to "$slot_dir"; then
    rc=$?
    cleanup
    exit "$rc"
  fi
else
  command -v go >/dev/null 2>&1 || fail ERR_DIST_TOOLCHAIN_MISSING "source track requires go in PATH"
  command -v git >/dev/null 2>&1 || fail ERR_DIST_TOOLCHAIN_MISSING "source track requires git in PATH"

  src_repo="${MDF_SOURCE_REPO:-https://github.com/no7mks/mdf.git}"
  case "$src_repo" in
    ""|-*) fail ERR_INVALID_USAGE "invalid MDF_SOURCE_REPO: $src_repo" ;;
  esac
  case "$src_repo" in
    /*|*://*) ;;
    *)
      case "$src_repo" in
        *:*)
          before_colon="${src_repo%%:*}"
          case "$before_colon" in
            */*) src_repo="$orig_pwd/$src_repo" ;;
          esac
          ;;
        *) src_repo="$orig_pwd/$src_repo" ;;
      esac
      ;;
  esac

  work_tmp=$(mktemp -d "${TMPDIR:-/tmp}/mdf-boot-src.XXXXXX")
  src_dir="$work_tmp/repo"
  mkdir -p "$src_dir"

  if ! (
    unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_OBJECT_DIRECTORY GIT_ALTERNATE_OBJECT_DIRECTORIES GIT_COMMON_DIR GIT_CONFIG_PARAMETERS GIT_CONFIG_COUNT GIT_PREFIX
    export GIT_TERMINAL_PROMPT=0 GIT_CONFIG_NOSYSTEM=1 LC_ALL=C
    git -C "$src_dir" init -q >/dev/null 2>&1 || exit 1
    if ! git -C "$src_dir" fetch --depth=1 --no-tags -- "$src_repo" "$MDF_VERSION" >/dev/null 2>&1; then
      rm -rf "$src_dir"
      git clone --no-checkout --no-tags -q -- "$src_repo" "$src_dir" >/dev/null 2>&1 || exit 1
    fi
    git -C "$src_dir" checkout --detach --force -q "${MDF_VERSION}^{commit}" >/dev/null 2>&1 || exit 1
    got_rev=$(git -C "$src_dir" rev-parse --verify "HEAD^{commit}" 2>/dev/null || true)
    [ "$got_rev" = "$MDF_VERSION" ]
  ); then
    fail ERR_DIST_SOURCE_REV_MISMATCH "failed to verify source commit $MDF_VERSION from $src_repo"
  fi

  if ! (
    unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_OBJECT_DIRECTORY GIT_ALTERNATE_OBJECT_DIRECTORIES GIT_COMMON_DIR GIT_CONFIG_PARAMETERS GIT_CONFIG_COUNT GIT_PREFIX
    export CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch"
    cd "$src_dir" && go build -trimpath -buildvcs=true -ldflags="-s -w" -o "$work_tmp/mdf" ./cmd/mdf >/dev/null 2>&1
  ); then
    fail ERR_DIST_BUILD_FAILED "failed to build mdf from source commit $MDF_VERSION"
  fi
  chmod 755 "$work_tmp/mdf"

  mkdir -p "$slot_parent"
  stage_dir=$(mktemp -d "$slot_parent/.tmp.$$.XXXXXXXX")
  cp "$work_tmp/mdf" "$stage_dir/mdf"
  chmod 755 "$stage_dir/mdf"

  if ! "$stage_dir/mdf" __dist stage-slot \
    --dir "$stage_dir" \
    --track source \
    --version "$MDF_VERSION" \
    --checksums-sha256 "$MDF_CHECKSUMS_SHA256" \
    --goos "$goos" \
    --goarch "$goarch" \
    --publish-to "$slot_dir"; then
    rc=$?
    cleanup
    exit "$rc"
  fi
fi

cleanup
exec "$slot_dir/mdf" "$@"
