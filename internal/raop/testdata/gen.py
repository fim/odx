#!/usr/bin/env python3
"""Regenerates the ALAC fixtures beside this file: python3 gen.py <this directory>

Each fixture is a pair: NAME.pcm (the s16le stereo input) and NAME.alac (the encoder's packets, each prefixed by its
length as a big-endian uint32). ALAC is lossless, so the decoder must return the .pcm exactly.

ffmpeg-*: ffmpeg's ALAC encoder, one 352-frame packet each (a short final frame, so it carries its own length).
apple-4096: Apple's own encoder (macOS afconvert), 4096-frame packets and a short last one.
Needs ffmpeg, ffprobe and (macOS) afconvert. The tests only read the committed files.
"""
import json
import math
import os
import random
import re
import struct
import subprocess
import sys
import tempfile
import wave

random.seed(7)
out = sys.argv[1]
tmp = tempfile.mkdtemp()


def wav(name, frames):
    w = wave.open(name, "wb")
    w.setnchannels(2)
    w.setsampwidth(2)
    w.setframerate(44100)
    w.writeframes(b"".join(struct.pack("<hh", l, r) for l, r in frames))
    w.close()


def clamp(x):
    return max(-32768, min(32767, int(x)))


def music(n, seed=0):
    return [
        (
            clamp(9000 * math.sin(2 * math.pi * 440 * (i + seed) / 44100) + 3000 * math.sin(2 * math.pi * 1234.5 * i / 44100) + random.randint(-40, 40)),
            clamp(7000 * math.sin(2 * math.pi * 440 * (i + seed) / 44100 + 0.4) + 5000 * math.sin(2 * math.pi * 97 * i / 44100) + random.randint(-40, 40)),
        )
        for i in range(n)
    ]


def quiet(n):
    return [(0, 0) if 60 <= i < 200 else (random.randint(-3, 3), random.randint(-2, 2)) for i in range(n)]


def noise(n):
    return [(random.randint(-32768, 32767), random.randint(-32768, 32767)) for _ in range(n)]


def silence(n):
    return [(0, 0)] * n


def packets(path):
    j = json.loads(subprocess.check_output(["ffprobe", "-v", "error", "-show_packets", "-show_data", "-of", "json", path]))
    res = []
    for p in j["packets"]:
        b = bytearray()
        for line in p["data"].strip().split("\n"):
            m = re.match(r"^[0-9a-f]+:((?: [0-9a-f]{2,4})+)", line)
            b += bytes.fromhex(m.group(1).replace(" ", ""))
        assert len(b) == int(p["size"]), (len(b), p["size"])
        res.append(bytes(b))
    return res


def save(name, frames, pk):
    with open(os.path.join(out, name + ".pcm"), "wb") as f:
        f.write(b"".join(struct.pack("<hh", l, r) for l, r in frames))
    with open(os.path.join(out, name + ".alac"), "wb") as f:
        f.write(b"".join(struct.pack(">I", len(p)) + p for p in pk))
    print(name, len(frames), [len(p) for p in pk])


t_wav, t_m4a, t_caf = (os.path.join(tmp, n) for n in ("t.wav", "t.m4a", "t.caf"))
for name, fr in [
    ("ffmpeg-music", music(352)),
    ("ffmpeg-music2", music(352, 352)),
    ("ffmpeg-quiet", quiet(352)),
    ("ffmpeg-noise", noise(352)),
    ("ffmpeg-silence", silence(352)),
]:
    wav(t_wav, fr)
    subprocess.check_call(["ffmpeg", "-v", "error", "-y", "-i", t_wav, "-c:a", "alac", t_m4a])
    pk = packets(t_m4a)
    assert len(pk) == 1
    save(name, fr, pk)

fr = music(4096 * 2) + quiet(2000)
wav(t_wav, fr)
subprocess.check_call(["afconvert", "-f", "caff", "-d", "alac", t_wav, t_caf])
save("apple-4096", fr, packets(t_caf))
