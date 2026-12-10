set -e
mkdir -p /state/torrents /offline
truncate -s "${FAT_SIZE:-3G}" /data/fat.img
mkfs.vfat -F 32 /data/fat.img >/dev/null
LOOP=$(losetup -f --show /data/fat.img)
echo "$LOOP" > /data/loopdev
mount -t vfat -o "uid=65532,gid=65532,${FAT_OPTS:-sync}" "$LOOP" /offline
chown -R 65532:65532 /state
if [ -n "$WBPS" ]; then
  MAJMIN=$(lsblk -dno MAJ:MIN "$LOOP" | tr -d ' ')
  cd /sys/fs/cgroup
  mkdir -p init slow
  echo $$ > init/cgroup.procs
  echo +io > cgroup.subtree_control
  echo "$MAJMIN wbps=$WBPS" > slow/io.max
  echo $$ > slow/cgroup.procs
  echo "throttled $LOOP ($MAJMIN) to $WBPS B/s: $(cat slow/io.max)"
fi
echo "vfat on $LOOP mounted at /offline ($(mount | grep /offline))"
exec su-exec 65532:65532 /usr/local/bin/torrserver --path /state --torrentsdir /state/torrents --port 8090
