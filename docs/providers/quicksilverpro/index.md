---
title: "QuickSilver Pro"
description: "Use QuickSilver Pro models with Docker Agent."
keywords: docker agent, ai agents, model providers, llm, quicksilver pro, quicksilverpro, gateway
weight: 242
canonical: https://docs.docker.com/ai/docker-agent/providers/quicksilverpro/
---

## Overview

[QuickSilver Pro](https://quicksilverpro.io/?utm_source=docker-agent) is an OpenAI-compatible API gateway
to open-weight and closed models, with one key and a prepaid balance. Most models
run on third-party compute partners, which also receive your requests. Docker
Agent includes QuickSilver Pro as a built-in provider in its embedded provider
catalog.

Requests contain more than what you type. Docker Agent also sends tool results
to the model, so when an agent reads a file, its contents can go to QuickSilver
Pro and its compute partners even if you never pasted them into the chat. The
`allow_list` of the `filesystem` toolset limits which files the agent can read;
it does not keep their contents local. See the
[QuickSilver Pro privacy policy](https://quicksilverpro.io/privacy/) before you
work with sensitive data.

## Setup

1. Create an API key in the [QuickSilver Pro dashboard](https://quicksilverpro.io/dashboard/?utm_source=docker-agent).
2. Set the environment variable:

   ```bash
   export QUICKSILVERPRO_API_KEY=your-api-key
   ```

## Usage

### Inline Syntax

Prefix a QuickSilver Pro model ID with `quicksilverpro/`:

```yaml
agents:
  root:
    model: quicksilverpro/deepseek-v4.1-flash-1214
    description: Assistant using QuickSilver Pro
    instruction: You are a helpful assistant.
```

### Named Model

```yaml
models:
  quicksilverpro_model:
    provider: quicksilverpro
    model: deepseek-v4.1-flash-1214
    context_window: 1048576

agents:
  root:
    model: quicksilverpro_model
    description: Assistant using QuickSilver Pro
    instruction: You are a helpful assistant.
```

QuickSilver Pro is not in Docker Agent's embedded `models.dev` catalog, so
Docker Agent cannot infer a model's context window. Use a named model with an
explicit `context_window` if you need context-usage percentage reporting or
automatic session compaction.

When QuickSilver Pro is selected automatically from available credentials, the
default model is `deepseek-v4.1-flash-1214`.

## Available Models

See [models and prices](https://quicksilverpro.io/pricing/), or query the
`/v1/models` endpoint with your API key:

```bash
curl -H "Authorization: Bearer $QUICKSILVERPRO_API_KEY" https://api.quicksilverpro.io/v1/models
```

Use an `id` from the response unchanged as the `model` value, for example
`deepseek-v4.1-flash-1214`, `glm-5.4` or `gpt-6.2-sol`. `context_length` is the
value for `context_window`. The list also contains image and speech
models; an agent needs a model with `chat.completions` in `supported_apis`.

## Images

Without a `models.dev` entry, Docker Agent treats QuickSilver Pro models as
text-only and drops image attachments before it sends the request. For a model
that accepts images, set `capabilities` on a named model; see
[Attachment Capability Overrides](../../configuration/models/index.md#attachment-capability-overrides):

```yaml
models:
  quicksilverpro_vision:
    provider: quicksilverpro
    model: deepseek-v4.1-flash-1214
    context_window: 1048576
    capabilities:
      image: true
```

## How It Works

QuickSilver Pro is an entry in Docker Agent's built-in provider catalog
(`pkg/model/provider/catalog/providers/quicksilverpro.json`) that uses the
existing OpenAI implementation:

- **API type:** OpenAI-compatible Chat Completions
- **Base URL:** `https://api.quicksilverpro.io/v1`
- **Token variable:** `QUICKSILVERPRO_API_KEY`

See the [QuickSilver Pro docs](https://quicksilverpro.io/docs/?utm_source=docker-agent) for request
options.
