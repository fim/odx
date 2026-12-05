# Roon: the gateway as a read-only Roon extension

Roon plays to the gateway through its Squeezebox support (SlimProto) or as an AirPlay zone, and both carry audio
only: no title, artist, album or artwork, and over AirPlay Roon calls itself "iTunes". So the gateway is also a Roon
**extension** (`internal/roon`): it registers with the Roon Core, subscribes to the zones, and when the session
playing comes from Roon, the Play page shows what Roon says plays there, its artwork, and "controlled by Roon".

It is read-only: it sends the Core its registration, one zone subscription and image requests, nothing else. No
transport control, no volume, no settings.

## Setup, once

Roon → **Settings → Extensions**: "odx" (publisher "odx") is listed; press **Enable**. Until then the
gateway's status says `waiting for approval` and the Play page shows that hint. The Core then issues a token the
gateway keeps (below), so this is asked once per Core.

## The protocol, as confirmed from RoonLabs' official node library

Read from the sources on 2026-11-14, `master` of each repository:
[node-roon-api](https://github.com/RoonLabs/node-roon-api) at `055dae6c2ac45b6c738aa3b9e5ac1fd722ed60e8`,
[node-roon-api-transport](https://github.com/RoonLabs/node-roon-api-transport) at `2ee60008a4cdb90c34ff3de58bb4b949067f1d20`,
[node-roon-api-image](https://github.com/RoonLabs/node-roon-api-image) at `a5f0efaf2dfb5457e91abe326c3a40d865131d32`,
and [node-roon-api-status](https://github.com/RoonLabs/node-roon-api-status) (`lib.js`, 32 lines). Line numbers are
those files'.

### Transport (`transport-websocket.js`)

- The websocket is `ws://HOST:PORT/api` (l. 13). Every message is sent as a **binary** frame (l. 66,
  `{binary: true, mask: true}`); the parser takes whatever arrives (l. 48–58), so the gateway reads text and binary
  frames alike.
- Heartbeat: a websocket ping every 10 s; a ping still unanswered at the next tick terminates the connection
  (l. 17–31). So the Core answers websocket pings. The gateway does the same (`Config.Heartbeat`, 10 s).
- A message that does not parse closes the transport (l. 52–56).

### MOO/1 framing (`moo.js`, `moomsg.js`)

- First line `MOO/1 VERB NAME`, then header lines, a blank line, the body (`moo.js` l. 65–78, parsed l. 84–191).
- VERB is `REQUEST` (NAME is `service/method`, e.g. `com.roonlabs.registry:1/info`; l. 164–175), `CONTINUE` or
  `COMPLETE` (NAME is the answer: `Success`, `Registered`, `Subscribed`, `Changed`…; `moomsg.js` l. 36, 79).
- Headers: `Request-Id` (required: a message without one is refused, l. 110–113), `Content-Length` and
  `Content-Type` (each requires the other when there is a body; data after the header without a length is refused,
  l. 114–141). A JSON body is `application/json`; anything else is handed on as bytes (l. 129–139), which is how
  an image arrives. Other headers are kept (`Logging: quiet` is one, `lib.js` l. 474).
- Each side numbers its own requests from 0 (`moo.js` l. 9, 66, 81). Answers carry the request's `Request-Id`; a
  `COMPLETE` ends that request, a `CONTINUE` leaves it open (l. 193–202). An answer to an id never asked closes the
  connection (`lib.js` l. 486–488).
- Subscriptions: `service/subscribe_NAME` with body `{subscription_key: N}` (N counts from 0 per connection),
  answered by `CONTINUE Subscribed`, then `CONTINUE Changed` as things change (`moo.js` l. 18–39).

### Registration (`lib.js`)

- On open: `REQUEST com.roonlabs.registry:1/info` (no body), answered `{core_id, display_name, display_version}`
  (l. 444–448; `core.js` l. 3–8).
- Then `REQUEST com.roonlabs.registry:1/register` with the extension's info (l. 450–453): `extension_id`,
  `display_name`, `display_version`, `publisher`, `email` (all required strings, l. 65–69), optional `website`,
  `required_services`, `optional_services`, `provided_services` (arrays of service names, l. 94–103, 351–353), and
  `token` when one was kept for that `core_id` (l. 447–448).
- The answer named `Registered` carries `{core_id, display_name, display_version, token, provided_services, …}`; the
  token is persisted per core as `{tokens: {core_id: token}}` (l. 518–528; default store `config.json` key
  `roonstate`, l. 71–79, 222–237). The gateway keeps the same shape in `roon.json` (0600) in its streamer data
  directory.
- Every extension provides `com.roonlabs.ping:1`, whose `ping` is answered `COMPLETE Success` (l. 344–350). An
  unknown service or method is answered `COMPLETE InvalidRequest {error}` (l. 400, 483).
- `com.roonlabs.status:1` (node-roon-api-status) is optional: `subscribe_status` → `CONTINUE Subscribed {message,
  is_error}`, `get_status` → `COMPLETE Success {message, is_error}`, `unsubscribe_status` → `COMPLETE
  Unsubscribed` (status `lib.js` l. 4–19; `lib.js` l. 383–388). The gateway provides it: Roon shows its line under
  the extension.

### Zones (`node-roon-api-transport/lib.js`)

- Service `com.roonlabs.transport:2` (l. 3). `subscribe_zones` (l. 354–377): `Subscribed {zones: [Zone]}`, then
  `Changed {zones_removed: [zone_id], zones_added: [Zone], zones_changed: [Zone], zones_seek_changed: [{zone_id,
  seek_position, queue_time_remaining}]}`, a changed zone replacing the old one whole.
- Zone (l. 15–48): `zone_id`, `display_name`, `outputs: [Output]`, `state` (`playing` | `paused` | `loading` |
  `stopped`), `seek_position`, `now_playing: {seek_position, length (s), image_key, one_line: {line1}, two_line:
  {line1, line2}, three_line: {line1, line2, line3}}`. Output (l. 50–82): `output_id`, `zone_id`, `display_name`,
  `state`, `volume`…
- The gateway reads `three_line` as title / artist / album (falling back to `two_line`, then `one_line`), `length`
  as the duration, and `seek_position` as the position, run on from when it arrived while the zone plays.

### Images (`node-roon-api-image/lib.js`)

- `REQUEST com.roonlabs.image:1/get_image {image_key, scale: "fit"|"fill"|"stretch", width, height, format:
  "image/jpeg"|"image/png"}` (l. 42–55; width and height are required with scale, l. 36–39); answered `COMPLETE
  Success` with the image as the body and its type as `Content-Type` (l. 52). The gateway asks 600 × 600, `fit`,
  JPEG, accepts at most 4 MB, serves only bytes that sniff as an image, and keeps the last 16 by `image_key`.

### Discovery (`sood.js`, `lib.js` l. 113–213)

- SOOD over UDP port **9003**; queries go to multicast **239.255.90.90** and each interface's broadcast address
  (l. 19–20, 109–120). A message is `SOOD`, a version byte 2, a type byte (`Q` query, `R` reply), then properties:
  1-byte name length, name, 2-byte big-endian value length (0xFFFF: null), value (l. 33–81, 83–107).
- The query is `{query_service_id: "00720724-5143-4a9b-abac-0e50cba674bb", _tid: <uuid>}` (`lib.js` l. 166, 172);
  a Core replies with `service_id` (that id), `unique_id`, `http_port`, … (l. 137–162), sent back to the asking
  socket unless `_replyaddr`/`_replyport` say otherwise (`sood.js` l. 68–75). `http_port` is the websocket's port.
- The gateway **never multicasts or broadcasts**. With no port configured it sends one unicast query to the
  configured host (default 127.0.0.1) port 9003, waits 1.5 s, and otherwise tries ports 9330 then 9100.

## How the gateway uses it

- `serve --roon` (default `on`, env `ODX_ROON`): `on` is the Core on this machine (127.0.0.1, port by SOOD then
  9330, 9100); `host` or `host:port` names another; `off` disables. The installed plist needs nothing.
- Registers as extension `io.odx.gateway`, "odx", version 1.0, publisher `odx`, email
  `noreply@localhost` (nothing personal goes to Roon); requires `com.roonlabs.transport:2` and
  `com.roonlabs.image:1`; provides `com.roonlabs.status:1` and `com.roonlabs.ping:1`.
- Reconnects after any drop, backing off from 1 s to 30 s (reset after a successful registration). The zones are
  forgotten while disconnected.
- **Which session is Roon's**: a Squeezebox session whose controller is "Roon" (the SlimProto front end names it so
  when the server has no JSON-RPC, i.e. is not Lyrion), or an AirPlay session whose sender calls itself "iTunes".
- **Which zone plays to it**: one whose `display_name`, or one of whose outputs' `display_name`, contains the
  player's name ("odx" by default, any case) and that has something on: `playing` preferred, then `paused` or
  `loading`. Roon lists the Squeezebox and AirPlay outputs as separate zones of the same name; the playing one wins.
  For the Squeezebox session only (certainly Roon's), when no zone carries the name (it was renamed in Roon), the one
  zone playing is taken; two playing is no answer. An "iTunes" AirPlay sender may be iTunes itself, so it needs the
  name.
- **The overlay**: `GET /api/streamer`'s `session` then shows Roon's title, artist, album, `durationMs`,
  `positionMs` and `controller: "Roon"`; `meta.artUrl` is `/api/streamer/art?v=r<hash of image_key>`, and that
  endpoint fetches the image from the Core through `get_image` (the page never reaches Roon). The snapshot's
  `streamer.title`/`artist` carry it too, so the page reads the new state when Roon changes track. The overlay is
  applied where the session is shown, not written into the hub: the front end keeps owning its session's own
  metadata, and the hub knows nothing of Roon. Transport controls stay the front end's.
- `GET /api/streamer` has `roon: {state: "off"|"looking"|"waiting for approval"|"connected", core?, detail?}`;
  `odx streamer` prints it as a `roon:` line.

## Used live on one system; not verified point by point

The extension has been enabled and used with a real Roon Core on one system. The tests use a fake Core
(`internal/roon/roontest`). The points below were not each checked on their own:

- That a register without an approved token is **held unanswered** until the extension is enabled, then
  answered `Registered` (lib.js only shows that `Registered` arrives through the register callback; whether a
  `CONTINUE` or a `COMPLETE`, either is accepted). The status turns `waiting for approval` 1 s after register when
  nothing came.
- The Core's port: whether it answers a **unicast** SOOD query sent to 127.0.0.1:9003 (sood.js only ever
  multicasts and broadcasts), and whether the fallback 9330 (recent Cores) or 9100 (older) is right.
- What the zone and output `display_name` are for the gateway's Squeezebox device (the ModelName it sends) and for
  its AirPlay output, and whether renaming it in Roon changes the zone's name, the output's, or both.
- That Roon's `seek_position` tracks what is heard closely enough (Roon accounts for a Squeezebox's reported
  elapsed time and AirPlay's latency; the hub's own position is not used for Roon's sessions).
- That the Core answers websocket pings (transport-websocket.js depends on it).
