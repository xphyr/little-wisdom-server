# Xiaozhi device protocol spec

A server-side specification of the protocol used by Xiaozhi-compatible voice devices (ESP32 firmware and compatible clients), written as the starting point for a new, English-first Go server built around US-based speech and LLM services.

- [PROTOCOL.md](PROTOCOL.md): the specification.

## Sources

The spec was compiled from two sources, and every rule is tagged with which one it comes from:

- **The device firmware's protocol documentation** (the open-source ESP32 firmware, MIT licensed). The firmware is the client, so it's the authority on what devices send and accept.
- **Observed behaviour of an existing open-source server** that works with current devices. This was used as evidence of what devices tolerate; no code was copied from it. That server's license adds conditions to Apache 2.0, so the new implementation should be written from this spec, not from its source.

Where the two disagree or are silent, the spec marks the point **[VERIFY]**. Section 13 of PROTOCOL.md lists everything to check against a real device before relying on it.

## Status

Draft 0.1. Not yet validated against hardware.
