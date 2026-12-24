# shellcheck shell=sh
# Shared POSIX shell helpers. Set repo_root before sourcing this file.

# makefile_var NAME prints the value of the "NAME ?= value" line in the
# Makefile so command-line helpers use the same pinned tool versions as make.
makefile_var() {
  makefile_var_value="$(sed -n "s/^$1[[:space:]]*?=[[:space:]]*//p" "$repo_root/Makefile" | head -n 1)"
  if [ -z "$makefile_var_value" ]; then
    echo "ERROR: no '$1 ?= ...' line in $repo_root/Makefile" >&2
    return 1
  fi
  printf '%s\n' "$makefile_var_value"
}
