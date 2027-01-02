---
title: "Saetta AI"
description: "Use Saetta Arc with Docker Agent."
keywords: docker agent, ai agents, model providers, llm, saetta ai, saetta arc
weight: 243
canonical: https://docs.docker.com/ai/docker-agent/providers/saetta/
---

## Overview

[Saetta AI](https://saettaai.com) is a hosted, OpenAI-compatible API for one
model, Saetta Arc. The model takes text and images and supports tool calls.
Docker Agent includes Saetta AI as a built-in provider in its embedded provider
catalog.

Requests contain more than what you type. Docker Agent also sends tool results
to the model, so when an agent reads a file, its contents go to Saetta AI even
if you never pasted them into the chat. The `allow_list` of the `filesystem`
toolset limits which files the agent can read; it does not keep their contents
local. See the [Saetta AI privacy policy](https://saettaai.com/privacy.html)
before you work with sensitive data.

## Setup

1. Create an API key on your Saetta AI account page. Keys come with every paid
   plan and are for your own work.
2. Set the environment variable:

   ```bash
   export SAETTA_API_KEY=your-api-key
   ```

## Usage

### Inline Syntax

```yaml
agents:
  root:
    model: saetta/saetta-ai
    description: Assistant using Saetta AI
    instruction: You are a helpful assistant.
```

### Named Model

```yaml
models:
  saetta_model:
    provider: saetta
    model: saetta-ai
    context_window: 220000
    capabilities:
      image: true
    bypass_models_gateway: true # connect directly with SAETTA_API_KEY

agents:
  root:
    model: saetta_model
    description: Assistant using Saetta AI
    instruction: You are a helpful assistant.
```

Saetta AI is not in Docker Agent's embedded `models.dev` catalog, so Docker Agent
cannot infer these values:

- **Context window:** set `context_window: 220000` on a named model if you need
  context-usage percentage reporting or automatic session compaction.
- **Images:** without `capabilities: {image: true}`, Docker Agent treats the
  model as text-only and drops image attachments. See
  [Attachment Capability Overrides](../../configuration/models/index.md#attachment-capability-overrides).

The URL and the key on this page describe a direct connection. When a models
gateway is configured (`--models-gateway` or `DOCKER_AGENT_MODELS_GATEWAY`),
requests go through that gateway instead, also with the inline syntax. Set
`bypass_models_gateway: true` on a named model, as above, to connect directly.
See [Gateway Bypass](../../configuration/models/index.md#gateway-bypass).

When Saetta AI is selected automatically from available credentials, the default
model is `saetta-ai`.

## Available Models

There is one model, `saetta-ai`. To check your key, query the models endpoint:

```bash
curl -H "Authorization: Bearer $SAETTA_API_KEY" https://saettaai.com/api/v1/models
```

Docker Agent's default output budget of 32,000 tokens fits this model.

## How It Works

Saetta AI is an entry in Docker Agent's built-in provider catalog
(`pkg/model/provider/catalog/providers/saetta.json`) that uses the existing OpenAI
implementation:

- **API type:** OpenAI-compatible Chat Completions
- **Base URL:** `https://saettaai.com/api/v1`
- **Token variable:** `SAETTA_API_KEY`

See the [Saetta AI API docs](https://saettaai.com/ai-docs.html) for request
options.
