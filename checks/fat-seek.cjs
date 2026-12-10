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

async function play(name, hash, index, offset, controller) {
    return await request("/stream/"+name+"?link="+hash.toString("hex")+"&index="+index+"&play", {
        headers:{Range:"bytes="+offset+"-"}, signal:controller.signal});
}
// reads `wanted` bytes, checks them, returns the time to the first byte and the longest gap.
// A stream is read in parts: what a network read brings beyond `wanted` is kept on the reader
// for the next part (dropping it shifted the next part and made the check fail at random).
async function timedRead(reader, startPiece, wanted, t0) {
    let count=0, first=null, last=performance.now(), maxGap=0;
    while (count<wanted) {
        let value;
        if (reader.left) {
            value=reader.left;
            reader.left=null;
        } else {
            const r=await reader.read();
            assert.ok(!r.done,"media ended too early");
            value=r.value;
        }
        if (value.length>wanted-count) {
            reader.left=value.subarray(wanted-count);
            value=value.subarray(0,wanted-count);
        }
        const now=performance.now();
        if (first===null) first=now-t0; else maxGap=Math.max(maxGap, now-last);
        last=now;
        let at=0;
        while (at<value.length) {
            const cursor=count+at;
            const size=Math.min(value.length-at,MiB-cursor%MiB);
            assert.ok(value.subarray(at,at+size).every(b=>b===fillByte(startPiece+Math.floor(cursor/MiB))),"wrong media bytes");
            at+=size;
        }
        count+=value.length;
    }
    return {firstMs:Math.round(first), maxGapMs:Math.round(maxGap), totalMs:Math.round(performance.now()-t0)};
}
(async () => {
    const version = await until(async () => {try {return await (await request("/echo")).text();} catch {}},"server boot");
    console.log("Test server " + version.trim());
    const settings = await (await post("/settings",{action:"get"})).json();
    Object.assign(settings,{PeersListenPort:19203, OfflineSavePath:"/offline", OfflineMinFreeSpace:0, OfflineMaxSize:0,
        OfflineAutoDownload:true, OfflineRotation:false, DisableDHT:true, DisableUPNP:true, DisableUTP:true, DisablePEX:true,
        DisableTCP:false, EnableLPD:false, EnableBonjour:false, EnableDLNA:false, RetrackersMode:2, DownloadRateLimit:0});
    await post("/settings",{action:"set",sets:settings});
    // a "season": three 240 MiB episodes; playback starts in the middle of episode 3
    const name="Synthetic-season-fat";
    const torrent=await upload(name,[240,240,240]);
    const hex=torrent.hash.toString("hex");
    const seed=startSeed(torrent.hash,torrent.pieces,{rate:Number(process.env.SEED_RATE||10)});
    const control=new AbortController();
    try {
        await until(()=>seed.stats.totalSent>=2*MiB,"background before playback");
        const startPiece=480+120; // episode 3 starts at piece 480, its middle at 600
        const t0=performance.now();
        const response=await play("episode-3.mkv",torrent.hash,3,120*MiB,control);
        assert.equal(response.status,206);
        const reader=response.body.getReader();
        const head=await timedRead(reader,startPiece,8*MiB,t0);
        const t1=performance.now();
        const cont=await timedRead(reader,startPiece+8,40*MiB,t1);
        console.log(JSON.stringify({seek:"middle of episode 3", firstBytesMs:head.firstMs, first8MiBMs:head.totalMs,
            next40MiBMs:cont.totalMs, longestStallMs:Math.max(head.maxGapMs,cont.maxGapMs)}));
        control.abort();
        await reader.cancel().catch(()=>{});
        const tDone=performance.now();
        const st=await until(async()=>{const s=await getStatus(hex); return s.offline_state==="ready" && !(s.offline_segmented>0) && s;},
            "download finished and moved into files", Number(process.env.FINISH_MS||600000));
        console.log(JSON.stringify({finishedAndMergedAfterS:Math.round((performance.now()-tDone)/1000), loaded:st.loaded_size}));
        // the ready copy is served from disk: every byte of episode 3 must be right
        const all=new AbortController();
        const r=await play("episode-3.mkv",torrent.hash,3,0,all);
        const full=await timedRead(r.body.getReader(),480,240*MiB,performance.now());
        console.log(JSON.stringify({readyEpisode3ReadMs:full.totalMs}));
        all.abort();
    } finally {
        control.abort();
        seed.close();
    }
})().catch(err => {console.error(err); process.exitCode = 1;});
