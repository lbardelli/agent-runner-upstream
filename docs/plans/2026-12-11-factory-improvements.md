---
title: "Agent Runner v0.7.0 plan"
group: Development
order: 100
description: One milestone, seven tasks, with the Agent Runner improvements Bardelli Factory needs.
contract_manifest: none
---

# Agent Runner v0.7.0 plan

**Goal:** Bardelli Factory runs don't leave agents behind or hang, can be approved from outside the run screen, and say clearly why they failed.

**Milestone:** v0.7.0. **Status:** not started.

| # | Task | Repository | Size | Needs |
| --- | --- | --- | --- | --- |
| 1 | Stop everything on exit | agent-runner | M | — |
| 2 | Time limits on steps | agent-runner | M | 1 |
| 3 | Exit when a run ends | agent-runner | S | — |
| 4 | Approvals from outside the run screen | agent-runner | L | — |
| 5 | Clear failure causes | agent-runner | M | 2 |
| 6 | Release v0.7.0 | agent-runner | S | 1–5 |
| 7 | Move the Factory to v0.7.0 | bardellifactory | L | 6 and the MVP sign-off ([#25](https://github.com/lbardelli/bardellifactory/issues/25)) |

Each task is one pull request, with tests and its OpenSpec change. v0.7.0 replaces the unpublished v0.6.1, whose fixes (#12, #13) are already on `main`.

## Task 1: Stop everything on exit

Quitting, Ctrl-C, SIGTERM or closing the terminal stops the running step: agent, script or shell command. The run stays resumable.

- **Commands become stoppable.** Run non-interactive script and shell steps in their own session (`Setsid`) through a new optional `CommandRunner` interface, so the existing `ProcessRunner` fakes don't change. Files: `internal/exec/`, `internal/liverun/process_runner.go`, `cmd/agent-runner/main.go`.
- **Every exit path cleans up.** In `runLiveTUIWithResult` (`cmd/agent-runner/main.go:1235`), handle SIGTERM, SIGINT and SIGHUP, and stop the run whenever the screen closes, including on an error.
- **Grace before SIGKILL:** 10 seconds for commands, because the Factory's `ro-agent.sh` needs 5 to stop its own agent. Agents keep 3. Raise the total quit limit from 10 to 20 seconds.
- **Update the docs:** the quit prompt and the `live-run-view` spec currently say scripts keep running.

**Behavior change (confirmed):** script and shell steps lose terminal access. One that asks for a password must use `mode: interactive`.

**Done when:**
- [ ] Each of the four exits leaves no process behind, for agent, script and shell steps
- [ ] The run resumes afterwards
- [ ] A step that finishes normally can still leave a background process running

## Task 2: Time limits on steps

```yaml
timeout: 30m   # also accepts a parameter, such as "{{agent_timeout}}"
```

- Optional, with no default. Allowed on autonomous agent, script and non-interactive shell steps, and on `repair` (per attempt). Files: `internal/model/step.go`, `internal/model/repair.go`, `internal/exec/`.
- A step over its limit is stopped and fails with `<step> timed out after 30m`.
- A timed-out check still goes to its `repair`.

**Done when:**
- [ ] A hanging agent, script, shell step and repair attempt each stop at the limit, leaving no process behind
- [ ] Workflows without `timeout` behave as before

## Task 3: Exit when a run ends

- Add `--exit-when-done` for `run` and `--resume`. The internal `quitOnDone` option (`cmd/agent-runner/main.go:1210`) already does the work.

**Done when:**
- [ ] The screen closes on success, failure or stop, with the right exit code
- [ ] Without the flag, it stays open as today

## Task 4: Approvals from outside the run screen

```text
agent-runner decide <run-id> --request <id> --outcome approve [--input name=value]
```

- **Record the question.** When a UI step starts, write `pending-decision.json` in the run folder, with a random request ID. Files: `internal/exec/ui.go`, new `internal/decision/`.
- **Answer it.** `decide` refuses a wrong request ID, an outcome the step doesn't offer, a closed run, or a run with nothing pending. The ID stops an agent from approving in advance.
- **Run screen open:** take the form or the command, whichever comes first, and close the form. Files: `internal/liverun/coordinator.go:143`, `internal/runview/model.go:704`.
- **No terminal (confirmed):** stop the run as resumable instead of failing it. On resume, use the recorded decision, or stop again if there is none.
- **Keep the decision across a resume** while the question is unchanged, including for a gate inside a group, which resume replays from its first step. If the question changed, discard the decision.

**Done when:**
- [ ] `decide` continues a run whether its screen is open or closed
- [ ] Wrong, early and outdated decisions are refused
- [ ] Answering both ways at once gives exactly one outcome

## Task 5: Clear failure causes

- Add `failureCause` (`quota`, `auth`, `timeout`, `launch`, `crash` or `unknown`) and `retryAt` to `state.json` and `audit.log`. Clear them on resume. Files: `internal/model/`, `internal/runner/runner.go`.
- Claude and Codex detect `quota` and `auth` from their structured errors. Files: `internal/cli/claude.go`, `internal/cli/codex.go`.
- Build the detection from real recorded failures, with personal data removed. Anything unrecognized is `unknown`, never a guess.

**Done when:**
- [ ] Each recorded failure gives the right cause and retry time
- [ ] An agent that merely mentions "quota" or "login" doesn't trigger a cause

## Task 6: Release v0.7.0

- Close the v0.6.1 release PR (#14) and list its two fixes in the v0.7.0 changelog, with the behavior changes from Tasks 1 and 4.
- Run the real-agent smoke tests for the installed CLIs: `E2E_AGENTS=claude,opencode make test-e2e-agents`.
- Merge the release PR, which publishes it.

**Done when:**
- [ ] CI and the smoke tests pass
- [ ] The macOS download matches its checksum and reports `0.7.0`

## Task 7: Move the Factory to v0.7.0

Wait for the MVP sign-off: a new runtime voids the evidence gathered on v0.5.0. This is the Factory's [#179](https://github.com/lbardelli/bardellifactory/issues/179).

- **Pin** the new version, repository and checksum: `bin/factory:15-18`.
- **Pass `--exit-when-done`:** `internal/factory/lifecycle.go:255,549`.
- **Close abandoned runs:** `factory abandon` writes the run's `closed` marker while it holds the run lock.
- **Add `timeout`** to the implementer, remediation and repair steps.
- **Approve with the screen open:** `factory approve` calls `decide`, after checking that the file is still the one the operator approved. With the screen closed, it works as today.
- **Use the failure causes:** show them in `factory status`. The Milestone Runner reads them before it falls back to matching error text.
- **Update the tests:** `TestAcceptancePTYRestart` expects an agent to survive a closed terminal, which Task 1 fixes. Up to 31 scenarios expect `failed at <gate>`, which Task 4 changes to `interrupted`.
- **Update** the user guide, architecture and ADR-001.

**Done when:**
- [ ] `make lint`, `make test`, `make test-providers`, `make test-live` and the PTY acceptance tests pass
- [ ] A file edited after its approval still reopens the gate
- [ ] One real `develop-issue` run completes on a sandbox

**Rollback:** restore the old pin and run `bin/factory install`.

## Not included

Read-only agent steps and status output. Reconsider them after the Factory has run on v0.7.0.
