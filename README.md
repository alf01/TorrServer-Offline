# TorrServer Offline

TorrServer MatriX.152 with persistent offline downloads and playback priority. A file can be played while it is downloading. The verified pieces stay in the final file and can be reused after a restart.

This is a downstream build of [TorrServer](https://github.com/YouROK/TorrServer) with offline storage work from [ogotalski/TorrServer](https://github.com/ogotalski/TorrServer). The source is based on the integrated MatriX.152 snapshot `20dfdf6b01f0e16b3489740fe2d142f7428aa790`. The tv9 changes cover automatic offline downloads, disk accounting, playback and seek priority, and storage selection on Android. Modified sources and build scripts are distributed under the [GNU GPL v3](LICENSE). See the [original project README](README.upstream.md) for upstream credits.

## Android

Download `TorrServer-microSD-MatriX.152-tv9.apk` from the [release](https://github.com/alf01/TorrServer-Offline/releases/tag/tv9). The APK supports Android 8 and newer on ARMv7 and ARM64, including Android TV. It uses port 8090 and can select a writable removable drive. LAN access can be enabled in the app. A tv9 APK with the release certificate can update a previous build signed with the same certificate.

## Docker

Download the `linux-amd64` image archive and `compose.yaml` from the same release. From the directory containing both files, run

```sh
docker load -i TorrServer-MatriX.152-tv9-docker-linux-amd64.tar.gz
docker compose up -d
```

Open [TorrServer on localhost](http://127.0.0.1:8090/). The example binds the web interface to loopback. Its named volume keeps settings, torrent metadata and offline files under `/state`. The default offline folder is `/state/offline`. For a host folder, bind a writable directory to `/offline` and select `/offline` in the server settings. The container runs as UID and GID 65532.

For LAN playback, bind the interface to the server's LAN address and restrict the host firewall rule to the intended subnet. Configure authentication if the network is shared.

## Build from source

Build the Linux image

```sh
docker build --target runtime -t torrserver-offline:matrix152-local.4 .
```

Build the unsigned Android APK on an AMD64 Docker host

```sh
docker build -f Dockerfile.android-toolchain --target tools -t torrserver-android-toolchain:r27-local .
docker build --target android-output --output type=local,dest=dist .
```

The Android build produces `dist/TorrServer-microSD-unsigned.apk`. Sign it with your own Android release key when distributing a rebuild. The checked-in Android overlay is applied by the Android build stage.

From PowerShell, run the playback regression and pause/seek checks in an isolated Docker network

```powershell
./checks/playback-e2e.ps1 -Only priority
./checks/playback-edge.ps1 -Tag matrix152-local.4 -Id tv9-edge -Case edge
./checks/playback-edge.ps1 -Tag matrix152-local.4 -Id tv9-pause -Case complete-during-pause
```

These checks use synthetic torrents and temporary storage. They cover playback from a later episode, seeks, pause and reconnect, and missing pieces. Verify downloaded release assets against `SHA256SUMS`.
