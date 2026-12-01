# Docker Agent

Build, run, and share AI agents defined in YAML. Start with a single assistant or build a team of agents that delegate tasks to one another.

![Docker Agent running in a terminal](docs/demo.gif)

## Quick start

### 1. Install Docker Agent

- **Docker Desktop 4.63 or later** includes the plugin. Run `docker agent` in your terminal.
- **Homebrew** users can run `brew install docker-agent`.
- **Standalone binaries** are available from [GitHub Releases](https://github.com/docker/docker-agent/releases).

With Homebrew or a standalone binary, use `docker-agent` in the commands below. To use the `docker agent` form, symlink the binary to `~/.docker/cli-plugins/docker-agent`.

### 2. Set up a model

For example, to use OpenAI, set your API key in your shell:

```sh
export OPENAI_API_KEY=sk-...
```

For other providers or local models with Docker Model Runner, see [Set Up a Model](https://docker.github.io/docker-agent/getting-started/set-up-a-model).

### 3. Run an agent

Launch the default agent in the interactive terminal UI:

```sh
docker agent run
```

To configure your own assistant, save this example as `agent.yaml`. It uses OpenAI and adds web search through the DuckDuckGo MCP server, which runs in a container and requires Docker Desktop.

```yaml
agents:
  root:
    model: openai/gpt-5-mini
    description: A helpful AI assistant
    instruction: Help users with their questions. Be accurate and concise.
    toolsets:
      - type: mcp
        ref: docker:duckduckgo
```

```sh
docker agent run agent.yaml
```

Use `docker agent new` to generate a config interactively, or `docker agent run myorg/agent:tag` to run an agent from an OCI registry. Browse the [example configurations](examples/README.md) for more ideas.

## What you can build

- **Agent teams** that delegate tasks to specialized agents.
- **Tool-using assistants** with built-in tools for thinking, tracking tasks, and remembering information, plus local, remote, or containerized [MCP servers](https://modelcontextprotocol.io/).
- **Agents that search your data** using retrieval-augmented generation (RAG) with BM25, embeddings, hybrid search, and reranking.
- **Cloud or local agents** using providers such as OpenAI, Anthropic, Gemini, AWS Bedrock, Mistral, xAI, and [Docker Model Runner](https://docs.docker.com/ai/model-runner/).

Keep agent definitions in version control, or package and share them through an OCI registry.

## Documentation

**[Full documentation](https://docker.github.io/docker-agent/)**

- [Installation](https://docker.github.io/docker-agent/getting-started/installation) · [Set Up a Model](https://docker.github.io/docker-agent/getting-started/set-up-a-model) · [Quick Start](https://docker.github.io/docker-agent/getting-started/quickstart)
- [Agents](https://docker.github.io/docker-agent/concepts/agents) · [Models](https://docker.github.io/docker-agent/concepts/models) · [Tools](https://docker.github.io/docker-agent/concepts/tools) · [Multi-Agent](https://docker.github.io/docker-agent/concepts/multi-agent)
- [Configuration Reference](https://docker.github.io/docker-agent/configuration/overview)
- [TUI](https://docker.github.io/docker-agent/features/tui) · [CLI](https://docker.github.io/docker-agent/features/cli) · [MCP Mode](https://docker.github.io/docker-agent/features/mcp-mode) · [RAG](https://docker.github.io/docker-agent/tools/rag)
- [Model Providers](https://docker.github.io/docker-agent/providers/overview) · [Docker Model Runner](https://docker.github.io/docker-agent/providers/dmr)

## Contributing

Read the [Contributing guide](https://docker.github.io/docker-agent/community/contributing) to get started. We use `docker-agent` to build `docker-agent`:

```sh
docker agent run ./golang_developer.yaml
```

## Telemetry

We collect anonymous usage data to improve the tool. See [the telemetry documentation](https://docker.github.io/docker-agent/configuration/telemetry).

## Community

[Docker Community Slack](https://dockr.ly/comm-slack) · [#docker-agent channel](https://dockercommunity.slack.com/archives/C09DASHHRU4)

Explore [community projects, videos, and articles](docs/community/resources/index.md) about Docker Agent.
