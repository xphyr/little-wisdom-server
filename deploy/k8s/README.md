# Fully local stack with `podman kube play`

These files run little-wisdom with local speech and language models, with no cloud APIs:

| File | Pod | What it does |
|---|---|---|
| `little-wisdom.yaml` | `little-wisdom` | The server Coglet devices connect to. Published on host port 8000; admin page on `127.0.0.1:8081`. |
| `speaches.yaml` | `speaches` | Speech-to-text (faster-whisper) and text-to-speech (Kokoro). CPU by default. |
| `vllm.yaml` | `vllm` | The language model (Qwen3-8B). Needs an NVIDIA GPU. |

The pods find each other by name (`http://speaches:8000`, `http://vllm:8000`) on a shared podman network. Only little-wisdom is published on the host.

## Before you start

1. **Set `public_url`** in `little-wisdom.yaml` to this host's LAN address as devices see it, for example `http://192.168.1.10:8000`. Devices can't connect without it.
2. **GPU for vLLM.** Install the NVIDIA Container Toolkit, then generate the CDI spec that podman uses to pass the GPU in:

   ```sh
   sudo nvidia-ctk cdi generate --output=/etc/cdi/nvidia.yaml
   nvidia-ctk cdi list        # should show nvidia.com/gpu=all
   ```

   Qwen3-8B needs about 20 GB of VRAM. For a smaller card, change `--model` in `vllm.yaml` and `"model"` in the little-wisdom config together.

## Run

```sh
podman network create little-wisdom
podman kube play --network little-wisdom deploy/k8s/vllm.yaml deploy/k8s/speaches.yaml deploy/k8s/little-wisdom.yaml
```

The first start downloads several GB of model weights into the `vllm-hf-cache` and `speaches-hf-cache` volumes, so it takes a while. Later starts reuse them. To watch progress:

```sh
podman logs -f vllm-vllm
podman logs -f speaches-speaches
podman logs -f little-wisdom-server
```

## Connect a device

Set the Coglet's OTA URL to `<public_url>/xiaozhi/ota/`. The device then shows a six-digit activation code. Approve it on the admin page at <http://127.0.0.1:8081>, logging in with this token:

```sh
podman exec little-wisdom-server little-wisdom admin-token
```

## Change the configuration

The little-wisdom config is the ConfigMap at the top of `little-wisdom.yaml`. See [config.example.jsonc](../../config.example.jsonc) for every option. Edit it, then replace the pod:

```sh
podman kube play --replace --network little-wisdom deploy/k8s/little-wisdom.yaml
```

To use a hosted provider for one part (for example Anthropic for the LLM, keeping speech local):

1. Leave out `vllm.yaml`.
2. Change the `"llm"` block in the config.
3. Put the API key in a Secret, add it to `little-wisdom.yaml`, and load it into the container with `envFrom`.

## speaches on a stable release

`speaches.yaml` pins `ghcr.io/speaches-ai/speaches:0.9.0-rc.3-cpu`. That release candidate is the first version that downloads models at startup (`PRELOAD_MODELS`). The `latest-*` tags still point at older builds without it.

Older versions don't download a model on first use. A request for a model that hasn't been downloaded returns 404, so the device hears nothing.

To use the stable release instead:

1. In `speaches.yaml`, set the image to `ghcr.io/speaches-ai/speaches:0.8.3-cpu`, or `0.8.3-cuda-12.6.3` for a GPU. Remove the `PRELOAD_MODELS` variable, because 0.8.3 ignores it.
2. Play the files as usual. Once speaches is up, download the two models once:

   ```sh
   podman exec speaches-speaches curl -fsS -X POST http://localhost:8000/v1/models/Systran/faster-distil-whisper-small.en
   podman exec speaches-speaches curl -fsS -X POST http://localhost:8000/v1/models/speaches-ai/Kokoro-82M-v1.0-ONNX
   ```

   Each command prints `Model '...' downloaded` when it finishes.
3. To check what's installed, run `podman exec speaches-speaches curl -fsS http://localhost:8000/v1/models`.

The models are saved in the `speaches-hf-cache` volume, so you only do this once per volume. Repeat it if you delete the volume or change a model in the little-wisdom config.

## Stop and clean up

```sh
podman kube down deploy/k8s/little-wisdom.yaml deploy/k8s/speaches.yaml deploy/k8s/vllm.yaml
```

The volumes are kept: device approvals and keys in `little-wisdom-data`, and the model caches. To delete them too, run `podman volume rm little-wisdom-data speaches-hf-cache vllm-hf-cache`.

## Run at boot (Quadlet)

Podman can run kube files as systemd services. The `.kube` units below assume the YAML files are in `~/.config/little-wisdom/`. Put each unit in `~/.config/containers/systemd/`, along with the network unit:

```ini
# little-wisdom.network
[Network]
NetworkName=little-wisdom
```

```ini
# little-wisdom-stack.kube   (copy and change Yaml= for vllm.yaml and speaches.yaml)
[Kube]
Yaml=%h/.config/little-wisdom/little-wisdom.yaml
Network=little-wisdom.network

[Install]
WantedBy=default.target
```

Then run `systemctl --user daemon-reload`, start the units, and `loginctl enable-linger $USER` so they keep running after you log out.

## Kubernetes

These files are written for podman, but they are close to plain Kubernetes. Each pod has a matching Service, so the pod-name addresses also work in a cluster. Two things differ:

- In a cluster, change the GPU limit `nvidia.com/gpu=all: 1` to `nvidia.com/gpu: 1`.
- `hostPort` and `hostIP` behave differently.

To run little-wisdom itself in a cluster, use the Helm chart in [../helm/little-wisdom](../helm/little-wisdom).
