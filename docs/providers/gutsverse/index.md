---
title: "Guts Verse"
description: "Use the Guts Verse multi-model API gateway with Docker Agent."
keywords: docker agent, ai agents, model providers, llm, guts verse, gutsverse, gateway
weight: 132
canonical: https://docs.docker.com/ai/docker-agent/providers/gutsverse/
---

## Overview

[Guts Verse](https://gutsverse.com) is an OpenAI-compatible API gateway to
models from several labs, with one key and a prepaid balance. It passes each
request to a third-party provider that runs the model, so that provider also
receives your prompts. See the
[Guts Verse privacy policy](https://gutsverse.com/privacy) before you send
sensitive data. Docker Agent includes Guts Verse as a built-in provider in its
embedded provider catalog.

## Setup

1. Create an API key in the [Guts Verse console](https://gutsverse.com/console).
   Keys start with `sk-guts-`.
2. Set the environment variable:

   ```bash
   export GUTS_API_KEY=your-api-key
   ```

## Usage

### Inline Syntax

Prefix a Guts Verse model ID with `gutsverse/`:

```yaml
agents:
  root:
    model: gutsverse/deepseek-v4.1-flash
    description: Assistant using Guts Verse
    instruction: You are a helpful assistant.
```

### Named Model

```yaml
models:
  gutsverse_model:
    provider: gutsverse
    model: deepseek-v4.1-flash
    context_window: 1000000
    max_tokens: 8192

agents:
  root:
    model: gutsverse_model
    description: Assistant using Guts Verse
    instruction: You are a helpful assistant.
```

Guts Verse is not in Docker Agent's embedded `models.dev` catalog, so Docker
Agent cannot infer a model's context window. Use a named model with an explicit
`context_window` if you need context-usage percentage reporting or automatic
session compaction.

When Guts Verse is selected automatically from available credentials, the
default model is `deepseek-v4.1-flash`.

## Available Models

The model list is public and needs no key:

```bash
curl https://api.gutsverse.com/v1/models
```

Use an `id` from the response unchanged as the `model` value, for example
`deepseek-v4.1-flash` or `glm-5.4`. These fields help you choose:

- `status` is `ok` when the model is available.
- `context_length` is the value for `context_window`.
- `supported_parameters` includes `tools` when the model supports tool calls,
  which agents with toolsets need.
- `input_modalities` includes `image` when the model accepts images.

The list also contains image generation models, which do not work as an agent's
chat model.

## Images

Without a `models.dev` entry, Docker Agent treats Guts Verse models as text-only
and drops image attachments before it sends the request. For a model that accepts
images, set `capabilities` on a named model; see
[Attachment Capability Overrides](../../configuration/models/index.md#attachment-capability-overrides):

```yaml
models:
  gutsverse_vision:
    provider: gutsverse
    model: deepseek-v4.1-flash
    context_window: 1000000
    capabilities:
      image: true
```

## How It Works

Guts Verse is an entry in Docker Agent's built-in provider catalog
(`pkg/model/provider/catalog/providers/gutsverse.json`) that uses the existing OpenAI
implementation:

- **API type:** OpenAI-compatible Chat Completions
- **Base URL:** `https://api.gutsverse.com/v1`
- **Token variable:** `GUTS_API_KEY`

See the [Guts Verse docs](https://gutsverse.com/docs) for request options.

## Example: Code Assistant

```yaml
models:
  gutsverse_coder:
    provider: gutsverse
    model: glm-5.4
    context_window: 1000000

agents:
  coder:
    model: gutsverse_coder
    description: Code assistant using Guts Verse
    instruction: |
      You are an expert programmer.
      Write clean code and follow the conventions of the language.
    toolsets:
      - type: filesystem
      - type: shell
      - type: think
```
