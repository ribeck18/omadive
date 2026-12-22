#!/bin/bash
# Resolve the plugin symlink before looking for its matching checkout.
# Packaged and standalone plugins use the installed command.
plugin=$(realpath -- "$(dirname -- "$0")") || exit 1
if [[ $plugin == */plugin/omadive ]]; then
  root=${plugin%/plugin/omadive}
  if [[ -f $root/go.mod && -f $root/cmd/omadive/main.go ]]; then
    binary="$root/bin/omadive"
    if [[ -x $root/omadive && ( ! -x $binary || $root/omadive -nt $binary ) ]]; then
      binary="$root/omadive"
    fi
    if [[ -x $binary ]]; then
      exec "$binary" start
    fi
  fi
fi
exec omadive start
