# TorrServer Offline

TorrServer MatriX.152 with persistent offline downloads and playback priority. A file can be played while it is downloading. The verified pieces stay on disk and are reused after a restart.

This is a downstream build of [TorrServer](https://github.com/YouROK/TorrServer) with offline storage work from [ogotalski/TorrServer](https://github.com/ogotalski/TorrServer). The source is based on the integrated MatriX.152 snapshot `20dfdf6b01f0e16b3489740fe2d142f7428aa790`. The tv9 and tv10 changes cover automatic offline downloads, disk accounting, playback and seek priority, storage selection on Android, and segment storage for memory cards. Modified sources and build scripts are distributed under the [GNU GPL v3](LICENSE). See the [original project README](README.upstream.md) for upstream credits.

## Android

Download `TorrServer-microSD-MatriX.152-tv10.apk` from the [release](https://github.com/alf01/TorrServer-Offline/releases/tag/tv10). The APK supports Android 8 and newer on ARMv7 and ARM64, including Android TV. It uses port 8090 and can select a writable removable drive. LAN access can be enabled in the app. A tv10 APK with the release certificate updates a previous build signed with the same certificate, keeping its settings and downloads.

## Docker

Download the `linux-amd64` image archive and `compose.yaml` from the same release. From the directory containing both files, run

```sh
docker load -i TorrServer-MatriX.152-tv10-docker-linux-amd64.tar.gz
docker compose up -d
```

Open [TorrServer on localhost](http://127.0.0.1:8090/). The example binds the web interface to loopback. Its named volume keeps settings, torrent metadata and offline files under `/state`. The default offline folder is `/state/offline`. For a host folder, bind a writable directory to `/offline` and select `/offline` in the server settings. The container runs as UID and GID 65532.

For LAN playback, bind the interface to the server's LAN address and restrict the host firewall rule to the intended subnet. Configure authentication if the network is shared.

## Offline storage

A finished download consists of ordinary files under `<offline folder>/<infohash>/<torrent name>/`. Data that arrives far ahead of the end of a file, for example when playback starts in the middle of an episode, is kept in 16 MiB segment files under `<infohash>/#segments/` instead. FAT32 and exFAT have no sparse files: a write far behind the end of a file makes the card write zeros up to it, which used to stall the whole download for minutes on Android memory cards.

The setting **How to store downloads** chooses what happens to the segments:

- **Ordinary files** (default) writes data close to the end of a file directly into it, and moves verified segments into their files in the background while nothing is playing. At most one extra segment of free space is needed while a segment is moved.
- **Pieces only** keeps every part that is not in a file yet as segments. Each byte is written once, which spares memory cards. The data can be played only through the server.

The mode can be changed at any time. A file whose beginning is in place and whose rest is still in segments is a normal state: it is played, checked and resumed like any other. A segment file is removed only after its copy in the file has been fsynced. If the server stops in the middle of a move, the pieces of that segment are verified by hashing on the next start and downloaded again when they do not match. Downloads made by earlier builds are plain files and need no conversion.

## Build from source

Build the Linux image

```sh
docker build --target runtime -t torrserver-offline:matrix152-local.5 .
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
./checks/playback-edge.ps1 -Tag matrix152-local.5 -Id tv10-edge -Case edge
./checks/playback-edge.ps1 -Tag matrix152-local.5 -Id tv10-pause -Case complete-during-pause
./checks/playback-fat.ps1 -Tag matrix152-local.5
./checks/compare-stock.ps1 -Tag matrix152-local.5
```

`playback-fat.ps1` runs playback from the middle of an episode on a FAT32 image with throttled synchronous writes, then checks that the finished download consists of ordinary files with the right content. It needs a privileged container to mount the image. `compare-stock.ps1` plays the same scenarios with a paced player against the official MatriX.152 release: start, start in the middle of an episode, few seeds, a seed that leaves for longer than the player buffer, seeks, and watching again after the seeds are gone. It reports the start time and the stalls of each server.

These checks use synthetic torrents and temporary storage. They cover playback from a later episode, seeks, pause and reconnect, and missing pieces. Verify downloaded release assets against `SHA256SUMS`.
