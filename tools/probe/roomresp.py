# In-room response (1/6-octave, 18-600 Hz) of the left/right system chirps in a calibration capture made with the
# in-page recorder. Usage: /usr/bin/python3 -I tools/probe/roomresp.py <capture>.jsonl
import json, math, sys
recs = [json.loads(l) for l in open(sys.argv[1])]
res = []
for o in recs:
    if o.get("kind") == "ws-in" and o.get("text") and '"mics"' in o["text"][:200]:
        res.append(json.loads(o["text"])["result"])
room = [r for r in res if r["h"][0] and any(r["h"][0])]
L, R = room[0]["h"][0], room[-1]["h"][1]
fs = 48000
def resp(h, f0=18, f1=600, ppo=24):
    pk = max(range(len(h)), key=lambda i: abs(h[i]))
    seg = h[max(0, pk - 48):]
    n = len(seg)
    out = []
    f = f0
    while f <= f1:
        re = im = 0.0
        w = 2 * math.pi * f / fs
        for i in range(0, n, 4):  # decimated sum is fine below 600 Hz (fs/4 = 12 kHz)
            re += seg[i] * math.cos(w * i); im -= seg[i] * math.sin(w * i)
        out.append((f, 10 * math.log10(re * re + im * im + 1e-30)))
        f *= 2 ** (1 / ppo)
    return out
def smooth(r, frac=6):
    out = []
    for f, _ in r:
        lo, hi = f / 2 ** (1 / (2 * frac)), f * 2 ** (1 / (2 * frac))
        vals = [10 ** (d / 10) for g, d in r if lo <= g <= hi]
        out.append((f, 10 * math.log10(sum(vals) / len(vals))))
    return out
rl, rr = smooth(resp(L)), smooth(resp(R))
ref = lambda r: sum(d for f, d in r if 300 <= f <= 600) / len([1 for f, d in r if 300 <= f <= 600])
a, b = ref(rl), ref(rr)
for (f, dl), (_, dr) in zip(rl, rr):
    print(f"{f:7.1f}  L {dl - a:+6.1f}  R {dr - b:+6.1f}  " + "#" * max(0, int((dl - a + dr - b) / 2 + 10)))
