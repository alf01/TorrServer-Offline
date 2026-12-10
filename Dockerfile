ARG ALPINE_IMAGE=alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf
ARG NODE_IMAGE=node:24-alpine3.24@sha256:116b800c3754b440ee0aa3ed2f20f5bf3d99a554bfd9adeea09ea8017f6e85f5
ARG GO_IMAGE=golang:1.27.4-alpine3.24@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280

FROM ${ALPINE_IMAGE} AS source
WORKDIR /src
COPY server/ ./server/
COPY web/ ./web/
COPY gen_web.go ./

FROM ${NODE_IMAGE} AS web
WORKDIR /src/web
COPY --from=source /src/web/package.json /src/web/yarn.lock ./
RUN yarn install --frozen-lockfile --ignore-scripts --non-interactive --network-timeout 120000
COPY --from=source /src/web/ ./
RUN --network=none NODE_OPTIONS=--openssl-legacy-provider CI=false GENERATE_SOURCEMAP=false yarn build

FROM ${GO_IMAGE} AS build
ENV GOTOOLCHAIN=local CGO_ENABLED=0
WORKDIR /src/server
COPY --from=source /src/server/go.mod /src/server/go.sum ./
RUN go mod download && go mod verify
COPY --from=source /src/server/ ./
RUN go get golang.org/x/net@v0.63.0 golang.org/x/image@v0.48.0 golang.org/x/text@v0.44.0 \
    && go mod download && go mod verify
COPY --from=source /src/gen_web.go /src/gen_web.go
COPY --from=web /src/web/build /src/web/build
RUN --network=none cd /src && go run gen_web.go
COPY torrent-offline-requests.go /src/
RUN --network=none cp -R /go/pkg/mod/github.com/tsynik/torrent@v1.2.34 /src/torrent \
    && chmod u+w /src/torrent \
    && cp /src/torrent-offline-requests.go /src/torrent/offline_requests.go \
    && go mod edit -replace=github.com/anacrolix/torrent=/src/torrent
RUN --network=none gofmt -w torr/apihelper.go torr/torrent.go torr/offline.go torr/offline_playback.go torr/offline/filestorage.go torr/offline_quota.go torr/offline/layout.go torr/offline/freespace_unix.go torr/offline/freespace_windows.go settings/btsets.go web/api/torrents.go web/api/upload.go web/api/cache.go
RUN --network=none su -s /bin/sh nobody -c 'GOCACHE=/tmp/gocache /usr/local/go/bin/go test -mod=readonly -tags=nosqlite ./torr/offline ./torr ./settings ./web/api'
RUN --network=none go build -mod=readonly -trimpath -tags=nosqlite \
    -ldflags='-s -w -checklinkname=0 -X server/version.Version=MatriX.152-offline.local.6' \
    -o /torrserver ./cmd

FROM ${ALPINE_IMAGE} AS runtime-files
RUN --network=none mkdir -p /runtime/state/torrents /runtime/offline \
    && touch /runtime/state/.keep

FROM scratch AS runtime
LABEL org.opencontainers.image.revision=20dfdf6b01f0e16b3489740fe2d142f7428aa790 \
      org.opencontainers.image.source=https://github.com/ogotalski/TorrServer
COPY --from=runtime-files --chown=65532:65532 /runtime/ /
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /torrserver /usr/local/bin/torrserver
WORKDIR /state
USER 65532:65532
EXPOSE 8090/tcp
ENTRYPOINT ["/usr/local/bin/torrserver"]
CMD ["--path", "/state", "--torrentsdir", "/state/torrents", "--port", "8090"]


FROM torrserver-android-toolchain:r27-local AS android-server
ENV GOTOOLCHAIN=local
COPY --from=build /go/pkg/mod /go/pkg/mod
COPY --from=build /src/server /src/server
COPY --from=build /src/torrent /src/torrent
COPY android-server-overlay/ /src/server/
WORKDIR /src/server
RUN --network=none gofmt -w web/android_lan.go web/android_lan_test.go web/server.go && CGO_ENABLED=0 go test -mod=readonly -tags=nosqlite ./web -run TestAndroidLAN
RUN --network=none set -eu; \
    tools=/opt/android-ndk-r27/toolchains/llvm/prebuilt/linux-x86_64/bin; \
    mkdir -p /artifacts/lib/arm64-v8a /artifacts/lib/armeabi-v7a; \
    CGO_ENABLED=1 GOOS=android GOARCH=arm64 CC="$tools/aarch64-linux-android21-clang" \
      go build -mod=readonly -trimpath -tags=nosqlite -buildmode=pie \
      -ldflags='-s -w -checklinkname=0 -X server/version.Version=MatriX.152-offline.local.6' \
      -o /artifacts/lib/arm64-v8a/libtorrserver.so ./cmd; \
    CGO_ENABLED=1 GOOS=android GOARCH=arm GOARM=7 CC="$tools/armv7a-linux-androideabi21-clang" \
      go build -mod=readonly -trimpath -tags=nosqlite -buildmode=pie \
      -ldflags='-s -w -checklinkname=0 -X server/version.Version=MatriX.152-offline.local.6' \
      -o /artifacts/lib/armeabi-v7a/libtorrserver.so ./cmd; \
    "$tools/llvm-readelf" -h -l /artifacts/lib/arm64-v8a/libtorrserver.so | grep -E 'Machine:|Requesting program interpreter'; \
    "$tools/llvm-readelf" -h -l /artifacts/lib/armeabi-v7a/libtorrserver.so | grep -E 'Machine:|Requesting program interpreter'

FROM eclipse-temurin:17-jdk-jammy@sha256:8fa8154a51eb54bcc7d2579576ed1003beeb81e1efd6b9b2e2bee92d3e42ece3 AS android-pack
COPY --from=android-server /artifacts/lib /app/lib
COPY --from=android-server /opt/android /opt/android
COPY android-app/ /src/
WORKDIR /app
RUN --network=none set -eu; \
    tools=$(dirname "$(find /opt/android -name aapt2 -print -quit)"); \
    android=$(find /opt/android -name android.jar -print -quit); \
    chmod +x "$tools/aapt2" "$tools/zipalign"; \
    mkdir -p /classes /out; \
    "$tools/aapt2" compile --dir /src/res -o /compiled.zip; \
    "$tools/aapt2" link -I "$android" --manifest /src/AndroidManifest.xml -o /tmp/app.apk /compiled.zip; \
    javac --release 8 -cp "$android" -d /classes /src/*.java; \
    java -cp "$tools/lib/d8.jar" com.android.tools.r8.D8 --min-api 26 --lib "$android" --output /app $(find /classes -name '*.class'); \
    jar uf0 /tmp/app.apk classes.dex lib; \
    "$tools/zipalign" -f -P 16 4 /tmp/app.apk /out/TorrServer-microSD-unsigned.apk

FROM scratch AS android-output
COPY --from=android-pack /out/ /
