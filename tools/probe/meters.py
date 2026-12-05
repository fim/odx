# Read-only: connect to the IO-level service (:9002), read its frame layout, and record level pushes for N seconds.
# Usage: python3 -I meters.py <out.json> <seconds> <unit-ip>
import json, os, socket, sys, time
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from rec import ws_connect, send, Reader

out, secs = sys.argv[1], float(sys.argv[2])
host = sys.argv[3]
s, rest = ws_connect(host, 9002); s.settimeout(1); r = Reader(s, rest)
adv = {"system.listComponents": True, "system.extension.dual-batch": True, "IOLevel.updateFIRLevels": True}
nid = [0]; pending = {}; pushes = []; t0 = time.time(); frames_bytes = 0
def handle(m):
    global frames_bytes
    if m.get("method") == "system.listComponents":
        if "id" in m: send(s, json.dumps({"jsonrpc": "2.0", "id": m["id"], "result": adv}))
    elif m.get("method"):
        args = (m.get("params") or {}).get("args") or []
        if len(pushes) < 40: pushes.append({"t": round(time.time() - t0, 3), "method": m["method"], "args": args})
        else: pushes.append({"t": round(time.time() - t0, 3), "method": m["method"], "len": len(json.dumps(args))})
        if "id" in m: send(s, json.dumps({"jsonrpc": "2.0", "id": m["id"], "result": "ok"}))
    elif "id" in m: pending[m["id"]] = m
def pump(until):
    global frames_bytes
    while time.time() < until:
        try: op, data = r.frame()
        except (TimeoutError, socket.timeout): continue
        frames_bytes += len(data)
        if op != 1: continue
        msg = json.loads(data)
        for m in (msg if isinstance(msg, list) else [*msg.get("requests", []), *msg.get("responses", [])] if ("requests" in msg or "responses" in msg) else [msg]):
            handle(m)
def call(method, params):
    nid[0] += 1; i = nid[0]; pending.pop(i, None)
    send(s, json.dumps({"jsonrpc": "2.0", "method": method, "params": params, "id": i}))
    end = time.time() + 10
    while i not in pending and time.time() < end: pump(time.time() + 0.2)
    return pending.get(i)
info = {"handshake": call("system.listComponents", adv)}
for m in ("IOLevels.getFIFOHeaderCnt", "IOLevels.getFIFOOffset", "IOLevels.getInChCnt", "IOLevels.getOutChCnt"):
    info[m] = call(m, {"args": []})
frames_bytes = 0; t1 = time.time()
pump(t1 + secs)
dur = time.time() - t1
json.dump({"recordedAt": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()), "info": info, "seconds": dur,
           "bytesReceived": frames_bytes, "pushCount": len(pushes), "pushes": pushes}, open(out, "w"))
print(f"{len(pushes)} pushes in {dur:.1f}s = {len(pushes)/dur:.1f}/s, {frames_bytes/dur/1024:.1f} KiB/s")
for k, v in info.items():
    if k != "handshake": print(k, (v or {}).get("result", v))
