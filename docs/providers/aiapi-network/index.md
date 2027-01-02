---
title: "AI API (aiapi.network)"
description: "Use AI API (aiapi.network) models with Docker Agent."
keywords: docker agent, ai agents, model providers, llm, ai api, aiapi.network
weight: 265
canonical: https://docs.docker.com/ai/docker-agent/providers/aiapi-network/
---

## Overview

[AI API (aiapi.network)](https://aiapi.network) is a hosted API that serves
models from several labs through an OpenAI-compatible endpoint, with prepaid
credit and optional monthly limits on each key or sub-key. Requests are run by
independent AI providers, which also receive your prompts. See the
[privacy policy](https://aiapi.network/privacy) before you send sensitive data.
Docker Agent includes AI API as a built-in provider in its embedded provider
catalog.

## Setup

1. Create an API key on the [API keys page](https://aiapi.network/keys) and add
   credit to the account.
2. Set the environment variable:

   ```bash
   export AI_API_KEY=your-api-key
   ```

Docker Agent never selects this provider automatically. `AI_API_KEY` is a
generic name that may hold a key for another service, so name the provider in
your agent file or with `--model aiapi-network/<model>`.

## Usage

### Inline Syntax

Prefix a model ID with `aiapi-network/`:

```yaml
agents:
  root:
    model: aiapi-network/deepseek-v4.1-flash
    description: Assistant using AI API (aiapi.network)
    instruction: You are a helpful assistant.
```

### Named Model

```yaml
models:
  aiapi_network_model:
    provider: aiapi-network
    model: deepseek-v4.1-flash
    context_window: 1048576
    max_tokens: 8192
    capabilities:
      image: true

agents:
  root:
    model: aiapi_network_model
    description: Assistant using AI API (aiapi.network)
    instruction: You are a helpful assistant.
```

AI API is not in the [models.dev](https://models.dev/) catalog, so Docker Agent
does not know a model's context window, image support or price. Use a named
model to declare them:

- `context_window` enables context-usage reporting and automatic compaction.
- `capabilities` keeps image attachments. Without it, Docker Agent treats the
  model as text-only and drops them.
- `cost` enables cost tracking. See [Cost Tracking](#cost-tracking).

Set `max_tokens` as well. Before a request starts, AI API sets aside the most it
could cost, and returns the difference when it ends.

## Available Models

List the models your key can use as agents:

```bash
curl -s https://api.aiapi.network/v1/models \
  -H "Authorization: Bearer $AI_API_KEY" \
  | jq -r '.data[] | select(.type == "text") | .id'
```

The full response also has image, video, audio and embedding models. Each text
model has its `context_length`, and `features` contains `tools` when the model
supports tool calls. Agents with toolsets need such a model.

## Cost Tracking

Without a `cost` block, Docker Agent records each call at $0, and the calls do
not count towards a [`max_cost` budget](../../configuration/budget/index.md#unpriced-models-do-not-count-towards-max_cost).
To track spend, copy the current prices from the model's `price_usd` in the
model list into the [`cost` block](../../configuration/models/index.md#custom-token-pricing):

| `cost` field  | `price_usd` field     |
| ------------- | --------------------- |
| `input`       | `input_per_1m`        |
| `output`      | `output_per_1m`       |
| `cache_read`  | `cached_input_per_1m` |
| `cache_write` | `cache_write_per_1m`  |

This covers chat completions only. A `cost` block on an embedding model has no
effect: Docker Agent takes embedding prices only from models.dev, so AI API
embeddings in a [RAG toolset](#embeddings) are recorded at $0 and `max_cost`
does not limit them.

Prices can change, so the result is an estimate. A monthly limit on the key
works independently of Docker Agent and also covers embeddings.

## Embeddings

Embedding models work in a [RAG toolset](../../tools/rag/index.md). Set
`vector_dimensions` to the size of the vectors the model returns, 3072 for
`text-embedding-3-large`:

```yaml
rag:
  my_docs:
    docs: [./documents]
    strategies:
      - type: chunked-embeddings
        embedding_model: aiapi-network/text-embedding-3-large
        database: ./docs.db
        vector_dimensions: 3072
```

## How It Works

AI API is an entry in Docker Agent's built-in provider catalog
(`pkg/model/provider/catalog/providers/aiapi-network.json`) that uses the
existing OpenAI implementation:

- **API type:** OpenAI-compatible Chat Completions (`openai_chatcompletions`)
- **Base URL:** `https://api.aiapi.network/v1`
- **Token variable:** `AI_API_KEY`

When a Docker Agent models gateway is configured, requests go through that
gateway instead. Set `bypass_models_gateway: true` on a named model to call AI
API directly. See
[Gateway Bypass](../../configuration/models/index.md#gateway-bypass).

See the [AI API docs](https://docs.aiapi.network) for request options and limits.
