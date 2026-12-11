# Agent Runner

Agent Runner is a local workflow runner for coding agents.

It lets you define multi-step workflows - plan, implement, validate, fix, review, open a PR - and run those steps through the agent CLIs you already use: Claude Code, Codex, Copilot, Cursor, and OpenCode.

The key difference: the workflow lives outside the agent's context window. The agent still reasons, writes code, and fixes problems. Agent Runner owns the sequencing, retries, state, validation loops, and resumption.

https://github.com/user-attachments/assets/e40c22f5-87dc-4158-9cc0-6bf9f6ede0ba

## Quick start

Download the [latest release](https://github.com/lbardelli/agent-runner-upstream/releases) and install the helper CLIs. This example is for Apple silicon Macs; elsewhere, replace `darwin_arm64` with `darwin_amd64`, `linux_amd64` or `linux_arm64`:

```bash
curl -LO https://github.com/lbardelli/agent-runner-upstream/releases/latest/download/agent-runner_darwin_arm64.tar.gz
tar xzf agent-runner_darwin_arm64.tar.gz
sudo mkdir -p /usr/local/bin
sudo mv agent-runner /usr/local/bin/
npm install -g agent-validator @codagent-ai/agent-plugin
```

If you installed Agent Runner from the Codagent Homebrew tap, remove that copy first with `brew uninstall --cask agent-runner`.

Then run `agent-runner`. First launch opens the guided setup and tutorial.

## Why

Coding agents are good at execution. They are less reliable at orchestration.

There is a big difference between asking an agent to run a workflow and having a workflow that runs the agent.

You can write the clearest instruction in the world: implement the task, run tests and linters, review the diff, fix failures, re-review, open the PR, wait for CI, address review comments. The agent may do most of it. But "most" is not a reliable engineering workflow.

Agent Runner flips that around. Instead of the agent calling your workflow code when it happens to remember, Agent Runner tells the agent what to do next. It is a deterministic workflow layer outside the agent's context window.

So you don't have to remember what comes next, or babysit the workflow to make sure each validation loop actually runs. Agent Runner does that for you. It runs those steps automatically and *autonomously*, in sequence.

The agent handles judgment and code. Agent Runner handles order, state, and enforcement.

## Features

- **TUI-first run management**: browse workflow definitions, start runs, inspect run history, and resume interrupted runs.
- **Multiple agent CLIs**: built-in adapters for `claude`, `codex`, `copilot`, `cursor`, and `opencode`.
- **Existing CLI auth**: Agent Runner launches installed CLI tools as subprocesses, so workflows can use your existing subscriptions and local credentials.
- **Agent profiles**: configure canonical `lead`, `crosscheck`, `implementor`, and `tester` roles.
- **Session control**: start fresh agent sessions, resume prior ones, or inherit context across sub-workflows.
- **Workflow control**: retry validation loops, skip fix steps when checks pass, stop loops on success, and fan out over files or tasks.
- **Output capture**: pass test results, validator reports, generated plans, or user input from one step into the next.
- **Step types**: agent, shell, script, UI, loop, group, and sub-workflow steps.
- **State, audit, and run views**: each run writes `state.json` and `audit.log` under `~/.agent-runner/projects/.../runs/<run-id>/`.
- **Built-in workflows**: namespaced workflows for OpenSpec, spec-driven planning, validation, implementation, onboarding, and PR finalization.

## Works with your existing agent CLIs

Agent Runner launches installed CLI tools as subprocesses. If you already use Claude Code, Codex, Copilot, Cursor, or OpenCode, Agent Runner can run workflows through those tools using their existing authentication.

That means workflows can use subscription-backed CLIs and local filesystem/git context instead of requiring every agent step to go through a direct API integration.

## Documentation

The docs are the Markdown files in [`docs/`](docs/).

- [Introduction](docs/introduction.md)
- [Quickstart](docs/quickstart.md)
- [Setup](docs/setup.md)
- [Writing Workflows](docs/writing-workflows.md)
- [Agent Profiles](docs/agent-profiles.md)
- [Sessions And Modes](docs/sessions-and-modes.md)
- [CLI Reference](docs/cli-reference.md)
- [Built-In Workflows](docs/built-in-workflows.md)
- [Run State And Audit](docs/run-state-and-audit.md)
- [Usage And Cost Tracking](docs/usage-and-cost-tracking.md)
- [Troubleshooting](docs/troubleshooting.md)
- [Development Guide](docs/development.md)

## Status

Agent Runner is pre-release. It is ready for serious early users who are comfortable with CLI tools, YAML workflows, and rough edges.

The core value I want feedback on: does moving workflow control outside the agent make your coding-agent work more reliable? If setup, workflow authoring, or the mental model breaks for you, please open an issue.

## License

MIT
