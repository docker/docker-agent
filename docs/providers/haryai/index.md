---
title: "HaryAI"
description: "Use HaryAI's prepaid multi-model gateway with Docker Agent."
keywords: docker agent, ai agents, model providers, llm, haryai
weight: 133
canonical: https://docs.docker.com/ai/docker-agent/providers/haryai/
---

## Overview

[HaryAI](https://haryai.com/en) is a third-party, prepaid gateway with an
OpenAI-compatible API for models from several vendors. It forwards each request
to the provider that serves the selected model, so that provider also receives
your prompts. See the [HaryAI privacy policy](https://haryai.com/en/legal/privacy)
before you send sensitive data. Docker Agent includes HaryAI as a built-in
provider in its embedded provider catalog.

## Setup

1. Create an account and an API key in the
   [HaryAI dashboard](https://haryai.com/en/dashboard).
2. Set the environment variable:

   ```bash
   export HARYAI_API_KEY=your-api-key
   ```

## Usage

### Inline Syntax

Prefix a HaryAI model ID with `haryai/`:

```yaml
agents:
  root:
    model: haryai/deepseek-flash
    description: Assistant using HaryAI
    instruction: You are a helpful assistant.
```

### Named Model

```yaml
models:
  haryai_model:
    provider: haryai
    model: deepseek-flash
    context_window: 1048576
    max_tokens: 8192
    capabilities:
      image: true

agents:
  root:
    model: haryai_model
    description: Assistant using HaryAI
    instruction: You are a helpful assistant.
```

HaryAI is not in the `models.dev` catalog, so Docker Agent cannot infer the
model's context window. Use a named model with an explicit `context_window` if
you need context-usage percentage reporting or automatic session compaction.
The model list reports each model's limit as `contextTokens`.

For the same reason, Docker Agent treats HaryAI models as text-only and strips
image attachments before it sends the request. `deepseek-flash` accepts images:
to use them, use a named model with `capabilities.image: true`, as above. The
inline syntax can't set it.

When HaryAI is selected automatically from available credentials, the default
model is `deepseek-flash`. Model IDs are passed through as supplied.

## Available Models

The model list needs your key:

```bash
curl https://api.haryai.com/v1/models -H "Authorization: Bearer $HARYAI_API_KEY"
```

It also contains image, video and audio models. Pick one whose `model_type` is
`text` for an agent. Prices are on [haryai.com/en/pricing](https://haryai.com/en/pricing).

## How It Works

HaryAI is an entry in Docker Agent's built-in provider catalog
(`pkg/model/provider/catalog/providers/haryai.json`) that uses the existing OpenAI
implementation:

- **API type:** OpenAI-compatible Chat Completions
- **Base URL:** `https://api.haryai.com/v1`
- **Token variable:** `HARYAI_API_KEY`

See the [HaryAI API docs](https://haryai.com/en/docs/api) for request options.
