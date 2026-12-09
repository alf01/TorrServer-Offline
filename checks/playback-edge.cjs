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

async function pauseScenario(closed) {
    const name="Synthetic-pause-"+(closed?"disconnect":"open")+".mkv";
    const torrent=await upload(name,[704]);
    const seed=startSeed(torrent.hash,torrent.pieces,{rate:12});
    const control=new AbortController();
    try {
        if (expected!=="normal") await until(()=>seed.stats.totalSent>=2*MiB,"normal download before opening");
        const response=await startMovie(name,torrent.hash,480*MiB,control);
        assert.equal(response.status,206);
        const reader=response.body.getReader();
        await readBytes(reader,480,3*MiB);
        if (closed) {
            control.abort();
            await reader.cancel().catch(()=>{});
            const url="/stream/"+name+"?link="+torrent.hash.toString("hex")+"&index=1&play";
            const head=await request(url,{method:"HEAD",headers:{Range:"bytes="+(610*MiB)+"-"}});
            assert.equal(head.status,206);
            const probe=await request(url,{headers:{Range:"bytes="+(610*MiB)+"-"+(610*MiB+32767)}});
            assert.equal(probe.status,206);
            assert.equal((await probe.arrayBuffer()).byteLength,32768);
        }
        await sleep(6200);
        const aheadMiB=Array.from(seed.stats.sent.entries()).filter(([k,bytes])=>k>=480&&k<544&&bytes>=MiB).length;
        if (expected==="edge") assert.ok(aheadMiB>=42,"pause did not gather a useful buffer, got "+aheadMiB+" MiB");
        if (!closed) {
            const {done,value}=await reader.read();
            assert.ok(!done && value.length>0,"open pause never resumed");
            await reader.cancel().catch(()=>{});
        } else {
            const continueReading=new AbortController();
            try {
                const after=await startMovie(name,torrent.hash,520*MiB,continueReading);
                const resumed=after.body.getReader();
                await readBytes(resumed,520,2*MiB);
                await resumed.cancel().catch(()=>{});
            } finally { continueReading.abort(); }
        }
        console.log(JSON.stringify({scenario:closed?"pause and reconnect":"pause with open connection",aheadMiB}));
    } finally {
        control.abort();
        seed.close();
        await post("/torrents",{action:"rem",hash:torrent.hash.toString("hex")});
    }
}
async function unavailableScenario(withheld) {
    const name=withheld?"Synthetic-stuck-piece.mkv":"Synthetic-missing-peer.mkv";
    const torrent=await upload(name,[320]);
    const seed=startSeed(torrent.hash,torrent.pieces,{rate:5, maxPiece:withheld?320:128, blockPiece:withheld?160:null});
    const control=new AbortController();
    let future;
    try {
        await until(()=>seed.stats.totalSent>=2*MiB,"background before seek");
        future=startMovie(name,torrent.hash,160*MiB,control).catch(error=>error);
        if (withheld) await until(()=>seed.stats.requests.some(r=>r.piece===160&&r.begin===0),"stalled block requested");
        await sleep(9000);
        const before=seed.stats.totalSent;
        await sleep(1900);
        const backgroundMiB=(seed.stats.totalSent-before)/MiB;
        if(expected==="edge") assert.ok(backgroundMiB>=2,"unavailable playback piece starved useful background");
        console.log(JSON.stringify({scenario:withheld?"peer stalls on urgent block":"peer lacks playback position",backgroundMiB}));
        if (withheld) {
            const second = new AbortController();
            try {
                const alternate=await startMovie(name,torrent.hash,240*MiB,second);
                const reader=alternate.body.getReader();
                await readBytes(reader,240,2*MiB);
                await reader.cancel().catch(()=>{});
                console.log("Second playback read succeeded with the original read still stalled");
            } finally { second.abort(); }
            seed.stats.frozenPiece=null;
        } else {
            seed.close();
        }
        const complete=withheld?seed:startSeed(torrent.hash,torrent.pieces,{rate:10, peerID:42});
        try {
            const response=await Promise.race([future,sleep(10000).then(()=>{throw Error("playback did not recover");})]);
            assert.ok(response.ok,response.message);
            const reader=response.body.getReader();
            await readBytes(reader,160,2*MiB);
            await reader.cancel().catch(()=>{});
        } finally {if(complete!==seed) complete.close();}
    } finally {
        control.abort();
        if (future) await future.catch(()=>{});
        seed.close();
        await post("/torrents",{action:"rem",hash:torrent.hash.toString("hex")});
    }
}
async function completesDuringPause() {
    const name="Synthetic-complete-during-pause.mkv";
    const torrent=await upload(name,[96]);
    const seed=startSeed(torrent.hash,torrent.pieces,{rate:24});
    const control=new AbortController();
    try {
        await until(()=>seed.stats.totalSent>=2*MiB,"background before playback");
        const response=await startMovie(name,torrent.hash,32*MiB,control);
        assert.equal(response.status,206);
        const reader=response.body.getReader();
        const hash=torrent.hash.toString("hex");
        await until(async ()=>(await getStatus(hash)).loaded_size===96*MiB,
            "torrent is fully verified while the player is paused",10000);
        const count=await readBytes(reader,32,64*MiB);
        assert.equal(count,64*MiB);
        const final=await reader.read();
        assert.ok(final.done,"response sent extra bytes");
        await until(async ()=>(await getStatus(hash)).offline_state==="ready","ready after playback ended");
        console.log("Finished downloading while paused, then resumed and read to the exact end");
    } finally {
        control.abort();
        seed.close();
        await post("/torrents",{action:"rem",hash:torrent.hash.toString("hex")});
    }
}
(async () => {
    const version = await until(async () => {
        try {return await (await request("/echo")).text();} catch {}
    },"server boot");
    console.log("Test server " + version.trim());
    const settings = await (await post("/settings",{action:"get"})).json();
    Object.assign(settings,{PeersListenPort:19203, OfflineSavePath:"/offline",
        OfflineMinFreeSpace:0, OfflineMaxSize:0, OfflineAutoDownload:expected!=="normal", OfflineRotation:false,
        DisableDHT:true, DisableUPNP:true, DisableUTP:true, DisablePEX:true, DisableTCP:false,
        EnableLPD:false, EnableBonjour:false, EnableDLNA:false, RetrackersMode:2, DownloadRateLimit:0});
    await post("/settings",{action:"set",sets:settings});
    if (expected==="complete-during-pause") {
        await completesDuringPause();
        return;
    }
    await pauseScenario(false);
    await pauseScenario(true);
    if (expected!=="normal" && !expected.endsWith("-pause-only")) {
        await unavailableScenario(false);
        await unavailableScenario(true);
    }
})().catch(err => {console.error(err); process.exitCode = 1;});
