#!/usr/bin/env bash
# Check the snapshot artifact before the release workflow can publish it.
set -euo pipefail

shopt -s nullglob
out=${1:-dist}
debs=("$out"/*.deb)
if ((${#debs[@]} != 1)); then
    echo 'expected exactly one deb for the supported host architecture' >&2
    exit 1
fi
deb=${debs[0]}
[[ $(dpkg-deb -f "$deb" Package) == frostyard-nsl ]]
[[ $(dpkg-deb -f "$deb" Architecture) == amd64 ]]
[[ $(dpkg-deb -f "$deb" Depends) == *'login (<< 1:4.16.0-2+really2.42-1~) | util-linux-extra (>= 2.42-1~)'* ]]

# The deb must contain the same executable as the archive and not install
# units, hooks, device rules, or anything in a user's state directories.
paths=$(dpkg-deb --fsys-tarfile "$deb" | tar -tf - | sed '/\/$/d' | LC_ALL=C sort)
[[ $paths == $'./usr/bin/nsl\n./usr/share/doc/frostyard-nsl/THIRD_PARTY_NOTICES.txt\n./usr/share/doc/frostyard-nsl/copyright' ]]
control=$(dpkg-deb --ctrl-tarfile "$deb" | tar -tf - | sed '/\/$/d' | LC_ALL=C sort)
[[ $control == $'control\nmd5sums' || $control == $'./control\n./md5sums' ]]
deb_binary=$(dpkg-deb --fsys-tarfile "$deb" | tar -xOf - ./usr/bin/nsl | sha256sum)
archive_binary=$(tar -xOf "$out/nsl_linux_amd64.tar.gz" nsl | sha256sum)
[[ $deb_binary == "$archive_binary" ]]
printf 'checked %s\n' "$deb"
