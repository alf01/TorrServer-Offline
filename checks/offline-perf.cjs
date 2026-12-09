const assert = require("node:assert/strict");
const {createHash} = require("node:crypto");
const net = require("node:net");
const sleep = (ms) => new Promise(resolve => setTimeout(resolve, ms));
const sha1 = data => createHash("sha1").update(data).digest();
const MiB = 1024 * 1024;
const host = process.env.TORR_TEST_HOST;
const expected = process.env.TORR_TEST_EXPECT;
const base = "http://" + host + ":8090";

async function until(predicate, description, ms=20000) {
    const end = Date.now() + ms;
    while (Date.now() < end) {
        const result = await predicate();
        if (result) return result;
        await sleep(50);
    }
    throw new Error("Timed out: " + description);
}
async function request(path, options={}) {
    const response = await fetch(base + path, {signal: AbortSignal.timeout(6000), ...options});
    assert.ok(response.ok, path + " HTTP " + response.status);
    return response;
}
async function post(path, body) {
    return await request(path, {method: "POST", headers: {"Content-Type": "application/json"}, body: JSON.stringify(body)});
}
function bencode(item) {
    if (typeof item === "number") return Buffer.from("i" + item + "e");
    if (typeof item === "string") item = Buffer.from(item);
    if (Buffer.isBuffer(item)) return Buffer.concat([Buffer.from(item.length + ":"), item]);
    if (Array.isArray(item)) return Buffer.concat([Buffer.from("l"), ...item.map(bencode), Buffer.from("e")]);
    return Buffer.concat([Buffer.from("d"), ...Object.keys(item).sort().flatMap(k => [bencode(k), bencode(item[k])]), Buffer.from("e")]);
}
function fillByte(piece) {
    return piece % 251 + 1;
}
function makeTorrent(name, lengths) {
    const pieces = lengths.reduce((a,b) => a+b,0);
    const scratch = Buffer.alloc(MiB);
    const hashes = [];
    for (let i=0;i<pieces;i++) hashes.push(sha1(scratch.fill(fillByte(i))));
    const info = {"piece length": MiB, pieces: Buffer.concat(hashes), name};
    if (lengths.length === 1) info.length = pieces * MiB;
    else info.files = lengths.map((n,i) => ({length: n * MiB, path: ["episode-" + (i+1) + ".mkv"]}));
    return {pieces, hash: sha1(bencode(info)), metainfo: bencode({info})};
}
function wire(id, data=Buffer.alloc(0)) {
    const msg = Buffer.alloc(5+data.length);
    msg.writeUInt32BE(1+data.length);
    msg[4] = id;
    data.copy(msg, 5);
    return msg;
}
function startSeed(hash, pieces, rate, varying) {
    const stats = {requests: [], pending: new Map(), frozenPiece: null, error: null, firstAt: null, sent: 0, idleMs: 0, cancels: 0};
    const socket = net.createConnection(19203, host);
    socket.setNoDelay(true);
    socket.on("error", err => {stats.error = err.message;});
    const options = Buffer.alloc(8);
    options[5] = 0x10;
    socket.on("connect", () => socket.write(Buffer.concat([
        Buffer.from("\x13BitTorrent protocol"), options, hash, Buffer.from("-QA0001-012345678901")
    ])));
    let buffer = Buffer.alloc(0);
    let handshake = false;
    socket.on("data", data => {
        buffer = Buffer.concat([buffer, data]);
        if (!handshake) {
            if (buffer.length < 68) return;
            assert.equal(buffer.subarray(28,48).toString("hex"), hash.toString("hex"));
            buffer = buffer.subarray(68);
            handshake = true;
            const bitfield = Buffer.alloc(Math.ceil(pieces/8),0);
            for (let i=0;i<pieces;i++) bitfield[Math.floor(i/8)] |= 1 << (7-i%8);
            socket.write(Buffer.concat([wire(20, Buffer.concat([Buffer.from([0]), bencode({m:{},reqq:1024})])), wire(5,bitfield), wire(1)]));
        }
        while (buffer.length >= 4 && buffer.length >= 4+buffer.readUInt32BE()) {
            const len = buffer.readUInt32BE();
            const msg = buffer.subarray(4,4+len);
            buffer = buffer.subarray(4+len);
            if (len !== 13 || (msg[0] !== 6 && msg[0] !== 8)) continue;
            const piece = msg.readUInt32BE(1);
            const begin = msg.readUInt32BE(5);
            const count = msg.readUInt32BE(9);
            const key = piece + ":" + begin;
            if (msg[0] === 8) { stats.pending.delete(key); stats.cancels++; }
            else {
                stats.pending.set(key, {piece, begin, count});
                stats.requests.push({piece, begin});
            }
        }
    });
    let tickAt = performance.now();
    let credit = 0;
    const timer = setInterval(() => {
        const now = performance.now();
        const elapsed = now-tickAt;
        tickAt = now;
        if (socket.destroyed) return;
        const effectiveRate = varying && (now % 1800) < 460 ? rate*0.32 : rate;
        credit = Math.min(credit + effectiveRate * MiB * elapsed/1000, rate*MiB*0.04);
        if (!stats.pending.size && stats.firstAt !== null && stats.sent < pieces * MiB) stats.idleMs += elapsed;
        for (const [key, {piece,begin,count}] of stats.pending) {
            if (count > credit || socket.writableLength > 4*MiB) break;
            const block = Buffer.alloc(8+count, fillByte(piece));
            block.writeUInt32BE(piece,0);
            block.writeUInt32BE(begin,4);
            socket.write(wire(7,block));
            stats.pending.delete(key);
            stats.firstAt ??= now;
            stats.sent += count;
            credit -= count;
        }
    },5);
    return {stats, close(){clearInterval(timer);socket.destroy();}};
}
async function getStatus(hash) {
    return await (await post("/torrents", {action:"get", hash})).json();
}

function round(value) { return Math.round(value * 10) / 10; }
async function consumeRange(url, offset, target, watchedMiB, playbackRate, controller) {
    const started = performance.now();
    const response = await request(url, {
        headers:{Range:"bytes=" + offset + "-"}, signal:controller.signal
    });
    assert.equal(response.status,206);
    assert.ok(response.headers.get("content-range").startsWith("bytes " + offset + "-"));
    const reader = response.body.getReader();
    let received = 0, first = null, startBuffer = null, due = null, stallMs = 0, stalls = 0;
    const queueStep = MiB / 2;
    let nextStep = 2 * MiB;
    try {
        while (received < watchedMiB * MiB) {
            const {done,value} = await reader.read();
            assert.ok(!done, "premature EOF");
            const now = performance.now();
            if (first === null) first = now - started;
            let at = 0;
            while (at < value.length) {
                const cursor = received + at;
                const end = Math.min(value.length, at + MiB - cursor % MiB);
                const byte = fillByte(target + Math.floor(cursor / MiB));
                assert.ok(value.subarray(at,end).every(b => b === byte), "invalid video bytes");
                at = end;
            }
            received += value.length;
            if (received >= nextStep) {
                if (startBuffer === null) {
                    startBuffer = now - started;
                    due = now;
                }
                const delay = now - due;
                if (delay > 150) {
                    stallMs += delay;
                    stalls++;
                    due = now;
                }
                due += 1000 * queueStep / MiB / playbackRate;
                nextStep += queueStep;
                if (due > performance.now()) await sleep(due - performance.now());
            }
        }
        return {firstMs:round(first), first2MiBMs:round(startBuffer), stalls, stallMs:round(stallMs)};
    } finally {
        controller.abort();
        await reader.cancel().catch(() => {});
    }
}

async function bench(name, lengths, rate, play, varying=false) {
    const torrent = makeTorrent(name,lengths);
    const hash = torrent.hash.toString("hex");
    const fd = new FormData();
    fd.set("file",new Blob([torrent.metainfo]), name + ".torrent");
    fd.set("save","1");
    assert.ok(JSON.stringify(await (await request("/torrent/upload",{method:"POST",body:fd})).json()).includes(hash));
    const seed = startSeed(torrent.hash,torrent.pieces,rate,varying);
    try {
        await until(() => seed.stats.firstAt !== null, "first peer payload");
        let laterEpisode = null, seek = null;
        if (play) {
            await until(() => seed.stats.sent >= 4 * MiB,"background before playback");
            const index = lengths.length > 1 ? 2 : 1;
            const epStart = lengths.length > 1 ? lengths[0] : 0;
            const initialOffset = lengths.length > 1 ? 0 : 160 * MiB;
            const filename = lengths.length > 1 ? "episode-2.mkv" : name;
            const url = "/stream/" + filename + "?link=" + hash + "&index=" + index + "&play";
            const player = new AbortController();
            laterEpisode = await consumeRange(url,initialOffset,epStart + initialOffset / MiB,32,12,player);
            if (lengths.length > 1) {
                const second = new AbortController();
                seek = await consumeRange(url,96 * MiB,epStart + 96,32,12,second);
            }
        }
        const all = torrent.pieces * MiB;
        await until(async () => (await getStatus(hash)).loaded_size === all,"all verified",60000);
        const verifiedMs = performance.now() - seed.stats.firstAt;
        await until(async () => (await getStatus(hash)).offline_state === "ready","ready on disk",15000);
        return {
            name, offeredMiBps:rate, verifiedMs:round(verifiedMs),
            averageMiBps:round(torrent.pieces * 1000 / verifiedMs),
            wireIdleMs:round(seed.stats.idleMs), cancels:seed.stats.cancels,
            laterEpisode, seek
        };
    } finally {
        seed.close();
        await post("/torrents",{action:"rem",hash});
    }
}

(async () => {
    const version = await until(async () => {
        try { return (await (await request("/echo")).text()).trim(); } catch {}
    },"server boot");
    const settings = await (await post("/settings",{action:"get"})).json();
    Object.assign(settings,{PeersListenPort:19203, OfflineSavePath:"/offline",
        OfflineMinFreeSpace:0, OfflineMaxSize:0, OfflineAutoDownload:true, OfflineRotation:false,
        DisableDHT:true, DisableUPNP:true, DisableUTP:true, DisablePEX:true, DisableTCP:false,
        EnableLPD:false, EnableBonjour:false, EnableDLNA:false, RetrackersMode:2, DownloadRateLimit:0});
    await post("/settings",{action:"set",sets:settings});
    for (let n=1;n<=Number(process.env.TORR_BENCH_TRIALS || 2);n++) {
        for (const [label,lengths,rate,play,varying] of [
            ["fast-no-player",[768],210,false,false],
            ["season-and-seek",[176,192,48],34,true,true],
            ["movie-constrained",[384],18,true,true],
        ]) {
            if (process.env.TORR_BENCH_CASE && process.env.TORR_BENCH_CASE !== label) continue;
            const result = await bench(label + "-" + n + ".mkv",lengths,rate,play,varying);
            console.log(JSON.stringify({version, ...result}));
        }
    }
})().catch(err => {console.error(err); process.exitCode = 1;});
