#!/usr/bin/env bash
# test/apt.sh <packages...> installs packages on a CI runner. The runners'
# Azure mirror of Ubuntu stalled for hours on 2026-11-11 (every package timed
# out at 20 s and every job hit its time limit), and a mirror step took 7.5 to
# 13.8 runner-minutes a run, so CI keeps the .deb files in a cache
# (actions/cache, keyed on the runner image version and the package list) in
# the directory APT_DEBS names.
#   A hit (a file for every package in APT_DEBS): installs those files with dpkg,
#   with no apt-get update and no download. If that install fails (a dependency the
#   cached files lack: run 44012242557), it installs as on a miss instead of
#   failing the job.
#   A miss: installs from the main archive, with retries, and leaves the .deb of
#   every package it installed, dependencies included, in APT_DEBS, for the cache
#   to save; a file there that is not what is installed is removed. APT_ARCHIVES
#   is where apt leaves its downloads (the default is right on a runner).
# Without APT_DEBS it only installs.
set -euo pipefail
debs=${APT_DEBS:-}
archives=${APT_ARCHIVES:-/var/cache/apt/archives}

if [[ -n $debs ]]; then
  # Hardware video drivers are only recommended by what CI installs, and CI encodes in software. A Mesa one needs
  # the exact mesa-libgallium of its day, so a cached one fails dpkg on a newer image (run 46897674945).
  rm -f "$debs"/{mesa-va-drivers,mesa-vdpau-drivers,va-driver-all,vdpau-driver-all}_*.deb
  # A cache restored from an older image can hold files older than what this image has; dpkg would downgrade to them.
  for deb in "$debs"/*.deb; do
    [[ -e $deb ]] || continue
    installed=$(dpkg-query -W -f='${Version}' "$(dpkg-deb -f "$deb" Package)" 2>/dev/null || true)
    if [[ -n $installed ]] && dpkg --compare-versions "$installed" gt "$(dpkg-deb -f "$deb" Version)"; then rm "$deb"; fi
  done
  # Every package of the list must have its file, or the cache is of another list.
  files=("$(realpath -m "$debs")"/*.deb)
  for p in "$@"; do compgen -G "$debs/${p}_*.deb" >/dev/null || files=(); done
  if [[ ${#files[@]} -gt 0 ]]; then
    echo "installing ${#files[@]} cached .deb files, no mirror"
    # dpkg installs exactly these files and never asks a mirror. apt-get install --no-download, which this replaced,
    # still found archives to fetch with every file of the cache given (queue runs of #184 and #185), so it fell back.
    if sudo dpkg -i "${files[@]}"; then exit 0; fi
    echo "the cached .deb files are not enough; installing from the mirror"
  fi
fi

# The runner's sources name a mirror list, apt-mirrors.txt, which puts the Azure mirror first.
for f in /etc/apt/sources.list.d/ubuntu.sources /etc/apt/sources.list /etc/apt/apt-mirrors.txt; do
  if [[ -f $f ]]; then sudo sed -i 's|http://azure.archive.ubuntu.com|http://archive.ubuntu.com|g' "$f"; fi
done
# Only Ubuntu's own source may decide this install. The runner carries other
# sources (packages.microsoft.com answered 403 on run 46059827953), and apt
# reads every source in sources.list.d on update; one of them failing must not
# fail ours. sourceparts=- ignores the other files, including a broken one.
sources=/etc/apt/sources.list.d/ubuntu.sources
[[ -f $sources ]] || sources=/etc/apt/sources.list
apt_only=(-o "Dir::Etc::sourcelist=$sources" -o Dir::Etc::sourceparts=-)
# So that the archive holds only what this install downloads.
[[ -n $debs ]] && sudo apt-get clean
sudo apt-get "${apt_only[@]}" -o Acquire::Retries=3 update
# --reinstall: a package the runner image already has (fontconfig, fonts-dejavu-core) is
# otherwise never downloaded, so it would leave no .deb and every later run would miss.
# A failed cached install leaves packages unconfigured, and apt refuses to install anything around them until they are
# repaired: this fetches what they lack. With nothing broken it does nothing.
sudo apt-get "${apt_only[@]}" -o Acquire::Retries=3 install -y --fix-broken --no-install-recommends
# Keep the mirror install inside the job's five-minute bound: required packages only.
sudo apt-get "${apt_only[@]}" -o Acquire::Retries=3 install -y --reinstall --no-install-recommends "$@"
if [[ -n $debs ]]; then
  mkdir -p "$debs"
  cp "$archives"/*.deb "$debs"/
  # Without this a file restored from an older image's cache stays beside its replacement and is saved again.
  for deb in "$debs"/*.deb; do
    installed=$(dpkg-query -W -f='${db:Status-Abbrev}${Version}' "$(dpkg-deb -f "$deb" Package)" 2>/dev/null || true)
    [[ $installed == "ii $(dpkg-deb -f "$deb" Version)" ]] || rm "$deb"
  done
fi
