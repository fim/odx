# TCP forwarder: 127.0.0.1:<1xxxx> -> unit ports, so binaries without macOS Local Network permission can reach the
# unit through Python (which has it). Usage: python3 -I forward.py <unit-ip> <streamer-ip>
import asyncio, sys
if len(sys.argv) != 3:
    sys.exit("usage: forward.py <unit-ip> <streamer-ip>")
UNIT, STREAMER = sys.argv[1], sys.argv[2]
ROUTES = {19001: (UNIT, 9001), 19002: (UNIT, 9002), 14320: (UNIT, 4320), 14321: (UNIT, 4321), 13000: (STREAMER, 3000)}
async def pipe(r, w):
    try:
        while (d := await r.read(65536)):
            w.write(d); await w.drain()
    except Exception:
        pass
    finally:
        w.close()
def handler(dst):
    async def h(cr, cw):
        try:
            ur, uw = await asyncio.open_connection(*dst)
        except OSError:
            cw.close(); return
        await asyncio.gather(pipe(cr, uw), pipe(ur, cw))
    return h
async def main():
    servers = [await asyncio.start_server(handler(dst), "127.0.0.1", port) for port, dst in ROUTES.items()]
    print("forwarding", {p: f"{h}:{q}" for p, (h, q) in ROUTES.items()}, flush=True)
    await asyncio.gather(*(s.serve_forever() for s in servers))
asyncio.run(main())
