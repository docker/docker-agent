---
title: "OakLM"
description: "Use OakLM models with Docker Agent."
keywords: docker agent, ai agents, model providers, llm, oaklm, deepseek, glm, kimi
weight: 265
canonical: https://docs.docker.com/ai/docker-agent/providers/oaklm/
---

## Overview

[OakLM](https://oaklm.com) is an OpenAI-compatible inference API for models
such as DeepSeek, GLM, Kimi, Gemini, Qwen, MiniMax, Grok and Mistral. It passes
each request to a company that runs the model, so that company also receives
your prompts. See [OakLM's privacy policy](https://oaklm.com/privacy) before you
send sensitive data. Docker Agent includes OakLM as a built-in provider in its
embedded provider catalog.

## Setup

1. Add credit or a plan on [OakLM](https://oaklm.com/pricing), then create a key under **API keys** in the console.
2. Set the environment variable:

   ```bash
   export OAKLM_API_KEY=your-oaklm-api-key
   ```

## Usage

### Inline Syntax

```yaml
agents:
  root:
    model: oaklm/deepseek-v4.1-flash-1214
    description: Assistant using OakLM
    instruction: You are a helpful assistant.
```

### Named Model

```yaml
models:
  oaklm_model:
    provider: oaklm
    model: deepseek-v4.1-flash-1214
    context_window: 1000000
    max_tokens: 16384
    capabilities:
      image: true # this model reads images
    bypass_models_gateway: true # connect directly with OAKLM_API_KEY

agents:
  root:
    model: oaklm_model
    description: Assistant using OakLM
    instruction: You are a helpful assistant.
```

The URL and the key on this page describe a direct connection. When a Docker
Agent models gateway is configured (`--models-gateway` or
`DOCKER_AGENT_MODELS_GATEWAY`), the built-in alias routes through that gateway
instead, also with the inline syntax. Set `bypass_models_gateway: true` on a
named model, as above, to connect directly with your OakLM key. See
[Gateway Bypass](../../configuration/models/index.md#gateway-bypass).

Because OakLM is not in the `models.dev` catalog yet, Docker Agent cannot infer
a model's context window automatically. Use a named model with an explicit
`context_window` (rather than the inline `oaklm/<model>` reference) if you need
context-usage percentage reporting or automatic session compaction.

When OakLM is selected automatically from available credentials, the default
model is `deepseek-v4.1-flash-1214`.

## Available Models

List the models that your key can use, with context lengths and prices:

```bash
curl https://api.oaklm.com/v1/models \
  -H "Authorization: Bearer $OAKLM_API_KEY"
```

Use an ID from the response unchanged as the `model` value, for example
`deepseek-v4.1-flash-1214`, `glm-5.4` or `kimi-k3.2-flash`. The
[model page](https://oaklm.com/models) lists all of them.

Docker Agent does not import context limits or attachment capabilities for
OakLM models. By default it treats them as text-only and drops attachments, with
a warning logged once per model. Most OakLM models read images. The
[OakLM docs](https://oaklm.com/docs) name the ones that do not, and the model list
above shows it under `input_modalities`. For a model that reads images, set `capabilities: {image: true}` on the named model, as above, to
keep image attachments. Leave `pdf` off, because the API does not accept PDF
files. See
[Attachment Capability Overrides](../../configuration/models/index.md#attachment-capability-overrides).

## How It Works

OakLM is an entry in Docker Agent's built-in provider catalog
(`pkg/model/provider/catalog/providers/oaklm.json`) that uses the existing OpenAI
implementation:

- **API type:** OpenAI-compatible Chat Completions
- **Base URL:** `https://api.oaklm.com/v1`
- **Token variable:** `OAKLM_API_KEY`

OakLM lowers a `max_tokens` value above the limit of a model to that limit. See
the [OakLM docs](https://oaklm.com/docs) for the supported settings.

## Example: Code Assistant

```yaml
agents:
  coder:
    model: oaklm/deepseek-v4.1-flash-1214
    description: Code assistant using OakLM
    instruction: |
      You are an expert programmer.
      Write clean code and follow the conventions of the language.
    toolsets:
      - type: filesystem
      - type: shell
      - type: think
```
