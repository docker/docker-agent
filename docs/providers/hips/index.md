---
title: "HIPS"
description: "Use HIPS models with Docker Agent."
keywords: docker agent, ai agents, model providers, llm, hips, gateway
weight: 266
canonical: https://docs.docker.com/ai/docker-agent/providers/hips/
---

## Overview

[HIPS](https://hips.com) is an AI inference marketplace on a distributed GPU
network. Its OpenAI-compatible API serves open-weight and closed models with one
key. Docker Agent includes HIPS as a built-in provider in its embedded provider
catalog.

Requests contain more than what you type. Docker Agent also sends tool results
to the model, so when an agent reads a file, its contents go to HIPS and to
whoever serves the model, even if you never pasted them into the chat. The
`allow_list` of the `filesystem` toolset limits which files the agent can read;
it does not keep their contents local. See
[security at HIPS](https://hips.com/docs/security) and the
[privacy policy](https://hips.com/legal/privacy) before you work with sensitive
data.

## Setup

1. Create an API key in the [HIPS console](https://console.hips.com/keys).
2. Set the environment variable:

   ```bash
   export HIPS_API_KEY=your-api-key
   ```

## Usage

### Inline Syntax

Prefix a HIPS model ID with `hips/`:

```yaml
agents:
  root:
    model: hips/deepseek-v4.1-flash
    description: Assistant using HIPS
    instruction: You are a helpful assistant.
```

### Named Model

```yaml
models:
  hips_model:
    provider: hips
    model: deepseek-v4.1-flash
    context_window: 1048576

agents:
  root:
    model: hips_model
    description: Assistant using HIPS
    instruction: You are a helpful assistant.
```

When HIPS is selected automatically from available credentials, the default
model is `deepseek-v4.1-flash`.

HIPS is not in Docker Agent's embedded `models.dev` catalog, so Docker Agent
cannot infer a model's context window. Use a named model with an explicit
`context_window` if you need context-usage percentage reporting or automatic
session compaction.

## Available Models

List the models your key can use:

```bash
docker agent models --provider hips
```

The [models page](https://hips.com/models) shows what each one does, its context
window and its price. The list also contains image, audio and other models; an
agent needs a chat model that takes tool calls.

## Images

By default Docker Agent treats HIPS models as text-only and drops image
attachments. For a model that reads images, such as the default one, set
`capabilities` on a named model; see
[Attachment Capability Overrides](../../configuration/models/index.md#attachment-capability-overrides):

```yaml
models:
  hips_vision:
    provider: hips
    model: deepseek-v4.1-flash
    context_window: 1048576
    capabilities:
      image: true
```

## Direct Connection

The URL and key above describe a direct connection. If a Docker Agent models
gateway is configured (`--models-gateway` or `DOCKER_AGENT_MODELS_GATEWAY`),
requests go through that gateway instead. Set `bypass_models_gateway: true` on a
named model to connect with your HIPS key; see
[Gateway Bypass](../../configuration/models/index.md#gateway-bypass).

## How It Works

HIPS is an entry in Docker Agent's built-in provider catalog
(`pkg/model/provider/catalog/providers/hips.json`) that uses the existing OpenAI
implementation:

- **API type:** OpenAI-compatible Chat Completions
- **Base URL:** `https://ai.hips.com/v1`
- **Token variable:** `HIPS_API_KEY`
- **Messages:** adjacent system or user messages are merged, since some models
  take a system message only as the first message

See the [HIPS docs](https://hips.com/docs) for request options.
