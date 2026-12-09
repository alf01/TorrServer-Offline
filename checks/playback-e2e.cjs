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
function startSeed(hash, pieces, {firstPiece=0, blockRate=4}={}) {
    const stats = {requests: [], pending: new Map(), frozenPiece: null, error: null};
    const socket = net.createConnection(19203, host);
    socket.setNoDelay(true);
    socket.on("error", err => {stats.error = err.message;});
    const options = Buffer.alloc(8);
    options[5] = 0x10;
    socket.on("connect", () => socket.write(Buffer.concat([
        Buffer.from("\x13BitTorrent protocol"), options, hash, Buffer.from("-QA0001-" + String(firstPiece).padStart(12,"0"))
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
            for (let i=firstPiece;i<pieces;i++) bitfield[Math.floor(i/8)] |= 1 << (7-i%8);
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
            if (msg[0] === 8) stats.pending.delete(key);
            else {
                stats.pending.set(key, {piece, begin, count});
                stats.requests.push({piece, begin});
            }
        }
    });
    let rate = blockRate;
    const timer = setInterval(() => {
        if (socket.destroyed) return;
        let written = 0;
        for (const [key, {piece,begin,count}] of stats.pending) {
            if (piece === stats.frozenPiece && begin === 0) continue;
            if (written === rate || socket.writableLength > 4*MiB) break;
            const block = Buffer.alloc(8+count, fillByte(piece));
            block.writeUInt32BE(piece,0);
            block.writeUInt32BE(begin,4);
            socket.write(wire(7,block));
            stats.pending.delete(key);
            written++;
        }
    },10);
    return {stats, fullSpeed() {rate = 128;}, close(){clearInterval(timer);socket.destroy();}};
}
async function getStatus(hash) {
    return await (await post("/torrents", {action:"get", hash})).json();
}
function verifyBlock(data, first, length) {
    assert.equal(data.length, length);
    for (let offset=0;offset<data.length;offset += MiB) {
        const span = data.subarray(offset, Math.min(offset+MiB,data.length));
        assert.ok(span.every(byte => byte === fillByte(first+offset/MiB)), "incorrect media bytes");
    }
}
async function scenario(name, lengths, index, rangeStart, target, abort) {
    const spec = makeTorrent(name,lengths);
    const hash = spec.hash.toString("hex");
    const file = lengths.length > 1 ? "episode-" + index + ".mkv" : name;
    const fd = new FormData();
    fd.set("file", new Blob([spec.metainfo]), name + ".torrent");
    fd.set("save", "1");
    const uploaded = await (await request("/torrent/upload",{method:"POST",body:fd})).json();
    assert.ok(JSON.stringify(uploaded).includes(hash), "torrent upload failed");
    const seed = startSeed(spec.hash,spec.pieces);
    const player = new AbortController();
    try {
        await until(() => seed.stats.requests.length > 16, "background starts " + name);
        const url = "/stream/" + file + "?link=" + hash + "&index=" + index + "&play";
        const len = (expected === "priority" && !abort ? 22 : 2)*MiB;
        const headers = {Range:"bytes=" + rangeStart + "-" + (rangeStart+len-1)};
        const head = await request(url, {method:"HEAD", headers});
        assert.equal(head.status,206);
        seed.stats.frozenPiece = target;
        let playError;
        let responseReceived = false;
        const play = request(url,{headers,signal:player.signal})
            .then(resp => {responseReceived = true; return resp;})
            .catch(error => {playError = error;});
        await until(() => seed.stats.requests.some(r => r.piece === target && r.begin === 0), "playback at requested position " + name);
        seed.fullSpeed();
        await sleep(350);
        const liveRequests = seed.stats.requests.length;
        await sleep(1500);
        const count = seed.stats.requests.slice(liveRequests).filter(r => r.piece < 128).length;
        if (expected === "priority") assert.equal(count,0,"background competed during buffering");
        console.log(name + " target=" + target + " background while buffering=" + count);
        if (abort) {
            const before = seed.stats.requests.length;
            player.abort();
            await play;
            assert.ok(playError, "cancellation didn't end GET");
            await until(() => seed.stats.requests.slice(before).some(r => r.piece < 128), "background resumed on disconnect");
            const resumedAt = 240;
            const resumedHeaders = {Range:"bytes=" + (resumedAt*MiB) + "-" + ((resumedAt+2)*MiB-1)};
            const newPosition = await request(url,{headers:resumedHeaders});
            assert.equal(newPosition.status,206);
            verifyBlock(Buffer.from(await newPosition.arrayBuffer()),resumedAt,2*MiB);
            console.log(name + " abandoned stalled read, resumed background, and played a second seek");
        } else {
            seed.stats.frozenPiece = null;
            const before = seed.stats.requests.length;
            const result = await play;
            if (playError) throw playError;
            assert.ok(responseReceived);
            assert.equal(result.status,206);
            if (expected === "priority") {
                await until(() => seed.stats.requests.slice(before).some(r => r.piece < 128), "background resumed while HTTP stream remained open");
                console.log(name + " background resumed with playback connection open");
            }
            verifyBlock(Buffer.from(await result.arrayBuffer()),target,len);
        }
        seed.stats.frozenPiece = null;
        const done = await until(async () => {
            const status = await getStatus(hash);
            return status.offline_state === "ready" && status;
        },"finished offline download " + name,30000);
        const size = lengths.reduce((a,b) => a+b,0)*MiB;
        assert.equal(done.loaded_size,size);
        console.log(name + " completed and saved " + size + " bytes");
        const fromDisk = await request(url,{headers});
        assert.equal(fromDisk.status,206);
        verifyBlock(Buffer.from(await fromDisk.arrayBuffer()),target,len);
    } finally {
        player.abort();
        seed.close();
    }
}

async function scarcePeerScenario() {
    const name = "Synthetic-scarce.mkv";
    const spec = makeTorrent(name,[288]);
    const hash = spec.hash.toString("hex");
    const fd = new FormData();
    fd.set("file",new Blob([spec.metainfo]),name+".torrent");
    fd.set("save","1");
    assert.ok(JSON.stringify(await (await request("/torrent/upload",{method:"POST",body:fd})).json()).includes(hash));
    // The lone peer lacks the first 192 pieces. Keep it below saturation:
    // shrinking the widened window immediately after the first piece would
    // prevent the remaining available pieces from arriving.
    const sparse = startSeed(spec.hash,spec.pieces,{firstPiece:192,blockRate:16});
    try {
        await until(() => sparse.stats.requests.length, "priority window widens to scarce peer", 35000);
        assert.ok(sparse.stats.requests.every(r => r.piece >= 192));
        await until(async () => (await getStatus(hash)).loaded_size >= 16*MiB, "widened window keeps downloading", 3000);
    } finally {
        sparse.close();
    }
    const full = startSeed(spec.hash,spec.pieces);
    full.fullSpeed();
    try {
        await until(async () => (await getStatus(hash)).offline_state === "ready","completed with a full peer",30000);
        assert.equal((await getStatus(hash)).loaded_size,288*MiB);
        console.log("Synthetic-scarce: widened window progressed and full torrent completed");
    } finally {
        full.close();
    }
}

(async () => {
    const version = await until(async () => {
        try {return await (await request("/echo")).text();} catch {}
    },"server boot");
    console.log("Test server " + version.trim());
    const settings = await (await post("/settings",{action:"get"})).json();
    Object.assign(settings,{PeersListenPort:19203, OfflineSavePath:"/offline",
        OfflineMinFreeSpace:0, OfflineMaxSize:0, OfflineAutoDownload:true, OfflineRotation:false,
        DisableDHT:true, DisableUPNP:true, DisableUTP:true, DisablePEX:true, DisableTCP:false,
        EnableLPD:false, EnableBonjour:false, EnableDLNA:false, RetrackersMode:2});
    await post("/settings",{action:"set",sets:settings});
    await scenario("Synthetic-season", [152,64,16], 2, 0, 152, false);
    await scenario("Synthetic-movie.mkv", [320], 1, 160*MiB, 160, false);
    if (expected === "priority") {
        await scenario("Synthetic-cancel.mkv", [320], 1, 160*MiB, 160, true);
        await scarcePeerScenario();
    }
})().catch(err => {console.error(err); process.exitCode = 1;});
