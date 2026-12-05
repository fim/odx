# Read-only fixture recorder (stdlib only): jrpc-oo handshake, then whitelisted calls given as "Method|[json args]".
import socket, base64, os, json, struct, sys, time
def ws_connect(host, port):
    s = socket.create_connection((host, port), timeout=15)
    key = base64.b64encode(os.urandom(16)).decode()
    s.sendall(f"GET / HTTP/1.1\r\nHost: {host}:{port}\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: {key}\r\nSec-WebSocket-Version: 13\r\n\r\n".encode())
    buf = b""
    while b"\r\n\r\n" not in buf: buf += s.recv(4096)
    head, rest = buf.split(b"\r\n\r\n", 1); assert b" 101 " in head.split(b"\r\n")[0], head
    return s, rest
def send(s, text):
    p = text.encode(); m = os.urandom(4); n = len(p)
    hdr = bytes([0x81]) + (bytes([0x80 | n]) if n < 126 else bytes([0x80 | 126]) + struct.pack(">H", n) if n < 65536 else bytes([0x80 | 127]) + struct.pack(">Q", n))
    s.sendall(hdr + m + bytes(b ^ m[i % 4] for i, b in enumerate(p)))
class Reader:
    def __init__(s, sock, rest): s.sock, s.buf = sock, rest
    def need(s, n):
        while len(s.buf) < n: s.buf += s.sock.recv(65536)
        out, s.buf = s.buf[:n], s.buf[n:]; return out
    def frame(s):
        b0, b1 = s.need(2); n = b1 & 0x7f
        if n == 126: n = struct.unpack(">H", s.need(2))[0]
        elif n == 127: n = struct.unpack(">Q", s.need(8))[0]
        return b0 & 0x0f, s.need(n)
def main():
    url, out, *specs = sys.argv[1:]
    host, port = url.split("//")[1].rstrip("/").split(":")
    s, rest = ws_connect(host, int(port)); r = Reader(s, rest)
    fx = {"url": url, "recordedAt": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()), "calls": [], "unsolicited": []}
    nid = [0]
    def call(method, params):
        nid[0] += 1; i = nid[0]; send(s, json.dumps({"jsonrpc": "2.0", "method": method, "params": params, "id": i}))
        while True:
            op, data = r.frame()
            if op != 1: fx["unsolicited"].append({"op": op, "len": len(data)}); continue
            msg = json.loads(data)
            for m in (msg if isinstance(msg, list) else [msg]):
                if "method" in m:
                    if m["method"] == "system.listComponents" and "id" in m:
                        send(s, json.dumps({"jsonrpc": "2.0", "id": m["id"], "result": {"system.listComponents": True}}))
                    else:
                        fx["unsolicited"].append(m)
                        if "id" in m: send(s, json.dumps({"jsonrpc": "2.0", "id": m["id"], "error": {"code": -32601, "message": "not exposed"}}))
                elif m.get("id") == i: return m
    fx["handshake"] = call("system.listComponents", {"system.listComponents": True})
    for spec in specs:
        method, _, a = spec.partition("|"); args = json.loads(a) if a else []
        t0 = time.time(); resp = call(method, {"args": args})
        fx["calls"].append({"method": method, "args": args, "ms": round((time.time() - t0) * 1000), "response": resp}); time.sleep(0.3)
    json.dump(fx, open(out, "w"), indent=1); s.close()
    for c in fx["calls"]: print(c["method"], c["args"], c["ms"], "ms ->", json.dumps(c["response"].get("result", c["response"]))[:400])
if __name__ == "__main__":
    main()
