param([string]$Tag = 'matrix152-local.5', [string]$Id = 'fat', [string]$Wbps = '25000000', [string]$SeedRate = '10')
# Playback from the middle of an episode on a FAT32 image with throttled synchronous writes.
# The server container is privileged: it creates and mounts the image on a loop device of its own.
$ErrorActionPreference = 'Continue'
$net = "torr-fat-$Id"
$server = "torr-fat-server-$Id"
$node = 'node:24-alpine3.24@sha256:116b800c3754b440ee0aa3ed2f20f5bf3d99a554bfd9adeea09ea8017f6e85f5'
docker build -q --build-arg "TAG=$Tag" -t "torrserver-fat:$Tag" "$PSScriptRoot\fat" | Out-Null
if ($LASTEXITCODE -ne 0) { throw 'Could not build the FAT test image' }
docker network create --internal $net | Out-Null
if ($LASTEXITCODE -ne 0) { throw 'Could not create isolated test network' }
$code = 1
try {
    docker run -d --name $server --network $net --privileged --tmpfs /data:rw,size=10g --env FAT_SIZE=8G --env "WBPS=$Wbps" --env FAT_OPTS=sync "torrserver-fat:$Tag" | Out-Null
    if ($LASTEXITCODE -ne 0) { throw 'Could not start test server' }
    try {
        docker run --rm --network $net --read-only --cap-drop=ALL --security-opt=no-new-privileges --user 1000:1000 --env "TORR_TEST_HOST=$server" --env FINISH_MS=900000 --env "SEED_RATE=$SeedRate" --mount "type=bind,source=$PSScriptRoot\fat-seek.cjs,target=/test.cjs,readonly" $node node /test.cjs
        $code = $LASTEXITCODE
        docker exec $server sh -c 'ls -lR /offline | head -30'
        if ($code -ne 0) { cmd /c "docker logs --tail 30 $server 2>&1" | Select-String 'offline:|panic' }
    } finally {
        docker exec $server sh -c 'umount /offline; losetup -d $(cat /data/loopdev)' 2>&1 | Out-Null
        docker rm -f $server | Out-Null
    }
} finally {
    docker network rm $net | Out-Null
}
if ($code -ne 0) { throw 'FAT playback check failed' }
