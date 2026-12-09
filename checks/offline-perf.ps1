param([Parameter(Mandatory=$true)][string]$Tag,[Parameter(Mandatory=$true)][string]$Id,[int]$Trials=2,[string]$Case="")
$ErrorActionPreference = 'Stop'
$net = "torr-perf-$Id"
$server = "torr-perf-server-$Id"
$node = 'node:24-alpine3.24@sha256:116b800c3754b440ee0aa3ed2f20f5bf3d99a554bfd9adeea09ea8017f6e85f5'
docker network create --internal $net | Out-Null
if ($LASTEXITCODE -ne 0) { throw 'Could not create isolated test network' }
try {
    docker run -d --name $server --network $net --read-only --cap-drop=ALL --security-opt=no-new-privileges --tmpfs /state:rw,uid=65532,gid=65532,mode=0700 --tmpfs /offline:rw,uid=65532,gid=65532,mode=0700,size=8g "torrserver-offline:$Tag" | Out-Null
    if ($LASTEXITCODE -ne 0) { throw 'Could not start test server' }
    try {
        docker run --rm --network $net --read-only --cap-drop=ALL --security-opt=no-new-privileges --user 1000:1000 --env "TORR_TEST_HOST=$server" --env "TORR_BENCH_TRIALS=$Trials" --env "TORR_BENCH_CASE=$Case" --mount "type=bind,source=$PSScriptRoot\offline-perf.cjs,target=/test.cjs,readonly" $node node /test.cjs
        if ($LASTEXITCODE -ne 0) {
            docker logs --tail 18 $server 2>&1 | Select-String 'offline:|panic|error listen'
            throw 'Performance check failed'
        }
    } finally {
        docker rm -f $server | Out-Null
    }
} finally {
    docker network rm $net | Out-Null
}