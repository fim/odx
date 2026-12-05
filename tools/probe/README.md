# Read-only probe tools

Used to build `docs/API-MAP.md`. All of them are **read-only**: `rec.py` only calls the methods you pass, so pass
getters only. Keep what they record in `captures/` or `raw/`, which git ignores: a recording of a session can hold
login tokens.

| Tool | Use |
|---|---|
| `rec.py <ws-url> <out.json> 'Class.method\|[json args]' …` | jrpc-oo handshake, then sequential calls; writes a fixture (stdlib Python) |
| `list.mjs <ws-url>` | handshake only; prints the server's method list (Node) |
| `forward.py <unit-ip> <streamer-ip>` | forwards 127.0.0.1 ports to the unit's and the streamer's, for programs macOS keeps off the local network |
| `capture.mjs <url> <out.json> <secs> [shot.png]` | passive headless-Chrome capture of HTTP and WS frames (playwright-core, `channel: chrome`); `CAPTURE_PROXY` sets an HTTP proxy |
| `listen.py`, `meters.py`, `roomresp.py` | see the comment at the top of each |

macOS can deny a program access to the local network (`EHOSTUNREACH`, `ERR_ADDRESS_UNREACHABLE`) while curl and
Python keep it; `forward.py` and `CAPTURE_PROXY` are for that case.
