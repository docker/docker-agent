---
title: "Atlara"
description: "Use Atlara models with Docker Agent."
keywords: docker agent, ai agents, model providers, llm, atlara
weight: 24
canonical: https://docs.docker.com/ai/docker-agent/providers/atlara/
---

## Overview

[Atlara](https://atlara.ai) is a local-first, OpenAI-compatible AI API. The
Atlara desktop app runs open models on your own computer, and
`https://api.atlara.ai/v1` serves open and proprietary models in the cloud with
one API key. Docker Agent includes Atlara as a built-in provider in its
embedded provider catalog.

## Setup

1. Sign up at [cloud.atlara.ai](https://cloud.atlara.ai) and create an API key
   in the dashboard. The API reference is at
   [cloud.atlara.ai/docs](https://cloud.atlara.ai/docs).
2. Set the environment variable:

   ```bash
   export ATLARA_API_KEY=your-api-key
   ```

## Usage

### Inline Syntax

Prefix an Atlara model ID with `atlara/`:

```yaml
agents:
  root:
    model: atlara/DeepSeek-V4.1-Flash
    description: Assistant using Atlara
    instruction: You are a helpful assistant.
```

Docker Agent splits the inline reference at the first slash, so everything
after `atlara/` is passed to Atlara unchanged, including IDs that contain a
slash themselves (`atlara/deepseek/deepseek-v4-flash`).

### Named Model

```yaml
models:
  atlara_model:
    provider: atlara
    model: DeepSeek-V4.1-Flash
    max_tokens: 8192

agents:
  root:
    model: atlara_model
    description: Assistant using Atlara
    instruction: You are a helpful assistant.
```

When Atlara is selected automatically from available credentials, the default
model is `DeepSeek-V4.1-Flash`. Model IDs are passed through as supplied.

## Available Models

List the model IDs before choosing another model:

```bash
curl https://api.atlara.ai/v1/models \
  -H "Authorization: Bearer $ATLARA_API_KEY"
```

Use an ID from the response unchanged as the `model` value. The list also
includes some image, embedding and audio models; use a chat model with Docker
Agent.

Atlara is absent from Docker Agent's embedded models.dev catalog. Docker Agent
does not import pricing, context limits or attachment capabilities for Atlara
models. Attachment detection falls back to text-only, so image and PDF
attachments are dropped, with a warning logged once per model. If the model you
chose accepts images, set `models.<name>.capabilities`; see
[Attachment Capability Overrides](../../configuration/models/index.md#attachment-capability-overrides):

```yaml
models:
  atlara_vision:
    provider: atlara
    model: gemini-3.1-pro-preview
    capabilities:
      image: true
```

## How It Works

Atlara is an entry in Docker Agent's built-in provider catalog
(`pkg/model/provider/catalog/providers/atlara.json`) that uses the existing
OpenAI implementation:

- **API type:** OpenAI-compatible Chat Completions (`openai_chatcompletions`)
- **Base URL:** `https://api.atlara.ai/v1`
- **Token variable:** `ATLARA_API_KEY`

## Example: Code Assistant

```yaml
agents:
  coder:
    model: atlara/DeepSeek-V4.1-Flash
    description: Code assistant using Atlara
    instruction: |
      You are an expert programmer.
      Write clean code and follow language best practices.
    toolsets:
      - type: filesystem
      - type: shell
      - type: think
```
