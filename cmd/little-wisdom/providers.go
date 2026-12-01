package main

// Built-in providers. To add one, implement the interface from
// internal/provider in a new package, register it in that package's init
// function, and add a blank import here.
import (
	_ "little-wisdom-server/internal/provider/asr/deepgram"
	_ "little-wisdom-server/internal/provider/asr/openai"
	_ "little-wisdom-server/internal/provider/llm/anthropic"
	_ "little-wisdom-server/internal/provider/llm/openai"
	_ "little-wisdom-server/internal/provider/tts/deepgram"
	_ "little-wisdom-server/internal/provider/tts/openai"
	_ "little-wisdom-server/internal/provider/tts/piper"
	_ "little-wisdom-server/internal/provider/vad/energy"
)
