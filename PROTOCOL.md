# Xiaozhi Device Protocol: Server Specification

Version 0.2 (draft), 2026-12-01. Section 13.1 records answers found in the Coglet firmware source.

This document specifies the server side of the protocol used by Xiaozhi-compatible voice devices (ESP32 firmware and compatible clients). It is written so that a new server can be implemented from this document alone, without reference to any existing server's source code.

Target implementation: Go. Section 12 has Go-specific notes.

## 0. Conventions and sources

The key words MUST, SHOULD and MAY are used as in RFC 2119.

Every rule is tagged with where it comes from:

| Tag | Meaning |
| --- | --- |
| **[FW]** | Stated in the device firmware's protocol documentation (`docs/websocket.md`, `docs/ota.md`, `docs/mcp-protocol.md` in the open-source ESP32 firmware repository, MIT licensed). The firmware is the client, so [FW] is the authority on what devices send and accept. |
| **[REF]** | Observed in an existing open-source server implementation that is known to work with current devices. Useful as evidence of what devices tolerate. Behaviour marked "do not copy" is a known defect. |
| **[NEW]** | A design decision for the new server, usually to fix a defect or security problem in [REF]. |
| **[VERIFY]** | The sources disagree or are silent. Check against a real device or the firmware source before relying on it. Collected in section 13. |

"Text frame" and "binary frame" mean WebSocket opcodes 1 and 2. JSON examples show field order for readability only; field order is not significant.

---

## 1. Overview

A device talks to the server over two channels:

1. **OTA / provisioning (HTTP).** On boot the device POSTs its identity and firmware details to an OTA URL that is configured into the firmware. The response tells it where the WebSocket server is, what token to use, the current time, whether a firmware update is available, and (optionally) an activation code if the device isn't bound to an account yet.
2. **Session (WebSocket).** The device opens a WebSocket, exchanges `hello` messages, then streams Opus audio up while the server streams recognised text, status messages and synthesised Opus audio back. Device-side tools (volume, camera, screen, etc.) are exposed to the server over the same socket using MCP (JSON-RPC 2.0).

A third, optional channel is the **vision HTTP endpoint**, which the device calls directly to ask questions about a camera photo (section 8).

An alternative MQTT + UDP transport also exists in the firmware (section 11). It is out of scope for the first version.

```
Device                                   Server
  |  POST /ota/  (identity, versions)  ->  |
  |  <- websocket url+token, time, fw      |
  |                                         |
  |  WS upgrade (Authorization, Device-Id) |
  |  hello  ->                              |
  |  <- hello (session_id, audio_params)   |
  |  <- mcp initialize / tools/list        |
  |  listen start + Opus frames  ->        |
  |  <- stt, tts start, llm, sentences...  |
  |  <- Opus frames                         |
  |  <- tts stop                            |
```

---

## 2. Device identity

| Identifier | Format | Source | Notes |
| --- | --- | --- | --- |
| Device-Id | MAC address, six colon-separated hex pairs, e.g. `aa:bb:cc:dd:ee:ff` [FW] | HTTP header on OTA, WebSocket upgrade and vision requests | The primary key for a device. |
| Client-Id | UUID v4, persisted by the firmware, regenerated if NVS is erased or the firmware is fully re-flashed [FW] | HTTP header on OTA and WebSocket upgrade; also `uuid` in the OTA body | Identifies a firmware install rather than the hardware. |
| Serial-Number | Free text | OTA header, only on boards that have one provisioned [FW] | Used by activation v2 (section 4.6). |

Rules:

- **[NEW]** The server MUST normalise Device-Id before use: upper- or lower-case consistently, accept `:` or `-` separators, and reject anything that isn't 12 hex digits. [REF] matched the raw string exactly, so the same device sending different formats became two devices.
- **[NEW]** The server MUST NOT use Device-Id or Client-Id in a file path without sanitising it. [REF] used the raw Device-Id in an upload path, which allowed path traversal.
- **[NEW]** Device-Id is a claim, not a credential. Anyone can send any MAC. Authentication comes from the token issued at OTA time (section 4.4) and checked on the WebSocket (section 5.2).
- **[VERIFY]** Whether firmware sends the same Device-Id format on OTA, WebSocket and vision requests.

---

## 3. Transport summary

| Channel | Protocol | Default in [REF] | Recommendation [NEW] |
| --- | --- | --- | --- |
| OTA | HTTP POST, JSON | `http://<host>:8080/api/ota/` | Configurable base path; serve both with and without the trailing slash. |
| Session | WebSocket | `ws://<host>:8000/` (any path accepted) | One configurable path, e.g. `/xiaozhi/v1/`. Support `wss://` (TLS) directly or behind a reverse proxy. |
| Vision | HTTP POST, multipart | `http://<host>:8080/api/vision` | Configurable; advertised to the device in MCP `initialize`. |
| Firmware download | HTTP GET | `/api/ota_bin/<file>` | Advertise an **absolute** URL that actually resolves (see 4.5). |

The OTA URL is configured into the firmware build (or set by the user on the device). Everything else the device learns from the OTA response, so the server is free to choose its own paths and ports.

---

## 4. OTA and provisioning (HTTP)

### 4.1 Endpoints

| Method | Path | Purpose | Source |
| --- | --- | --- | --- |
| POST | `<base>/ota/` | Check-in and configuration | [FW] (firmware docs use `/xiaozhi/ota/`; the prefix is deployment-specific) |
| POST | `<base>/ota/activate` | Activation polling (section 4.6) | [FW] The firmware appends `activate` to the OTA URL. |
| GET | `<base>/ota/` | Health check | [REF] Returns plain text. Optional. |
| OPTIONS | `<base>/ota/` | CORS preflight | [REF] Optional. |

**[NEW]** The server SHOULD accept `<base>/ota` without the trailing slash as well, without redirecting. [VERIFY] whether firmware follows redirects.

### 4.2 Request headers

| Header | Required | Meaning | Source |
| --- | --- | --- | --- |
| `Device-Id` | Yes | MAC address | [FW] |
| `Client-Id` | Yes [FW] (optional in [REF]) | Persisted UUID v4. Must match body `uuid` if both are present. | [FW] |
| `User-Agent` | Sent | `<BOARD_NAME>/<firmware-version>` | [FW] |
| `Accept-Language` | Sent | Device UI language, e.g. `en-US`, `zh-CN` | [FW] |
| `Content-Type` | Yes | `application/json` | [FW] |
| `Activation-Version` | Sent | `"1"` if the device has no usable serial number, `"2"` if it does | [FW] |
| `Serial-Number` | When provisioned | Device serial | [FW] |

Responses:

- Missing `Device-Id`: **[REF]** returned `400 {"success":false,"message":"..."}`. **[NEW]** do the same.
- Body that is not a JSON object: `400`.

**[NEW]** The server SHOULD use `Accept-Language` to choose the language of any human-readable text it returns (activation message, errors).

### 4.3 Request body

All fields are optional and SHOULD be parsed leniently (the firmware sends some numbers as strings). [FW] [REF]

```json
{
  "version": 2,
  "language": "en-US",
  "flash_size": 16777216,
  "minimum_free_heap_size": "123456",
  "mac_address": "aa:bb:cc:dd:ee:ff",
  "uuid": "6f1b8a4e-2c7d-4b5e-9a10-3c2d1e0f9a8b",
  "chip_model_name": "esp32s3",
  "chip_info": { "model": 9, "cores": 2, "revision": 2, "features": 18 },
  "application": {
    "name": "xiaozhi",
    "version": "1.6.0",
    "compile_time": "Jan  1 2026T00:00:00Z",
    "idf_version": "v5.3",
    "elf_sha256": "abcd..."
  },
  "partition_table": [ { "label": "nvs", "type": 1, "subtype": 2, "address": 36864, "size": 16384 } ],
  "ota": { "label": "ota_0" },
  "display": { },
  "board": {
    "type": "example-board",
    "name": "my-board",
    "ssid": "HomeWiFi",
    "rssi": -55,
    "channel": 6,
    "ip": "192.168.1.23",
    "mac": "aa:bb:cc:dd:ee:ff"
  },
  "protocol": { "features": { "mcp": true, "mcp_20260728": true, "udp_probe": true, "aec": false, "glyph_push": false } }
}
```

Field notes:

- `version` is the layout version of this request body (currently 2) [FW], not the firmware version.
- `application.version` is the running firmware version, as dot-separated integers [FW].
- `protocol.features` advertises optional capabilities [FW]. `mcp_20260728` indicates support for the newer MCP revision (section 7.6).
- `display` is present on boards with screens; its contents aren't specified in either source.

Fields the server SHOULD store: `mac_address`, `uuid`, `chip_model_name`, `application` (at least `version`), `board.type`, `board.name`, `language`, `protocol.features`. [REF] stored most of these.

### 4.4 Response

`200 OK`, `application/json`:

```json
{
  "websocket": {
    "url": "wss://voice.example.com/xiaozhi/v1/",
    "token": "dvt_3q2+7w...",
    "version": 1
  },
  "server_time": { "timestamp": 1796083200000, "timezone_offset": -300 },
  "firmware": { "version": "1.6.2", "url": "https://voice.example.com/firmware/example-board/1.6.2.bin" },
  "activation": { "code": "123456", "message": "Go to https://voice.example.com/activate\n123456", "challenge": "b7c1..." }
}
```

| Field | Rules | Source |
| --- | --- | --- |
| `websocket.url` | Absolute `ws://` or `wss://` URL the device connects to. MUST be reachable from the device (not `localhost`). | [FW] [REF] |
| `websocket.token` | Per-device bearer token. If non-empty and contains no spaces, the firmware sends it as `Authorization: Bearer <token>` on the WebSocket upgrade. | [FW]. [REF] never sent a token. **[NEW]** MUST send one. |
| `websocket.version` | Optional. Selects the binary framing version (section 6.3). Omit or send `1` unless you implement v2/v3. | [FW] [VERIFY] |
| `server_time.timestamp` | Current time, Unix epoch **milliseconds**, UTC. | [FW] [REF] |
| `server_time.timezone_offset` | Minutes **east** of UTC, added once by the firmware. US Eastern Standard Time is `-300`, US Pacific Standard Time is `-480`. | [FW]. [REF] hard-coded `480` (UTC+8). **[NEW]** MUST be configurable, ideally per device. |
| `firmware.version` | Latest firmware version available for this device's board. | [FW] [REF] |
| `firmware.url` | Absolute download URL, or `""` for "no update". The device compares versions itself; `"force": 1` in the `firmware` object overrides the comparison. | [FW]. [REF] sent a relative URL that didn't resolve. **[NEW]** MUST be absolute and resolvable. |
| `activation` | Present only if the device must be activated (bound to an owner) before use. **Absent for a bound device.** | [FW]. [REF] had no activation. |
| `mqtt` | **Its presence selects the MQTT transport, even if empty.** Omit it to use WebSocket. | [FW] |

Rules:

- **[NEW]** The server MUST NOT include `mqtt` unless it implements section 11.
- **[NEW]** Firmware selection SHOULD be per board type (`board.type` or `User-Agent`), not "highest file in a folder" as in [REF], which advertised the same image to every board.
- **[NEW]** The server SHOULD include integrity information alongside the firmware (e.g. a SHA-256), if the firmware can use it. [VERIFY] whether the firmware checks any.
- **[REF]** created a device record on the first OTA request from an unknown Device-Id. **[NEW]** MAY do the same, but MUST NOT grant an unknown device access to anything until it has been activated or approved (section 9).

### 4.5 Firmware download

- `GET <firmware.url>` returns the image as `application/octet-stream`. Range requests SHOULD be supported (Go's `http.ServeContent` does this).
- **[NEW]** The path MUST be validated against a fixed directory (reject `..`, absolute paths, symlinks out of the directory).
- **[NEW]** Firmware downloads MAY require the device token; [VERIFY] whether the firmware sends `Authorization` on firmware downloads.

### 4.6 Activation (binding a device to an owner)

Activation is how a new device gets tied to a user account. [REF] didn't implement it; the flow below is from [FW].

1. The device checks in (4.4). If the server returns an `activation` object, the device shows `activation.message` on screen and/or speaks `activation.code`.
2. The user enters the code in the server's admin UI, which binds the device to their account.
3. Meanwhile the device polls `POST <ota-url>activate`:
   - **v1** (`Activation-Version: 1`): body `{}`.
   - **v2** (`Activation-Version: 2`, `Serial-Number` header): body
     ```json
     { "algorithm": "hmac-sha256", "serial_number": "SN123", "challenge": "<from activation.challenge>", "hmac": "<64 lowercase hex>" }
     ```
     where `hmac = HMAC-SHA256(device_key, challenge)`. The device key is provisioned at manufacture, so v2 only works if the server knows each device's key.
4. Responses:
   - `202 {"message":"Device activation timeout"}`: still waiting; the device retries.
   - `200 {"message":"Device activated","device_id":12345}`: bound. `device_id` is the server's record id, not the MAC. The device then repeats the OTA check-in.
   - Any other status: failure.
5. Device retry behaviour [FW]: up to 10 activation attempts, waiting 3 s after a `202` and 10 s after other failures. Startup check-ins allow 10 consecutive failures with exponential backoff from 10 s.

**[NEW]** Recommendation for a home server: implement v1. Generate a 6-digit code per device with `crypto/rand`, expire it after ~10 minutes, rate-limit attempts, and show it in the admin UI's "pending devices" list for one-click approval. v2 is only useful with manufacturer-provisioned keys.

---

## 5. WebSocket session: connection and handshake

### 5.1 Connection

- The device connects to `websocket.url` from the OTA response. [FW]
- No subprotocol is negotiated. [FW] [REF]
- **[NEW]** The server SHOULD reject upgrades with an unexpected `Origin` header (browsers send one; the firmware doesn't). [REF] accepted any origin, which lets any web page a user visits open sessions.

### 5.2 Upgrade request headers

| Header | Meaning | Source | Server rule [NEW] |
| --- | --- | --- | --- |
| `Authorization` | `Bearer <websocket.token>` | [FW] | MUST validate. Reject with HTTP 401 before upgrading if missing or invalid. Constant-time comparison. |
| `Protocol-Version` | Binary framing version: `1`, `2` or `3` | [FW] | MUST honour (section 6.3). Reject unsupported versions with 400. |
| `Device-Id` | MAC address | [FW] [REF] | MUST be present and MUST match the device the token was issued to. |
| `Client-Id` | Firmware install UUID | [FW] [REF] | SHOULD be present; MAY be checked against the value stored at OTA. |

[REF] also accepted `?device-id=` and `?client-id=` query parameters and optional `Session-Id` / `Transport-Type` headers, for non-firmware clients such as test tools and mobile apps. **[NEW]** MAY support the query parameters for clients that can't set headers (browsers), but the token check still applies.

[REF] did not check `Authorization` at all. That is the single most important thing not to copy.

### 5.3 Client `hello`

The first text frame from the device. [FW]

```json
{
  "type": "hello",
  "version": 1,
  "features": { "mcp": true, "aec": true },
  "transport": "websocket",
  "audio_params": { "format": "opus", "sample_rate": 16000, "channels": 1, "frame_duration": 60 }
}
```

| Field | Meaning |
| --- | --- |
| `version` | Protocol version. [FW] docs disagree on whether this mirrors `Protocol-Version`. [VERIFY] |
| `features.mcp` | Device exposes MCP tools (section 7). Always set by current firmware. |
| `features.aec` | Device wants the server to do acoustic echo cancellation (only with binary protocol v2 timestamps). |
| `features.glyph_push`, `text_font` | Optional display extensions. [FW] Out of scope; ignore. |
| `transport` | `"websocket"` |
| `audio_params` | Format of audio the **device sends**: Opus, 16 kHz, mono, 60 ms frames. |

[REF] also accepted `"format": "pcm"` from non-firmware clients, meaning raw 16-bit little-endian PCM in both directions. **[NEW]** MAY support PCM for test clients.

### 5.4 Server `hello`

Sent in reply to the client `hello`. [FW] [REF]

```json
{
  "type": "hello",
  "transport": "websocket",
  "session_id": "8f9e2a1c-4b3d-4e5f-a6b7-c8d9e0f1a2b3",
  "audio_params": { "format": "opus", "sample_rate": 24000, "channels": 1, "frame_duration": 60 }
}
```

Rules:

- `type` MUST be `"hello"` and `transport` MUST be `"websocket"`; the firmware rejects anything else. [FW]
- `session_id` SHOULD be present; the device echoes it in later messages. [FW] **[NEW]** Use a random UUID, not something derived from the MAC.
- `audio_params` describes the audio the **server sends**. [FW] says it's optional and the device resamples if it differs from its output rate. [REF] always sent 24000 Hz Opus and that works with current firmware. **[NEW]** Send 24000 Hz unless configured otherwise. [VERIFY] behaviour with 16000.
- [REF] also included `"version": 1`. Harmless to include.
- The device waits **10 seconds** for the server hello, then treats the connection as failed. [FW]
- **[NEW]** If the client hello doesn't arrive within ~10 s of the upgrade, the server SHOULD close the connection.
- **[NEW]** A second client `hello` on the same connection SHOULD be treated as a protocol error (close), unless testing shows firmware sends one after reconnect. [REF] accepted repeats.

### 5.5 Ordering after the handshake

**[NEW]** Required order:

1. Device: `hello`
2. Server: `hello`
3. Server: MCP `initialize` (only if `features.mcp` is true; section 7)
4. Normal traffic

[REF] sent MCP `initialize` immediately on connect, **before** the server hello, and it apparently works with current firmware. [VERIFY] Sending it after the hello is the safer order because the firmware ignores non-hello messages until the handshake completes, per [FW].

Binary audio frames received before the handshake completes MUST be dropped. [REF]

---

## 6. WebSocket session: messages and audio

### 6.1 Common envelope

Every JSON message is a text frame containing one object with a string `type` field. The device includes `session_id` in most messages [FW]; the server SHOULD include it in every message it sends.

- Unknown `type`: log and ignore. Do not close the connection. [FW] [REF]
- Malformed JSON: log and ignore. [FW] **[NEW]** [REF] echoed non-JSON text back to the sender; do not copy.
- **[NEW]** The server MUST set a maximum message size (e.g. 64 KiB for text, 4 KiB for an audio frame; a 60 ms Opus frame is well under 1 KiB) and close connections that exceed it.
- **[NEW]** Every handler MUST validate field types before use. A malformed message MUST NOT be able to crash the process. [REF] could be crashed by one message with a missing field.

### 6.2 Device → server messages

#### `listen`

```json
{ "session_id": "...", "type": "listen", "state": "start", "mode": "auto" }
{ "session_id": "...", "type": "listen", "state": "stop" }
{ "session_id": "...", "type": "listen", "state": "detect", "text": "Hey Xiaozhi" }
```

| `state` | Meaning | Server behaviour |
| --- | --- | --- |
| `start` | The device has started capturing and will stream audio. | Open (or reset) a speech-recognition stream. Record `mode`. |
| `stop` | The device stopped capturing (push-to-talk released). | Finalise the recognition stream; whatever has been recognised is the user's turn. |
| `detect` | The device's wake word fired. `text` is the wake phrase. Opus audio of the wake word may precede it (for voiceprint checks). | Treat as the start of an interaction. Typically reply with a short greeting (see below) or nothing; the device follows up with `listen start`. |

`mode` values [FW]:

| `mode` | Meaning | End of utterance decided by |
| --- | --- | --- |
| `auto` | Hands-free: the device listens, the server decides when the user has finished speaking. | Server (VAD / ASR end-pointing) |
| `manual` | Push-to-talk. | Device (`listen stop`) |
| `realtime` | Full duplex. The device keeps streaming audio while the server speaks (requires AEC), and the user can interrupt by speaking. | Server; an utterance during playback interrupts playback |

Rules:

- `state` is required. Ignore `listen` messages without it. [REF]
- **[NEW]** Default `mode` to `auto` if absent. [REF] only activated recognition when `mode` was present; [VERIFY] whether firmware always sends it.
- **[REF]** On `detect`, if quick replies are enabled and this is the first turn of the session, it spoke a short canned phrase ("I'm here") instead of calling the LLM, but only if the wake text matched a greeting pattern. Otherwise it ran a full turn with the wake text as the user's utterance. **[NEW]** Recommended: on `detect`, optionally play a short acknowledgement, and do not send the wake phrase to the LLM.

#### `abort`

```json
{ "session_id": "...", "type": "abort", "reason": "wake_word_detected" }
```

The user interrupted (wake word during playback, button press). [FW] `reason` is informational; `wake_word_detected` is the only documented value.

Server behaviour [REF]: stop generating and sending audio immediately, discard queued sentences, send `tts` `stop` (6.3), and reset recognition. **[NEW]** MUST take effect within one audio frame (~60 ms), so abort handling MUST NOT be queued behind a long-running LLM call. [REF] processed text messages on one goroutine, so an abort waited until the LLM finished.

#### `mcp`

```json
{ "session_id": "...", "type": "mcp", "payload": { "jsonrpc": "2.0", "id": 1, "result": { } } }
```

JSON-RPC traffic for device tools. Section 7.

#### Other device messages

| `type` | Status | Notes |
| --- | --- | --- |
| `iot` | Legacy, deprecated in favour of MCP [FW] | Carries `descriptors` and `states` arrays. [REF] only logged them. **[NEW]** Accept and ignore. |
| `goodbye` | MQTT transport only [FW] | Not sent over WebSocket. |
| `image` | Non-firmware clients [REF] | `{"type":"image","text":"What is this?","image_data":{"url":"...","data":"<base64>","format":"jpeg"}}` runs a vision turn. **[NEW]** If supported: accept base64 `data` only, or fetch `url` only through an allow-list (SSRF risk); never use `format` in a file path (path traversal in [REF]). |
| `chat` | Non-firmware clients [REF] | [REF] used the raw JSON as the user's text (a bug). **[NEW]** If supported, read a `text` field. |
| `custom` | Firmware build option [FW] | `{"type":"custom","payload":{...}}`. Optional. |

### 6.3 Server → device messages

#### `stt`

What the server recognised (or received as text). Sent once per turn, as soon as the utterance is final. [FW] [REF]

```json
{ "session_id": "...", "type": "stt", "text": "What's the weather like today?" }
```

#### `llm` (emotion)

Sets the face/emoji on the device's screen. [FW] [REF]

```json
{ "session_id": "...", "type": "llm", "emotion": "thinking", "text": "🤔" }
```

Known emotions and their emoji, as used by [REF] (the firmware maps the `emotion` name to its own artwork; `text` is a fallback):

| emotion | emoji | emotion | emoji | emotion | emoji |
| --- | --- | --- | --- | --- | --- |
| neutral | 😐 | happy | 😊 | laughing | 😂 |
| funny | 🤡 | sad | 😢 | angry | 😠 |
| crying | 😭 | loving | 🥰 | embarrassed | 😳 |
| surprised | 😮 | shocked | 😱 | thinking | 🤔 |
| winking | 😉 | cool | 😎 | relaxed | 😌 |
| delicious | 😋 | kissy | 😘 | confident | 😏 |
| sleepy | 😴 | silly | 🤪 | confused | 😕 |

Unknown emotions fall back to `neutral`. [REF] [VERIFY] the list against the firmware's emotion table; the names are the contract.

[REF] only ever sent `thinking`, once per turn. **[NEW]** SHOULD send `thinking` when the turn starts and MAY send a reply-appropriate emotion (e.g. ask the LLM to tag its reply) before the first sentence.

#### `tts`

Playback state and subtitles. [FW] [REF]

```json
{ "session_id": "...", "type": "tts", "state": "start" }
{ "session_id": "...", "type": "tts", "state": "sentence_start", "text": "It's sunny and 72 degrees." }
{ "session_id": "...", "type": "tts", "state": "sentence_end", "text": "It's sunny and 72 degrees." }
{ "session_id": "...", "type": "tts", "state": "stop" }
```

| `state` | Meaning | Source |
| --- | --- | --- |
| `start` | The server is about to speak. The device switches to the speaking state and stops treating incoming audio as noise. | [FW] |
| `sentence_start` | Subtitle for the audio that follows. | [FW] |
| `sentence_end` | The audio for that sentence has been sent. | [REF] (not in [FW] docs; harmless) |
| `stop` | The server has finished speaking. The device returns to listening (auto/realtime) or idle. | [FW] |

Rules:

- **[NEW]** `start` and `stop` MUST be paired, and `stop` MUST be sent **exactly once** per turn, after the last audio frame of the last sentence. [REF] could send `stop` mid-reply when the LLM was slower than playback, then more sentences and a second `stop`.
- **[NEW]** After an `abort`, send `stop` once (if a `start` was sent and no `stop` yet).
- [REF] also sent `index` (1-based sentence number) and `audio_codec: "opus"` fields. The firmware doesn't require them. MAY include.
- **[NEW]** Sentence text sent in `sentence_start` MUST be valid UTF-8. [REF] truncated at 255 bytes, which could split a character. If you truncate subtitles, do it on rune boundaries.
- [FW]: audio frames that arrive while the device is **listening** (i.e. before `tts start`) are dropped. Always send `start` before the first audio frame.

#### `system`

```json
{ "session_id": "...", "type": "system", "command": "reboot" }
```

Asks the device to reboot. [FW] `reboot` is the only documented command. Optional.

#### `alert`

```json
{ "session_id": "...", "type": "alert", "status": "Warning", "message": "Battery low", "emotion": "sad" }
```

Shows a notification on the device. [FW] Optional; useful for reporting server-side errors visually.

#### `mcp`

Server-initiated JSON-RPC requests to the device. Section 7.

#### Not sent over WebSocket

`goodbye` (MQTT only) [FW]. Server-side `iot` commands (legacy; [REF] never sent them).

### 6.4 Audio

#### Uplink (device → server)

| Property | Value | Source |
| --- | --- | --- |
| Codec | Opus | [FW] [REF] |
| Sample rate | 16000 Hz (as declared in client `hello`) | [FW] [REF] |
| Channels | 1 | [FW] [REF] |
| Frame duration | 60 ms (960 samples at 16 kHz) | [FW] [REF] |
| Framing (protocol v1) | One Opus packet per binary frame, no header | [FW] [REF] |

- Decode with the rate and channel count from the client `hello`. **[NEW]** If the speech-recognition provider needs a different rate, resample; [REF] assumed 16 kHz throughout. [VERIFY] whether any board sends 24 kHz or stereo.
- **[NEW]** Drop packets that fail to decode. [REF] forwarded undecodable bytes to recognition.

#### Downlink (server → device)

| Property | Value | Source |
| --- | --- | --- |
| Codec | Opus | [FW] [REF] |
| Sample rate | As announced in server `hello`; 24000 Hz in [REF] | [FW] [REF] [VERIFY] |
| Channels | 1 | [FW] [REF] |
| Frame duration | 60 ms (1440 samples at 24 kHz) | [FW] [REF] |
| Framing (protocol v1) | One Opus packet per binary frame | [FW] [REF] |

Encoding [REF]: Opus "VoIP" application, mono, 60 ms frames, last frame zero-padded. TTS output (MP3, WAV, PCM) is decoded, mixed to mono and resampled to 24 kHz before encoding. **[NEW]** Resample all TTS output; [REF] assumed WAV output was already 24 kHz.

**Pacing.** The device has a small playback buffer, so the server must not dump a whole sentence at once or send too slowly. [REF] sent the first 3 frames (180 ms) immediately, then sent frame *k* at `t0 + k × 60 ms − 180 ms`, staying about 180 ms ahead of real time, and checked for interruption every 10 ms. After a sentence's last frame it waited ~180 ms before sending `sentence_end`. **[NEW]** Use the same approach: a small pre-buffer (2–4 frames), then real-time pacing from a monotonic clock, with interruption checked at least once per frame.

**Barge-in.** In `auto` mode, [VERIFY] whether the device keeps uploading audio while the server speaks. In `realtime` mode it does, and a recognised utterance MUST stop playback (cancel queued audio, send `tts stop`) before the new turn starts.

#### Binary protocol versions 2 and 3

Selected by the `Protocol-Version` header. [FW] [REF] only implemented v1.

**v2**: each binary frame is a header followed by the payload:

| Offset | Size | Field | Meaning |
| --- | --- | --- | --- |
| 0 | 2 | version | Protocol version (2) |
| 2 | 2 | type | 0 = Opus audio, 1 = JSON |
| 4 | 4 | reserved | 0 |
| 8 | 4 | timestamp | Milliseconds; used for server-side echo cancellation (`features.aec`) |
| 12 | 4 | payload_size | Bytes of payload |
| 16 | n | payload | |

**v3**: compact header:

| Offset | Size | Field |
| --- | --- | --- |
| 0 | 1 | type |
| 1 | 1 | reserved |
| 2 | 2 | payload_size |
| 4 | n | payload |

[VERIFY] **byte order** (the firmware docs show packed C structs but don't state endianness; check the firmware source), the meaning of v3 `type` values, and what v2 `type: 1` (JSON) is used for. **[NEW]** Implement v1 first. Add v2 only when implementing server-side AEC.

### 6.5 Turn sequence (auto mode)

```
D→S  {"type":"listen","state":"detect","text":"Hey Xiaozhi"}      (optional: wake word)
D→S  {"type":"listen","state":"start","mode":"auto"}
D→S  [Opus 16 kHz frames ...]                                     server end-points the utterance
S→D  {"type":"stt","text":"What's the weather like today?"}
S→D  {"type":"tts","state":"start"}
S→D  {"type":"llm","emotion":"thinking","text":"🤔"}
     for each sentence of the reply, in order:
S→D    {"type":"tts","state":"sentence_start","text":"..."}
S→D    [Opus 24 kHz frames, paced]
S→D    {"type":"tts","state":"sentence_end","text":"..."}         (optional)
S→D  {"type":"tts","state":"stop"}
     device returns to listening (auto) or idle; it may send listen start again
```

Manual mode is the same except the device sends `listen stop` to end the utterance. Realtime mode is the same except the device never stops streaming, and a new utterance during playback interrupts it.

**Sentence splitting [NEW].** Stream the LLM reply and split it into sentences for TTS as soon as a sentence boundary appears, so speech starts before the LLM finishes. Split on sentence-final punctuation (`. ! ?` and their full-width forms) followed by whitespace or end of text, with care around decimals, abbreviations and URLs. Force a split after ~150 characters at the nearest comma or space. Strip Markdown, emoji and stage directions (`(laughs)`) before synthesis. [REF] split only on full-width punctuation by default and merged English sentences until they passed a byte threshold.

**Tool calls.** If the LLM calls a tool mid-reply, hold its text, run the tool (device MCP tool, server tool, or external MCP), feed the result back to the LLM, and speak the continuation within the same turn, still between one `tts start` and one `tts stop`.

### 6.6 Ending a session

- **Device closes the socket**: normal; free all resources. There is no close message over WebSocket. [FW]
- **Server ends the conversation** (e.g. the user said goodbye and the LLM called an "end conversation" tool): speak the goodbye, send `tts stop`, then close the socket. [REF]
- **[NEW]** Idle timeout: close sessions with no audio or messages for a configurable period (e.g. 5 minutes). [REF] had none.
- **[NEW]** Keepalive: send WebSocket pings (e.g. every 30 s) and close if no pong arrives. [VERIFY] whether the firmware sends its own pings.
- [REF] closed the socket immediately, without a message, when the recognised text exactly matched an exit phrase. **[NEW]** Prefer letting the LLM handle "goodbye" so it can respond.
- **[NEW]** Use a normal WebSocket close frame (code 1000) when the server closes.

---

## 7. Device tools: MCP over WebSocket

### 7.1 Roles and envelope

The **device is the MCP server** (it owns tools such as volume, brightness, camera); the **server is the MCP client**. [FW]

Every MCP message, in both directions, is a text frame:

```json
{ "session_id": "...", "type": "mcp", "payload": { "jsonrpc": "2.0", ... } }
```

The `payload` is a JSON-RPC 2.0 request, response or notification. [FW] [REF]

### 7.2 Initialization (protocol version 2024-11-05)

After the `hello` exchange, if `features.mcp` is true, the server sends `initialize`: [FW] [REF]

```json
{ "session_id": "...", "type": "mcp", "payload": {
  "jsonrpc": "2.0", "id": 1, "method": "initialize",
  "params": {
    "protocolVersion": "2024-11-05",
    "capabilities": {
      "vision": { "url": "https://voice.example.com/vision", "token": "<per-device vision token>" }
    },
    "clientInfo": { "name": "my-voice-server", "version": "0.1.0" }
  }
} }
```

- `capabilities.vision` tells camera-equipped devices where to send photos and which bearer token to use (section 8). Omit it if vision is disabled.
- [REF] also sent `"roots": {"listChanged": true}` and `"sampling": {}`. The device doesn't use them; MAY omit.

Device response:

```json
{ "jsonrpc": "2.0", "id": 1, "result": {
  "protocolVersion": "2024-11-05",
  "capabilities": { "tools": {} },
  "serverInfo": { "name": "example-board", "version": "1.6.0" }
} }
```

The server then sends the `notifications/initialized` notification (no `id`, no reply expected): [FW]

```json
{ "jsonrpc": "2.0", "method": "notifications/initialized" }
```

[REF] skipped this notification and the firmware still worked. **[NEW]** Send it; it's standard MCP.

### 7.3 Listing tools

```json
{ "jsonrpc": "2.0", "id": 2, "method": "tools/list", "params": {} }
```

Response:

```json
{ "jsonrpc": "2.0", "id": 2, "result": {
  "tools": [
    { "name": "self.audio_speaker.set_volume",
      "description": "Set the speaker volume (0-100).",
      "inputSchema": { "type": "object", "properties": { "volume": { "type": "integer", "minimum": 0, "maximum": 100 } }, "required": ["volume"] } }
  ],
  "nextCursor": "..."
} }
```

- **Pagination**: if `nextCursor` is present and non-empty, request the next page with `"params": {"cursor": "<nextCursor>"}`, passing it unchanged. Fetch all pages before using the tools. [FW] [REF]
- An invalid cursor returns error `-32602`; restart from the first page. [FW]
- Each page is limited to about 8000 bytes by the firmware. [FW]
- An empty tool list is valid. [FW]
- Device tool names conventionally start with `self.` [REF] [FW examples].
- **[NEW]** Cap the total number of tools and pages accepted from a device. [REF] appended indefinitely on repeated responses.
- **[NEW]** Keep the full `inputSchema` when passing tools to the LLM. [REF] kept only `type`, `properties` and `required`.

**Tool names and LLMs.** Most LLM function-calling APIs don't allow `.` in function names. [REF] replaced `.` with `_` and kept a reverse map. **[NEW]** Do the same, and also prefix device tools (e.g. `device__`) so they can't collide with server-side tools.

### 7.4 Calling a tool

```json
{ "session_id": "...", "type": "mcp", "payload": {
  "jsonrpc": "2.0", "id": 17, "method": "tools/call",
  "params": { "name": "self.audio_speaker.set_volume", "arguments": { "volume": 50 } }
} }
```

Success:

```json
{ "jsonrpc": "2.0", "id": 17, "result": { "content": [ { "type": "text", "text": "true" } ], "isError": false } }
```

Tool execution failure: same shape with `"isError": true` and the error message in `content[].text`. [FW]

Rules:

- **[NEW]** Request ids MUST be unique per connection across `initialize`, `tools/list` and `tools/call`. [REF] started call ids at 1, colliding with the fixed ids it used for `initialize` (1) and `tools/list` (2).
- [REF] used a 30 s timeout per call. **[NEW]** Use a timeout (10–30 s; camera calls are the slowest) and discard late responses.
- **[NEW]** Read errors from `content[].text` when `isError` is true (standard MCP). [REF] read a non-standard `result.error` field. [VERIFY] which the firmware uses.
- **[NEW]** Tool responses from the device are untrusted input to the LLM. Don't let them trigger privileged server actions without the same checks as user input.
- **[NEW]** MCP responses from the device MUST be processed even while an LLM turn is running. [REF] could deadlock for 30 s because the response sat in the same queue as the blocked turn.

### 7.5 Camera tool and vision

Camera-equipped devices expose a tool such as `self.camera.take_photo` with a `question` argument. When called, the device takes a photo, POSTs it to the vision URL from `initialize` (section 8), and returns the vision endpoint's response as the tool result text. [REF]

[REF] treated this tool specially: it parsed the text as the vision JSON response (`{"success":true,"result":"..."}`) and spoke `result` directly. **[NEW]** Simpler and more general: return the text to the LLM like any other tool result and let it phrase the answer.

[VERIFY] the exact tool name(s), arguments and return format in current firmware.

### 7.6 Newer MCP revision (2026-07-28)

[FW] documents a newer revision, advertised in OTA as `protocol.features.mcp_20260728`. Differences:

- Discovery uses `server/discover` with metadata in `params._meta` (keys prefixed `io.modelcontextprotocol/`); the device replies with supported versions and capabilities, including a `me.xiaozhi/vision` extension on camera devices.
- `tools/list` and `tools/call` carry `_meta` with the protocol version.
- Vision configuration is passed **per call** in `params._meta["io.modelcontextprotocol/clientCapabilities"].extensions["me.xiaozhi/vision"]` (`url`, optional `token`), rather than once at `initialize`.
- Results include `resultType: "complete"`, and lists include `ttlMs` and `cacheScope`.
- IDs must be strings or integers within ±(2^53−1).
- New error codes: `-32021` missing required client capability, `-32022` unsupported protocol version.
- A server that doesn't support it gets `-32601` (method not found) for `server/discover` and falls back to 2024-11-05.

**[NEW]** Implement 2024-11-05 first; it's what current devices and [REF] use. Add the newer revision later. [VERIFY] the details against the firmware docs before implementing.

### 7.7 Errors

JSON-RPC error codes the firmware uses [FW]: `-32700` parse error, `-32600` invalid request, `-32601` method not found, `-32602` invalid params (including bad cursor), `-32603` internal error (legacy tool failure).

**[NEW]** Requests initiated by the device (anything with a `method` and an `id`) MUST get a response, at minimum `-32601`. [REF] ignored them, which can leave the device waiting.

---

## 8. Vision HTTP endpoint

Used by camera-equipped devices to ask questions about a photo. [REF] [FW]

### 8.1 Request

```
POST <vision.url>
Authorization: Bearer <vision token>
Device-Id: aa:bb:cc:dd:ee:ff
Client-Id: 6f1b8a4e-2c7d-4b5e-9a10-3c2d1e0f9a8b
Content-Type: multipart/form-data; boundary=...

question = "What is in front of me?"      (text part)
file     = <JPEG bytes>                    (file part)
```

- Multipart field names: `question` and `file`. [REF] (its own API documentation wrongly said `image`). [VERIFY] against firmware.
- [REF] limits: 5 MiB per image; JPEG, PNG, GIF, BMP or WebP, checked by magic bytes.

### 8.2 Response

```json
{ "success": true, "result": "A red mug on a wooden desk." }
{ "success": false, "message": "Invalid or expired token" }
```

HTTP 200 on success; 400 for a bad request, 401 for authentication failures, 500 for model errors. **[NEW]** Write exactly one response. [REF] could write a 500 body followed by a 200 body.

### 8.3 Token

[REF] used an HS256 JWT with claims `device_id`, `iat` and `exp` (1 hour), and required `device_id` to equal the `Device-Id` header. It was signed with the same secret as the admin API key, with a well-known default value.

**[NEW]** Rules:

- Use a dedicated, randomly generated signing key (not shared with any other credential), created on first start and stored with the server's data.
- Bind the token to the device and an expiry; pin the signature algorithm when verifying.
- Re-issue a fresh token when the device reconnects (in MCP `initialize`), so expiry doesn't break long-running devices. [REF] minted one per connection but didn't re-send it on some reconnect paths.
- An opaque random token stored server-side is equally valid and easier to revoke.

### 8.4 Server rules [NEW]

- Don't store photos by default. If storing, use generated file names (never `Device-Id` or client-supplied names) and a retention limit. [REF] saved every photo permanently using the raw Device-Id in the path.
- Rate-limit per device.

---

## 9. Security requirements [NEW]

These are requirements for the new server, mostly derived from defects found in [REF].

1. **Device authentication.** Every WebSocket session MUST present a valid per-device token (5.2), issued only to activated or approved devices (4.6). Unknown devices get an `activation` block at OTA and no WebSocket token until approved.
2. **No shared or default secrets.** All signing keys and tokens (admin sessions, device tokens, vision tokens) MUST be generated with `crypto/rand` on first start and stored in the data directory with mode 0600. The server MUST refuse to start with placeholder values.
3. **Admin authentication.** Admin passwords MUST be hashed with a password KDF (bcrypt or argon2id). Admin sessions MUST be revocable (logout, password change).
4. **Input validation.** Every message field MUST be type-checked; every handler MUST be panic-safe (`recover` in every per-connection goroutine).
5. **Resource limits.** Maximum WebSocket message size, maximum concurrent sessions (globally and per device), HTTP read/write/header timeouts, request body limits, and rate limits on OTA, activation, login and vision.
6. **File system.** No client-supplied value in any file path. Temp files via `os.CreateTemp`. Data files 0600, directories 0700.
7. **Outbound requests.** The server MUST NOT fetch arbitrary URLs supplied by devices or users. Admin-configured provider URLs are trusted; device-supplied ones (e.g. image URLs) are not.
8. **CORS / origin.** The admin API allows only its own origin. The device WebSocket rejects browser origins unless explicitly configured.
9. **Logging.** Never log tokens, API keys, passwords or `Authorization` headers. Transcripts are personal data; make transcript logging configurable and off by default.
10. **No fixed third-party endpoints.** Every provider endpoint MUST be configurable, and the server MUST make no network calls to hosts the operator hasn't configured (no telemetry, no update checks, no hidden defaults).

---

## 10. Speech and LLM pipeline (informative)

Not part of the wire protocol, but it determines latency and behaviour the device sees.

| Stage | Input | Output | Notes |
| --- | --- | --- | --- |
| VAD / end-pointing | 16 kHz PCM | Utterance boundaries | Needed in `auto`/`realtime` modes. Either a local VAD (e.g. Silero-class model) or the ASR provider's streaming end-pointing. [REF] relied entirely on the cloud ASR. |
| ASR (speech-to-text) | 16 kHz PCM stream | Partial and final text | Streaming providers give the lowest latency. |
| LLM | Conversation + tools | Streamed text + tool calls | Stream tokens; split into sentences as they arrive. |
| TTS (text-to-speech) | One sentence | Audio (any format) | Resample to the downlink rate, encode to Opus. Synthesise sentence *n+1* while sentence *n* plays. |

Suggested provider interfaces for the Go implementation:

```go
type ASR interface {
    // Start opens a streaming recognition session for one utterance.
    Start(ctx context.Context, lang string) (ASRStream, error)
}

type ASRStream interface {
    Write(pcm []int16) error            // 16 kHz mono
    Finish() error                      // end of utterance (manual mode)
    Results() <-chan ASRResult          // partial and final results
    Close() error
}

type ASRResult struct {
    Text    string
    Final   bool
    EndOfUtterance bool                 // provider end-pointing (auto mode)
}

type LLM interface {
    Stream(ctx context.Context, req ChatRequest) (<-chan ChatEvent, error)
}

type TTS interface {
    // Synthesize returns mono PCM at the returned sample rate.
    Synthesize(ctx context.Context, text, voice, lang string) (pcm []int16, sampleRate int, err error)
}
```

US-based provider candidates (all with configurable endpoints):

| Stage | Cloud | Local |
| --- | --- | --- |
| ASR | Deepgram, AssemblyAI, OpenAI transcription, AWS Transcribe, Google Speech-to-Text | whisper.cpp |
| LLM / vision | Anthropic Claude, OpenAI, Google Gemini, AWS Bedrock | Ollama |
| TTS | Deepgram Aura, OpenAI TTS, AWS Polly, Google Text-to-Speech, Azure AI Speech | Piper, Kokoro |

---

## 11. MQTT + UDP transport (out of scope, summary only)

The firmware also supports a transport where JSON messages go over MQTT and audio goes over UDP, selected when the OTA response contains an `mqtt` object. [FW] Summary for future reference:

- OTA `mqtt` object: `endpoint`, `client_id`, `username`, `password`, `publish_topic`.
- Client `hello` has `"transport": "udp"`; the server `hello` includes `udp: {server, port, key, nonce}` (hex-encoded AES key and nonce).
- Audio packets are AES-CTR encrypted with a 16-byte header: type (1 byte, 0x01), flags (1), payload length (2, network byte order), SSRC (4), timestamp (4), sequence (4).
- `goodbye` messages end the audio session in either direction.
- [VERIFY] the AES counter construction in the firmware source.

[REF] did not implement it. The firmware docs say the open-source server side doesn't exist yet.

---

## 12. Go implementation notes

### 12.1 Suggested layout

```
cmd/server/            main: config, wiring, graceful shutdown
internal/config/       config loading and validation (refuse placeholder secrets)
internal/store/        devices, agents, tokens (SQLite)
internal/ota/          OTA + activation + firmware handlers
internal/session/      WebSocket session: handshake, read loop, state machine
internal/protocol/     message types, binary framing v1/v2/v3, encode/decode
internal/audio/        Opus encode/decode, resampling, pacing
internal/mcp/          device MCP client (JSON-RPC over the session)
internal/pipeline/     VAD, ASR, LLM, TTS orchestration per turn
internal/providers/    asr/, llm/, tts/ implementations
internal/vision/       vision endpoint
internal/admin/        admin API and UI
```

### 12.2 Message types

```go
// Envelope is decoded first to dispatch on Type.
type Envelope struct {
    Type      string `json:"type"`
    SessionID string `json:"session_id,omitempty"`
}

type AudioParams struct {
    Format        string `json:"format"`         // "opus" (or "pcm" for test clients)
    SampleRate    int    `json:"sample_rate"`
    Channels      int    `json:"channels"`
    FrameDuration int    `json:"frame_duration"` // ms
}

type ClientHello struct {
    Type        string          `json:"type"`
    Version     int             `json:"version"`
    Transport   string          `json:"transport"`
    Features    map[string]any  `json:"features,omitempty"`
    AudioParams *AudioParams    `json:"audio_params,omitempty"`
}

type ServerHello struct {
    Type        string       `json:"type"`      // "hello"
    Transport   string       `json:"transport"` // "websocket"
    SessionID   string       `json:"session_id"`
    AudioParams AudioParams  `json:"audio_params"`
}

type Listen struct {
    Type  string `json:"type"`
    State string `json:"state"`          // start | stop | detect
    Mode  string `json:"mode,omitempty"` // auto | manual | realtime
    Text  string `json:"text,omitempty"`
}

type TTSState struct {
    Type      string `json:"type"`  // "tts"
    SessionID string `json:"session_id"`
    State     string `json:"state"` // start | sentence_start | sentence_end | stop
    Text      string `json:"text,omitempty"`
}

type MCPEnvelope struct {
    Type      string          `json:"type"` // "mcp"
    SessionID string          `json:"session_id,omitempty"`
    Payload   json.RawMessage `json:"payload"`
}
```

Decode the envelope, then decode into the specific type; reject messages whose fields have the wrong JSON types instead of using unchecked type assertions on `map[string]any`.

### 12.3 Concurrency model per session

Use separate goroutines with clear ownership, so a slow LLM call never blocks control messages:

| Goroutine | Owns | Notes |
| --- | --- | --- |
| Reader | The socket's read side | Decodes frames; routes audio to the ASR, control messages to the session controller, MCP responses to the MCP client. Never blocks on downstream work (bounded channels; drop audio if full). |
| Writer | The socket's write side | The only goroutine that writes. Takes JSON and audio from a channel. WebSocket libraries don't allow concurrent writes. |
| Session controller | Turn state | Handles `listen`, `abort`, turn start/end. Cancels the current turn's `context.Context` on abort. |
| Turn worker | One turn | Runs LLM streaming, sentence splitting, TTS; cancelled via context. |
| Audio pacer | Downlink timing | Pulls encoded frames and sends them on a monotonic schedule; stops immediately on cancellation. |

Every goroutine MUST `defer` a recover that logs and ends the session (not the process).

### 12.4 Libraries

- **WebSocket**: `github.com/coder/websocket` or `github.com/gorilla/websocket`. Set a read limit, ping/pong handling and write deadlines.
- **Opus**: a cgo binding to libopus (best quality and performance, needs a C toolchain) or a pure-Go implementation (simpler cross-compilation; check encoder quality and CPU use at 24 kHz/60 ms). Hide it behind a small interface so it can be swapped.
- **Resampling**: a proper polyphase or windowed-sinc resampler. Linear interpolation (as in [REF]) is audibly worse for speech.
- **Storage**: SQLite via `modernc.org/sqlite` (pure Go) or `github.com/mattn/go-sqlite3` (cgo).
- **Passwords**: `golang.org/x/crypto/bcrypt` or `argon2`.
- **JWT** (if used): `github.com/golang-jwt/jwt/v5` with the algorithm pinned.

### 12.5 Testing

- Build a **device simulator** first: a small Go client that performs OTA, connects with the token, sends `hello`, streams an Opus-encoded WAV file at real-time pace, answers MCP `initialize`/`tools/list`/`tools/call`, and records everything the server sends. Use it for integration tests of every sequence in this document.
- Fuzz the message decoders (`go test -fuzz`) with malformed JSON and binary frames.
- Validate downlink pacing with timestamps captured by the simulator.

---

## 13. Open questions to verify on a real device

1. Does the firmware accept an MCP `initialize` sent before the server `hello`, and does it need `notifications/initialized` before answering `tools/list`? (5.5, 7.2)
2. What does the firmware do if the server `hello` announces 16000 Hz downlink instead of 24000 Hz? The firmware docs give both values in different places. (5.4)
3. Does any board send uplink audio at a rate other than 16 kHz, or in stereo? (6.4)
4. Byte order of the v2/v3 binary headers, the meaning of v3 `type` values, and how `websocket.version` relates to the `Protocol-Version` header and hello `version`. (6.4)
5. Does the firmware send `mode` on every `listen start`? (6.2)
6. In `auto` mode, does the device keep uploading audio while the server is speaking? (6.4)
7. Does the firmware send WebSocket pings, and how does it react to server pings and idle closes? (6.6)
8. How does the firmware report MCP tool errors: `isError` with `content[].text`, or a `result.error` field? (7.4)
9. Exact camera tool name, arguments, return format, and the multipart field names and headers it uses when posting to the vision URL. (7.5, 8.1)
10. Does the firmware follow HTTP redirects on the OTA URL, and does it accept a relative `firmware.url`? (4.1, 4.4)
11. Does the firmware send `Authorization` on firmware downloads? Does it verify any checksum? (4.5)
12. Is Device-Id always lowercase colon-separated, and identical across OTA, WebSocket and vision requests? (2)
13. Does the firmware check `session_id` in server messages? (6.1)
14. Behaviour on duplicate `tts stop`, or `tts stop` without a preceding `start`. (6.3)
15. Details of the 2026-07-28 MCP revision, if implementing it. (7.6)

### 13.1 Answers from the Coglet firmware source

Read from the Coglet firmware (`CogletESP/main`, based on xiaozhi-esp32) during implementation. Tagged **[COG]**. These are from source, not yet from a device on the bench.

| # | Answer | Where |
| --- | --- | --- |
| 1 | The firmware handles every non-`hello` JSON message as soon as it arrives, so MCP before the server hello would be processed. The device's MCP server ignores all `notifications/*` and answers `tools/list` without needing `notifications/initialized`. The new server still sends hello first and the notification (standard MCP). | `protocols/websocket_protocol.cc`, `mcp_server.cc` |
| 2 | The device reads `audio_params.sample_rate` and `frame_duration` from the server hello (defaults 24000 and 60) and decodes at that rate. Not yet tried at 16000. | `ParseServerHello`, `protocol.h` |
| 3 | The client hello always says Opus, 16000 Hz, mono. | `GetHelloMessage` |
| 4 | v2/v3 headers are **big-endian** (`htons`/`htonl`). v3 `type` is 0 for audio; the device always sends 0. `websocket.version` from OTA is stored and sent as `Protocol-Version`; the hello `version` mirrors it. Default is 1. | `websocket_protocol.cc` |
| 5 | Yes: `listen start` always carries `mode` (`auto`, `manual` or `realtime`). | `Protocol::SendStartListening` |
| 6 | In `auto` mode the device disables voice processing while speaking, so no uplink audio; in `realtime` mode it keeps streaming. Coglet uses `auto` unless the user enables device AEC (then `realtime`). | `Application::SetDeviceState` |
| 7 | The firmware treats the channel as dead after 120 s with no incoming data. It never closes an idle session itself: "The server and its LLM decide whether and when to close the session." | `Protocol::IsTimeout`, `OnAudioChannelClosed` |
| 8 | A tool that throws gives a JSON-RPC **`error` object with only `message`** (no `code`). Success is `{"content":[{"type":"text","text":...}],"isError":false}`. Request ids must be numbers. | `McpServer::ReplyError`, `ParseMessage` |
| 9 | `self.camera.take_photo` with string `question`. The upload is `multipart/form-data` with fields **`question`** and **`file`** (`camera.jpg`, `image/jpeg`), headers `Device-Id`, `Client-Id`, `Authorization: Bearer <token>` (if a token was given), chunked transfer. Any status other than 200 is a failure; the body is returned verbatim as the tool result. | `boards/common/esp32_camera.cc` |
| 12 | Device-Id is lowercase colon-separated (`%02x:...`) everywhere. | `SystemInfo::GetMacAddress` |
| 13 | The device stores `session_id` from the server hello and echoes it; it doesn't check it on incoming messages. | `websocket_protocol.cc` |
| 14 | `tts stop` while not speaking is ignored. A `tts` message **without `state` dereferences null and crashes the device**, as do `system`/`tts`/`llm` messages whose fields have the wrong type in some paths. The server must always send well-formed messages. | `Application` incoming JSON handler |

Further findings:

- **Activation polling only happens if the OTA `activation` object contains a `challenge`** (even for v1). Without it the device shows the code but never polls. The device makes 10 polls (3 s after a `202`), then repeats the OTA check-in.
- The OTA URL comes from the NVS setting `wifi/ota_url`, falling back to `CONFIG_OTA_URL` (`https://api.tenclass.net/xiaozhi/ota/` in Coglet's committed sdkconfig).
- `server_time.timestamp` is used as a UTC epoch; `timezone_offset` only sets the zone for reminders.
- User-only device tools (`self.reboot`, `self.upgrade_firmware`, `self.screen.snapshot`, ...) are only listed when `tools/list` has `"withUserTools": true`. The server must never request them for the model.
- **Coglet-specific:** `listen` `detect` carries either a wake word (`hello coglet`, `hello esp`) or a **cue** when the device starts a conversation itself: `（有提醒到点了）` ("a reminder is due") and `（跳完舞了）` ("finished dancing"). For a cue no speech follows; the server is expected to speak first. With `CONFIG_SEND_WAKE_WORD_DATA` the device uploads the wake word's Opus audio *before* `detect`, at 65 ms intervals.
- Coglet's `llm` emotion is forwarded to the RP2040, which animates: neutral, happy, sad, angry, crying, loving, embarrassed, surprised, shocked, thinking, winking, cool, relaxed, delicious, kissy, confident, sleepy, silly, confused.
- Coglet's own MCP tools: `self.coglet.shake_head`, `blink`, `move_left_ear`, `move_right_ear`, `move_ears`, `dance` (`style`), and `self.coglet.reminder.{get_time,create,list,cancel,last_due}`.

---

## Appendix A: Differences between the reference server and this spec

| Area | Reference server [REF] | This spec |
| --- | --- | --- |
| WebSocket auth | None | Per-device bearer token required |
| OTA response | No token, hard-coded UTC+8, relative firmware URL that didn't resolve | Token, configurable timezone, absolute firmware URL |
| Activation | Not implemented; unknown devices auto-bound to the onboarding agent | v1 activation code with admin approval |
| Handshake order | MCP `initialize` before server `hello` | Server `hello` first |
| `tts stop` | Could be sent more than once per turn | Exactly once |
| MCP ids | Collided between initialize, list and call | Unique per connection |
| MCP device requests | Ignored | Answered (at least `-32601`) |
| Text message processing | Single goroutine; abort and MCP responses blocked behind LLM turns | Reader never blocks; turns cancellable |
| Crashes | A single malformed message could crash the process | Typed decoding, recover in every goroutine |
| Vision token key | Shared with the admin API key, default value | Dedicated random key |
| Image handling | Device-supplied `format` and URL used unsafely | Validated; no arbitrary URL fetches |
| Downlink resampling | Linear; WAV not resampled | Proper resampler for all TTS output |
| Sentence splitting | Tuned for Chinese punctuation | Language-aware |
