#!/bin/bash
# Resolve the plugin symlink before looking for its matching checkout, and use
# that checkout's newest build. bin/omadive may be a symlink to omadive-fast.
# Packaged and standalone plugins use the installed command.
plugin=$(realpath -- "$(dirname -- "$0")") || exit 1
if [[ $plugin == */plugin/omadive ]]; then
  root=${plugin%/plugin/omadive}
  if [[ -f $root/go.mod && -f $root/cmd/omadive/main.go ]]; then
    binary=""
    for candidate in "$root/bin/omadive" "$root/bin/omadive-fast" "$root/omadive"; do
      if [[ -f $candidate && -x $candidate && ( -z $binary || $candidate -nt $binary ) ]]; then
        binary=$candidate
      fi
    done
    if [[ -n $binary ]]; then
      exec "$binary" start
    fi
  fi
fi
exec omadive start
