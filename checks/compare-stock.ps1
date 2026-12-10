param([string]$Tag = 'matrix152-local.6', [string[]]$Variants = @('stock','ours-off','ours-on','ours-fatrw'), [string]$Only = '')
# Paced playback (1 MiB/s, 2 MiB start buffer, 30 MiB ahead) against the official MatriX.152 release:
# start, mid-episode start, few seeds, a seed that leaves, seeks, and watching again without seeds.
# ours-fatrw runs the offline build on a FAT32 image whose flushes are throttled to 10 MB/s.
$ErrorActionPreference = 'Continue'
$node = 'node:24-alpine3.24@sha256:116b800c3754b440ee0aa3ed2f20f5bf3d99a554bfd9adeea09ea8017f6e85f5'
docker build -q -t torrserver-stock:matrix152 "$PSScriptRoot\stock" | Out-Null
docker build -q --build-arg "TAG=$Tag" -t "torrserver-fat:$Tag" "$PSScriptRoot\fat" | Out-Null
foreach ($Variant in $Variants) {
    $net = "torr-cmp-$Variant"; $server = "torr-cmp-server-$Variant"
    docker network create --internal $net | Out-Null
    try {
        $off = '1'
        switch ($Variant) {
            'stock'      { docker run -d --name $server --network $net --read-only --cap-drop=ALL --tmpfs /state:rw,uid=65532,gid=65532 torrserver-stock:matrix152 | Out-Null; $off = '0' }
            'ours-off'   { docker run -d --name $server --network $net --read-only --cap-drop=ALL --tmpfs /state:rw,uid=65532,gid=65532 --tmpfs /offline:rw,uid=65532,gid=65532,size=8g "torrserver-offline:$Tag" | Out-Null; $off = '0' }
            'ours-on'    { docker run -d --name $server --network $net --read-only --cap-drop=ALL --tmpfs /state:rw,uid=65532,gid=65532 --tmpfs /offline:rw,uid=65532,gid=65532,size=8g "torrserver-offline:$Tag" | Out-Null }
            'ours-fatrw' { docker run -d --name $server --network $net --privileged --tmpfs /data:rw,size=10g --env FAT_SIZE=8G --env WBPS=10000000 --env FAT_OPTS=rw "torrserver-fat:$Tag" | Out-Null }
        }
        try {
            docker run --rm --network $net --read-only --cap-drop=ALL --user 1000:1000 --env "TORR_TEST_HOST=$server" --env "OFFLINE=$off" --env "SERVER_LABEL=$Variant" --env "ONLY=$Only" --mount "type=bind,source=$PSScriptRoot\compare-stock.cjs,target=/test.cjs,readonly" $node node /test.cjs
        } finally {
            if ($Variant -like 'ours-fat*') { docker exec $server sh -c 'umount /offline; losetup -d $(cat /data/loopdev)' 2>&1 | Out-Null }
            docker rm -f $server | Out-Null
        }
    } finally { docker network rm $net | Out-Null }
}
