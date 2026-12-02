# little-wisdom

A self-hosted voice assistant server for Xiaozhi-protocol devices, built first for [Coglet](https://github.com/will-cogley/Coglet). It is a clean-room Go implementation of the server side of the protocol. Speech recognition (ASR), the language model (LLM) and text-to-speech (TTS) are pluggable, and the assistant can be extended with [MCP](https://modelcontextprotocol.io) servers.

- **One static binary** (no cgo), an 18 MB `scratch` container image, a Podman Quadlet unit and a Helm chart.
- **Two third-party Go modules**: [`coder/websocket`](https://github.com/coder/websocket) and the pure-Go Opus codec [`tphakala/go-opus`](https://github.com/tphakala/go-opus) (plus its SIMD helper). Everything else is the standard library.
- **Not multi-tenant**, but any number of devices can talk at once (one session per device).

Status: works end to end against the bundled device simulator and real provider HTTP APIs. **Not yet tested with a real Coglet.** [PROTOCOL.md](PROTOCOL.md) is the protocol specification; its section 13.1 lists what was confirmed from the firmware source.

## How it works

```
 Coglet ──POST /xiaozhi/ota/──────────▶ check-in: identity → token (or activation code), time, firmware
        ──WebSocket /xiaozhi/v1/──────▶ hello ⇄ hello, device tools via MCP
          Opus 16 kHz ─▶ VAD ─▶ ASR ─▶ LLM (+ tools) ─▶ sentences ─▶ TTS ─▶ Opus 24 kHz, paced ─▶ speaker
        ──POST /xiaozhi/vision────────▶ camera photo + question → vision model → answer
```

A turn streams: the first sentence is synthesised and playing while the model is still writing the rest. The model can call three kinds of tool in the middle of a reply:

- **Coglet's own tools**: shake head, ears, dance, reminders, volume, camera.
- **Tools from external MCP servers** you configure.
- **The built-in `end_conversation`.**

The reply's leading emoji sets Coglet's facial expression.

## Security, compared with the reference server

The original server this protocol was studied from had several serious problems. This implementation addresses them:

| Problem in the reference | Here |
| --- | --- |
| No WebSocket authentication | Per-device bearer token required; HMAC-bound to MAC + firmware install id, revocable |
| Unknown devices auto-admitted | New devices show a 6-digit activation code; an operator approves it |
| Shared, well-known default secrets | All keys generated with `crypto/rand` on first start, stored 0600; refuses world-readable key files |
| One malformed message could crash the process | Typed decoding, size limits, `recover` in every session goroutine, fuzzed decoders |
| Path traversal via Device-Id / image format | IDs normalised and validated; no client value ever reaches a file path; photos never stored; firmware served through `os.Root` |
| Any web page could open sessions | Browser `Origin` refused by default |
| Abort and tool responses blocked behind the LLM | Reader never blocks; abort stops audio within a frame and sends `tts stop` exactly once |
| Child processes inherit all secrets | stdio MCP servers get a minimal environment (PATH, HOME, LANG, TZ + what you list) |
| Transcripts and keys in logs | Transcript logging off by default; no tokens or keys are logged |

The admin page and API need a bearer token (from `<data_dir>/admin.token`). They use a header rather than a cookie, so there's no CSRF exposure, and they listen on loopback by default.

## Quick start

### 1. Speech and language services

You need an LLM, an ASR and a TTS service. The OpenAI-compatible providers cover most local and cloud options:

| | Local (examples) | Cloud |
| --- | --- | --- |
| LLM (`openai`, `anthropic`) | Ollama, vLLM, LM Studio, llama.cpp | OpenAI, Anthropic Claude, Groq, OpenRouter |
| ASR (`openai`, `deepgram`) | speaches / faster-whisper-server, LocalAI | OpenAI, Groq, Deepgram (streaming) |
| TTS (`openai`, `deepgram`, `piper`) | Kokoro-FastAPI, speaches, Piper | OpenAI, Deepgram Aura |

### 2. Configure

```sh
cp config.example.jsonc config.jsonc
$EDITOR config.jsonc        # set server.public_url and the three providers
little-wisdom check-config -config config.jsonc
```

The config is JSON with comments. `"${VAR}"` in any string is read from the environment, so API keys never need to be in the file. Unknown keys are errors, so typos don't pass silently.

### 3. Run it

**Binary** (from a release, or `make build`):

```sh
./little-wisdom -config config.jsonc
```

**Podman:**

```sh
make image      # or: podman pull ghcr.io/xphyr/little-wisdom:latest
podman run -d --name little-wisdom \
  -p 8000:8000 -p 127.0.0.1:8081:8081 \
  -v ./config.jsonc:/etc/little-wisdom/config.jsonc:ro,Z \
  -v little-wisdom-data:/data:Z \
  --env-file ./secrets.env \
  localhost/little-wisdom:latest
```

In a container, set `"data_dir": "/data"` and `"admin": {"listen": "0.0.0.0:8081"}`. Publish the admin port only on `127.0.0.1`, as above. To run it as a systemd service, see [deploy/podman/little-wisdom.container](deploy/podman/little-wisdom.container) (Quadlet).

**Fully local, with podman kube play:** [deploy/k8s](deploy/k8s/README.md) runs little-wisdom together with [speaches](https://speaches.ai) for speech and [vLLM](https://docs.vllm.ai) for the language model (needs an NVIDIA GPU), using no cloud APIs.

**Kubernetes (Helm):**

```sh
helm install lw oci://ghcr.io/xphyr/charts/little-wisdom \
  --set config.server.public_url=http://192.168.1.50:8000 \
  --set service.type=LoadBalancer \
  --set secretEnv.OPENAI_API_KEY=sk-...
```

See [deploy/helm/little-wisdom/values.yaml](deploy/helm/little-wisdom/values.yaml). The chart runs one replica, non-root, with a read-only root filesystem. Approvals are kept on a PVC, and the admin Service is cluster-internal (`kubectl port-forward`).

### 4. Point Coglet at it and approve it

The device's OTA URL must be `<public_url>/xiaozhi/ota/`, for example `http://192.168.1.50:8000/xiaozhi/ota/`. The firmware reads it from the `ota_url` setting and falls back to the build-time `CONFIG_OTA_URL`. Two ways to set it:

- **Upstream Xiaozhi firmware:** the Wi-Fi setup portal's advanced settings write `ota_url`. *Check whether Coglet's build exposes this.*
- **Rebuild:** set `CONFIG_OTA_URL` in `menuconfig` and flash ([Coglet build docs](https://github.com/will-cogley/Coglet/blob/main/CogletESP/docs/en/developer/build.md)).

On its first check-in, Coglet shows and speaks a 6-digit code. Open the admin page (`http://127.0.0.1:8081/`), paste the token from `little-wisdom admin-token`, and enter the code. Coglet connects on its next poll. To skip approval for devices you own, list their MACs in `devices.allow`.

## Testing without hardware

`devsim` behaves like a Coglet. It checks in, waits for approval, opens a session, exposes a few fake device tools, streams a WAV file as speech, prints everything the server sends, and saves the spoken reply:

```sh
devsim -ota http://192.168.1.50:8000/xiaozhi/ota/ -wav question.wav -out reply.wav
devsim -ota ... -cue "（有提醒到点了）"        # a device-initiated turn, like a Coglet reminder
```

Tests:

```sh
make test        # unit + end-to-end tests (in-process server, scripted providers, real VAD)
make race        # with the race detector
make fuzz        # short fuzzing of the protocol decoders
```

The end-to-end tests in [internal/e2e](internal/e2e) cover:

- activation and spoofing
- authentication failures
- a full voice turn with a device tool call
- the pacing of downlink audio
- abort latency
- device cues and wake words
- malformed and oversized input
- idle and no-hello timeouts

## Extending

**MCP servers.** Add them under `mcp_servers` (stdio or Streamable HTTP). Their tools are offered to the model as `<name>__<tool>`; use `allowed_tools` to expose only some. stdio servers need their command available where the server runs. The `scratch` image has none, so in containers prefer HTTP MCP servers, or build a derived image.

**Providers.** Implement `ASR`, `LLM`, `TTS` or `VAD` from [internal/provider](internal/provider/provider.go) in a new package and register it in `init()`. Then add a blank import in [cmd/little-wisdom/providers.go](cmd/little-wisdom/providers.go). The `type` field in the config selects it, and the rest of that config block is passed to your constructor.

## Releases

Pushing a tag `vX.Y.Z` runs [.github/workflows/release.yml](.github/workflows/release.yml), which publishes:

- binaries for Linux (amd64, arm64, armv7) and macOS, with `SHA256SUMS`, on the GitHub release
- a multi-arch image built with Buildah, at `ghcr.io/xphyr/little-wisdom`
- the Helm chart, attached to the release and pushed to `oci://ghcr.io/xphyr/charts`

[CI](.github/workflows/ci.yml) runs on every push and PR:

- `gofmt` and `go vet`
- race-enabled tests and a short fuzzing pass
- `govulncheck`
- cross-compiles
- `helm lint`
- a podman build and smoke test of the image

## Layout

```
cmd/little-wisdom   server binary          cmd/devsim         device simulator
internal/app        wiring                 internal/session   WebSocket session, turn pipeline, pacing
internal/protocol   messages, framing      internal/mcp       device MCP client, external MCP client
internal/devices    admission, approval    internal/auth      tokens and keys
internal/ota        OTA, activation, fw    internal/vision    camera endpoint
internal/admin      operator API + page    internal/audio     PCM, WAV, resampler, Opus
internal/provider   interfaces + asr/ llm/ tts/ vad/ implementations
deploy/             Helm chart, Podman Quadlet, kube play stack (k8s/)
```

## License

[Apache License 2.0](LICENSE).
