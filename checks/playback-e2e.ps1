param([string]$Only = '', [string]$Tag = 'matrix152-local.6')
$ErrorActionPreference = 'Stop'
$net = 'torr-priority-regression-a6c3'
$node = 'node:24-alpine3.24@sha256:116b800c3754b440ee0aa3ed2f20f5bf3d99a554bfd9adeea09ea8017f6e85f5'
docker network create --internal $net | Out-Null
if ($LASTEXITCODE -ne 0) { throw 'Could not create isolated test network' }
try {
    foreach ($edition in @(@{Tag='matrix152-local.1'; Expect='baseline'}, @{Tag=$Tag; Expect='priority'})) {
        if ($Only -and $edition.Expect -ne $Only) { continue }
        $service = "torr-priority-$($edition.Expect)-a6c3"
        docker run -d --name $service --network $net --read-only --cap-drop=ALL --security-opt=no-new-privileges --tmpfs /state:rw,uid=65532,gid=65532,mode=0700 --tmpfs /offline:rw,uid=65532,gid=65532,mode=0700,size=8g "torrserver-offline:$($edition.Tag)" | Out-Null
        if ($LASTEXITCODE -ne 0) { throw "Could not start $service" }
        try {
            docker run --rm --network $net --read-only --cap-drop=ALL --security-opt=no-new-privileges --user 1000:1000 --env "TORR_TEST_HOST=$service" --env "TORR_TEST_EXPECT=$($edition.Expect)" --mount "type=bind,source=$PSScriptRoot\playback-e2e.cjs,target=/test.cjs,readonly" $node node /test.cjs
            if ($LASTEXITCODE -ne 0) {
                docker logs --tail 18 $service 2>&1 | Select-String 'offline:|stream/|panic|error listen'
                throw "Playback test failed for $($edition.Expect)"
            }
        } finally {
            docker rm -f $service | Out-Null
        }
    }
} finally {
    docker network rm $net | Out-Null
}