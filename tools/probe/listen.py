# Read-only listener: advertises candidate push names and records every server->client call for N seconds.
# Usage: python3 -I listen.py <out.json> <seconds> <unit-ip>
import json, os, socket, sys, time
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from rec import ws_connect, send, Reader

NAMES = ["MixerBase.clientSync", "FilterManager.refreshProfile", "FilterManager.updateFilterList", "ParaEQJRPC.refreshFilters",
         "ParaEQJRPC.updatePinkNoise", "MainWindow.clientSync", "InputALSAMixer.clientSync"]
out, secs = sys.argv[1], float(sys.argv[2])
host = sys.argv[3]
s, rest = ws_connect(host, 9001); s.settimeout(1); r = Reader(s, rest)
adv = {"system.listComponents": True, "system.extension.dual-batch": True, **{n: True for n in NAMES}}
send(s, json.dumps({"jsonrpc": "2.0", "method": "system.listComponents", "params": adv, "id": 1}))
log, t0, ended = [], time.time(), None
def save():
    json.dump({"recordedAt": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()), "advertised": NAMES, "ended": ended,
               "pushes": log}, open(out, "w"), indent=1)
while time.time() - t0 < secs:
    try:
        op, data = r.frame()
    except (TimeoutError, socket.timeout):  # distinct classes on recent Pythons
        continue
    except OSError as e:  # the connection dropped: stop and say so rather than spin
        ended = f"connection lost after {time.time() - t0:.1f} s: {e}"
        break
    if op != 1:
        continue
    msg = json.loads(data)
    items = msg if isinstance(msg, list) else ([*msg.get("requests", []), *msg.get("responses", [])] if ("requests" in msg or "responses" in msg) else [msg])
    for m in items:
        if m.get("method") == "system.listComponents":
            if "id" in m: send(s, json.dumps({"jsonrpc": "2.0", "id": m["id"], "result": adv}))
        elif "method" in m:
            params = m.get("params")
            args = params.get("args") if isinstance(params, dict) else params
            log.append({"t": round(time.time() - t0, 3), "method": m["method"], "args": args})
            save()  # keep what was recorded even if the run is interrupted
            if "id" in m: send(s, json.dumps({"jsonrpc": "2.0", "id": m["id"], "result": "ok"}))
save()
print(len(log), "pushes", f"({ended})" if ended else "")
