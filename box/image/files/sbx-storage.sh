#!/bin/bash
# With instance-store NVMe (r8id, m8id), format it, mount it at /mnt/nvme and bind /var/lib/docker and /work onto it;
# without it (r8i, m8i, on-demand fallback types), use the root disk. Runs once at boot, before docker.
set -euo pipefail
exec >> /var/log/sbx-storage.log 2>&1
echo "== $(date -u +%FT%TZ) sbx-storage"
DEV=$(lsblk -d -n -o NAME,MODEL 2>/dev/null | awk '$0 ~ /Instance Storage/ {print "/dev/"$1; exit}')
if [ -z "$DEV" ] && command -v nvme >/dev/null 2>&1; then
  DEV=$(nvme list 2>/dev/null | awk '$0 ~ /Instance Storage/ {print $1; exit}')
fi
mkdir -p /work
if [ -z "$DEV" ]; then
  echo "no instance-store NVMe, using root volume"
  touch /run/sbx-storage.done
  exit 0
fi
echo "instance store: $DEV"
if ! blkid "$DEV" >/dev/null 2>&1; then
  mkfs.ext4 -q -E lazy_itable_init=1,lazy_journal_init=1 -F "$DEV"
fi
mkdir -p /mnt/nvme
mountpoint -q /mnt/nvme || mount -o noatime,nodiratime "$DEV" /mnt/nvme
mkdir -p /mnt/nvme/docker /mnt/nvme/work /var/lib/docker
mountpoint -q /var/lib/docker || mount --bind /mnt/nvme/docker /var/lib/docker
mountpoint -q /work || mount --bind /mnt/nvme/work /work
chmod 755 /work
touch /run/sbx-storage.done
echo "docker and /work on $DEV"
