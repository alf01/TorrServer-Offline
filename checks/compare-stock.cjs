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
    const t0 = performance.now();
    const response = await fetch(base + path, {signal: AbortSignal.timeout(Number(process.env.REQ_TIMEOUT||6000)), ...options}).catch(e => {console.error("request failed after", Math.round(performance.now()-t0), "ms:", path.slice(0,60), e.name); throw e;});
    const took = performance.now() - t0;
    if (took > 1000 && !path.startsWith("/stream")) console.error("slow request", Math.round(took), "ms:", path.slice(0,60), options.body && typeof options.body === "string" ? options.body.slice(0,40) : "");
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
function startSeed(hash, pieces, {rate, maxPiece=pieces, blockPiece=null, peerID=0}) {
    const stats = {requests: [], pending: new Map(), frozenPiece: null, error: null, firstAt: null, frozenPiece: blockPiece, sent: new Map(), blocks: new Set(), totalSent: 0, idleMs: 0, cancels: 0};
    const socket = net.createConnection(19203, host);
    socket.setNoDelay(true);
    socket.on("error", err => {stats.error = err.message;});
    const options = Buffer.alloc(8);
    options[5] = 0x10;
    socket.on("connect", () => socket.write(Buffer.concat([
        Buffer.from("\x13BitTorrent protocol"), options, hash, Buffer.from("-QA0001-" + String(peerID).padStart(12,"0"))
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
            for (let i=0;i<maxPiece;i++) bitfield[Math.floor(i/8)] |= 1 << (7-i%8);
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
        const effectiveRate = rate;
        credit = Math.min(credit + effectiveRate * MiB * elapsed/1000, rate*MiB*0.04);
        if (!stats.pending.size && stats.firstAt !== null && stats.totalSent < pieces * MiB) stats.idleMs += elapsed;
        for (const [key, {piece,begin,count}] of stats.pending) {
            if (piece === stats.frozenPiece && begin === 0) continue;
            if (count > credit || socket.writableLength > 4*MiB) break;
            const block = Buffer.alloc(8+count, fillByte(piece));
            block.writeUInt32BE(piece,0);
            block.writeUInt32BE(begin,4);
            socket.write(wire(7,block));
            stats.pending.delete(key);
            stats.firstAt ??= now;
            if (!stats.blocks.has(key)) {
                stats.blocks.add(key);
                stats.sent.set(piece,(stats.sent.get(piece) ?? 0)+count);
            }
            stats.totalSent+=count;
            credit -= count;
        }
    },5);
    return {stats, close(){clearInterval(timer);socket.destroy();}};
}
async function getStatus(hash) {
    return await (await post("/torrents", {action:"get", hash})).json();
}


async function upload(name,lengths) {
    const torrent = makeTorrent(name,lengths);
    const fd = new FormData();
    fd.set("file",new Blob([torrent.metainfo]), name+".torrent");
    fd.set("save","1");
    assert.ok(JSON.stringify(await (await request("/torrent/upload",{method:"POST",body:fd})).json()).includes(torrent.hash.toString("hex")));
    return torrent;
}

async function startMovie(filename, hash, offset, controller) {
    return await request("/stream/"+filename+"?link="+hash.toString("hex")+"&index=1&play", {
        headers:{Range:"bytes="+offset+"-"},
        signal:controller.signal
    });
}
async function readBytes(reader, startPiece, wanted) {
    let count=0;
    while (count<wanted) {
        const {done,value}=await reader.read();
        assert.ok(!done,"media ended too early");
        let at=0;
        while (at<value.length) {
            const cursor=count+at;
            const size=Math.min(value.length-at,MiB-cursor%MiB);
            assert.ok(value.subarray(at,at+size).every(b=>b===fillByte(startPiece+Math.floor(cursor/MiB))),"wrong media bytes");
            at+=size;
        }
        count+=value.length;
    }
    return count;
}

const BITRATE = MiB;          // 1 MiB/s, about a 1080p WEB-DL episode
const START_BUFFER = 2 * MiB; // a player starts after ~2 s of media
const MAX_AHEAD = 30 * MiB;   // and keeps at most ~30 s ahead
const offlineOn = process.env.OFFLINE === "1";

async function open(name, hash, index, offset, controller) {
    return await request("/stream/"+encodeURIComponent(name)+"?link="+hash.toString("hex")+"&index="+index+"&play", {
        headers:{Range:"bytes="+offset+"-"}, signal:controller.signal});
}
// A paced player: reads ahead up to MAX_AHEAD, plays BITRATE once START_BUFFER arrived.
async function watch(name, hash, index, offset, startPiece, seconds, hooks={}) {
    const controller = new AbortController();
    const t0 = performance.now();
    let startMs = null, received = 0, played = 0, stalls = 0, stallMs = 0, stalling = false, pending = null, done = false;
    const target = seconds * BITRATE;
    let last = t0;
    const deadline = t0 + seconds*1000 + 120000;
    let response;
    try {
        response = await Promise.race([open(name, hash, index, offset, controller), sleep(60000).then(()=>null)]);
        if (!response) return {startMs:null, timeout:true};
        const reader = response.body.getReader();
        while (played < target && performance.now() < deadline) {
            const now = performance.now();
            const dt = now - last; last = now;
            if (startMs !== null) {
                const adv = BITRATE * dt / 1000;
                if (received - played >= adv) { played += adv; stalling = false; }
                else { played = received; stallMs += dt; if (!stalling && played < target) { stalls++; stalling = true; } }
                if (hooks.at && played >= hooks.at) { const h = hooks.fn; hooks.at = null; h(); }
            } else if (received >= START_BUFFER) startMs = Math.round(now - t0);
            if (!done && received - played < MAX_AHEAD) {
                pending ??= reader.read();
                const r = await Promise.race([pending, sleep(40).then(()=>null)]);
                if (r) {
                    pending = null;
                    if (r.done) { done = true; continue; }
                    const v = r.value;
                    let at = 0;
                    while (at < v.length) {
                        const cursor = received + at;
                        const size = Math.min(v.length-at, MiB-cursor%MiB);
                        if (!v.subarray(at,at+size).every(b=>b===fillByte(startPiece+Math.floor(cursor/MiB)))) throw new Error("wrong media bytes at "+(offset+cursor));
                        at += size;
                    }
                    received += v.length;
                }
            } else await sleep(40);
        }
        return {startMs, stalls, stallS: +(stallMs/1000).toFixed(1), watchedS: +(played/BITRATE).toFixed(0)};
    } finally { controller.abort(); }
}
async function scenario(label, lengths, {rate, index=1, offsetMiB=0, seconds=45, dropAfterS=null, dropForS=12, seekAfterS=null, seekToMiB=null}) {
    const name = "Cmp-"+label.replace(/[^A-Za-z0-9]+/g,"-");
    const torrent = await upload(name, lengths);
    const fileStart = lengths.slice(0,index-1).reduce((a,b)=>a+b,0);
    const fileName = lengths.length===1 ? name : "episode-"+index+".mkv";
    let seed = startSeed(torrent.hash, torrent.pieces, {rate});
    const extra = [];
    try {
        await until(()=>seed.stats.totalSent > 0 || true, "seed");
        await sleep(2000); // the torrent was just added (an offline download starts right away)
        let hooks = {};
        if (dropAfterS) hooks = {at: dropAfterS*BITRATE, fn: () => {
            seed.close();
            setTimeout(() => { seed = startSeed(torrent.hash, torrent.pieces, {rate, peerID:7}); extra.push(seed); }, dropForS*1000);
        }};
        const res = await watch(fileName, torrent.hash, index, offsetMiB*MiB, fileStart+offsetMiB, seekAfterS ?? seconds, hooks);
        if (seekAfterS) {
            const second = await watch(fileName, torrent.hash, index, seekToMiB*MiB, fileStart+seekToMiB, seconds-seekAfterS);
            res.seek = second;
        }
        console.log(JSON.stringify({server:process.env.SERVER_LABEL, scenario:label, ...res}));
    } finally {
        seed.close(); extra.forEach(s=>s.close());
        await post("/torrents",{action:"rem",hash:torrent.hash.toString("hex")}).catch(()=>{});
        await sleep(1000);
    }
}

// watch a part, leave, let the seeds go, come back later: what does the user get?
async function rewatch(label, lengths, {rate, gapS=45}) {
    const name = "Cmp-"+label;
    const torrent = await upload(name, lengths);
    let seed = startSeed(torrent.hash, torrent.pieces, {rate});
    try {
        await sleep(2000);
        const first = await watch(name, torrent.hash, 1, 0, 0, 30);
        seed.close();
        await sleep(gapS*1000); // longer than the disconnect timeout: a streaming server drops the torrent
        const again = await watch(name, torrent.hash, 1, 0, 0, 20);
        console.log(JSON.stringify({server:process.env.SERVER_LABEL, scenario:label, first, againWithoutSeeds:again}));
    } finally {
        seed.close();
        await post("/torrents",{action:"rem",hash:torrent.hash.toString("hex")}).catch(()=>{});
    }
}
async function seekBack(label, lengths, {rate}) {
    const name = "Cmp-"+label;
    const torrent = await upload(name, lengths);
    const seed = startSeed(torrent.hash, torrent.pieces, {rate});
    try {
        await sleep(2000);
        const mid = await watch(name, torrent.hash, 1, 300*MiB, 300, 25);
        const back = await watch(name, torrent.hash, 1, 0, 0, 20);
        console.log(JSON.stringify({server:process.env.SERVER_LABEL, scenario:label, middle:mid, backToStart:back}));
    } finally {
        seed.close();
        await post("/torrents",{action:"rem",hash:torrent.hash.toString("hex")}).catch(()=>{});
    }
}
(async () => {
    const version = await until(async () => {try {return await (await request("/echo")).text();} catch {}},"server boot", 60000);
    console.error("Test server " + version.trim());
    const settings = await (await post("/settings",{action:"get"})).json();
    Object.assign(settings,{PeersListenPort:19203, OfflineSavePath:"/offline", OfflineMinFreeSpace:0, OfflineMaxSize:0,
        OfflineAutoDownload:offlineOn, OfflineRotation:false, DisableDHT:true, DisableUPNP:true, DisableUTP:true, DisablePEX:true,
        DisableTCP:false, EnableLPD:false, EnableBonjour:false, EnableDLNA:false, RetrackersMode:2, DownloadRateLimit:0});
    await post("/settings",{action:"set",sets:settings});
    const only = (process.env.ONLY||"").split(",").filter(Boolean);
    const run = async (label, lengths, opts) => { if (!only.length || only.includes(label)) await scenario(label, lengths, opts); };
    const season = [200,200,200];
    await run("movie-start", [400], {rate:8});
    await run("season-ep3-middle", season, {rate:8, index:3, offsetMiB:100});
    await run("few-seeds-start", season, {rate:1.4, index:2});
    await run("few-seeds-ep3-middle", season, {rate:1.4, index:3, offsetMiB:100});
    await run("seed-drops-12s", season, {rate:6, index:1, dropAfterS:15});
    await run("seek-forward", [400], {rate:8, seekAfterS:15, seekToMiB:300});
    await run("few-seeds-1.1x-90s", season, {rate:1.1, index:2, seconds:90});
    await run("few-seeds-1.1x-ep3-middle", season, {rate:1.1, index:3, offsetMiB:100, seconds:90});
    await run("seed-gone-40s", season, {rate:6, index:1, dropAfterS:15, dropForS:40, seconds:80});
    if (!only.length || only.includes("seek-back")) await seekBack("seek-back", [400], {rate:4});
    if (!only.length || only.includes("rewatch-no-seeds")) await rewatch("rewatch-no-seeds", [400], {rate:6});
})().catch(err => {console.error(err); process.exitCode = 1;});
