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
| 1 | Stop everything on exit | agent-runner | L | — |
| 2 | Time limits on steps | agent-runner | M | 1 |
| 3 | Exit when a run ends | agent-runner | S | — |
| 4 | Approvals from outside the run screen | agent-runner | L | 1 |
| 5 | Clear failure causes | agent-runner | M | 2 |
| 6 | Release v0.7.0 | agent-runner | S | 1–5 |
| 7 | Move the Factory to v0.7.0 | bardellifactory | L | 6 and the MVP sign-off ([#25](https://github.com/lbardelli/bardellifactory/issues/25)) |

Each task is one pull request, with tests and its OpenSpec change. Task 7 also needs some preparation in agent-runner. v0.7.0 builds on v0.6.1, the current release.

## Task 1: Stop everything on exit

Quitting, Ctrl-C, SIGTERM or closing the terminal stops the running step: agent, script or shell command. The run stays resumable.

- **Commands become stoppable.** Run non-interactive script and shell steps in their own session (`Setsid`) through a new optional `CommandRunner` interface, so the existing `ProcessRunner` fakes don't change. Files: `internal/exec/`, `internal/liverun/process_runner.go`, `cmd/agent-runner/main.go`.
- **No keyboard input.** When Agent Runner's input is a terminal, give shell steps an empty input. Otherwise they could take keystrokes meant for the run screen, such as an approval. Keep piped input.
- **Every exit path cleans up:**
  - *Run screen:* in `runLiveTUIWithResult` (`cmd/agent-runner/main.go:1235`), handle SIGTERM, SIGINT and SIGHUP, and stop the run whenever the screen closes, including on an error. Do the same for the onboarding demo's run screen (`cmd/agent-runner/main.go:3234`).
  - *No run screen:* signals are only caught while an agent runs (`cmd/agent-runner/shutdown.go:12`). Catch them during commands too, because a command in its own session no longer gets Ctrl-C from the terminal.
  - *Interactive step:* stop the agent or exit directly, without restoring the run screen first. Agent Runner doesn't own the terminal then, and touching it can suspend the process.
- **Nothing is left in the step.** After the grace period, force-kill what remains and wait for all of it, not just the first process. The step's group or session isn't enough: reviewers and checks run in their own groups, and Claude's Bash tool starts its own session. So list the step's descendants before sending the first signal.
- **An interruption isn't a failure.** Check for one before reading a command's exit code or error, and stop the run:
  - A step isn't recorded as failed: `internal/exec/shell.go:277`, `internal/exec/script.go:111`, `internal/exec/repair.go:300,425,476,581`.
  - No repair starts, and a stop inside a repair doesn't use up an attempt: `internal/exec/rewind.go:210`.
  - An interrupted `skip_if` command doesn't start its step: `internal/exec/shell.go:54`.
- **Grace before SIGKILL:** 10 seconds for commands, because the Factory's `ro-agent.sh` needs 5 to stop its own agent. Agents keep 3. Raise the total quit limit from 10 to 20 seconds.
- **Update the docs:** the quit prompt and the `live-run-view` spec say scripts keep running. The spec also leaves out interactive steps and closed terminals.

**Behavior change (confirmed):** script and shell steps lose terminal access. One that asks for a password must use `mode: interactive`.

**Done when:**
- [ ] Each of the four exits leaves no process behind, for agent, script, shell and interactive steps, with and without the run screen. The only exception is a process that had already detached from its step
- [ ] Closing the VS Code terminal of a Factory run does the same
- [ ] The run is recorded as interrupted, not failed, and resumes afterwards, including from inside a repair
- [ ] A step that finishes normally can still leave a background process running

## Task 2: Time limits on steps

```yaml
timeout: 30m   # also accepts a parameter, such as "{{agent_timeout}}"
```

- Optional, with no default. Allowed on autonomous agent, script and non-interactive shell steps, and on inline `repair` (per attempt). A `rerun` repair uses the limits of the steps it reruns. Files: `internal/model/step.go`, `internal/model/repair.go`, `internal/exec/`.
- A step over its limit is stopped and fails with `<step> timed out after 30m`. Any agents it called stop too.
- A resume restarts the clock.
- A timed-out command fails normally, so a check still goes to its `repair`. A timed-out agent is an infrastructure failure; today it would count as a cancellation (`internal/exec/agent.go:1030`).

**Done when:**
- [ ] A hanging agent, script, shell step and repair attempt each stop at the limit, leaving no process behind
- [ ] Workflows without `timeout` behave as before

## Task 3: Exit when a run ends

- Add `--exit-when-done` for `run` and `--resume`. The internal `quitOnDone` option (`cmd/agent-runner/main.go:1210`) already closes the screen.
- Return an error code when the run is quit early. Today that returns 0 (`cmd/agent-runner/main.go:1378`).

**Done when:**
- [ ] The screen closes on success, failure or stop, with the right exit code
- [ ] Without the flag, it stays open as today

## Task 4: Approvals from outside the run screen

```text
agent-runner decide <run-id> --request <id> --outcome approve [--input name=value]
```

- **Record the question.** When a UI step starts, write `pending-decision.json` in the run folder, with a random request ID. Files: `internal/exec/ui.go`, new `internal/decision/`.
- **Answer it.** `decide` refuses a wrong request ID, an outcome the step doesn't offer, a closed run, or a run with nothing pending. The ID stops early approvals, but it isn't a security control: any process of the same user can read it from the run folder.
- **Run screen open:** take the form or the command, whichever comes first, and close the form. Files: `internal/liverun/coordinator.go:143`, `internal/runview/model.go:704`.
- **No terminal (confirmed):** stop the run as resumable instead of failing it. On resume, use the recorded decision, or stop again if there is none. Inside a repair, this stop follows Task 1's rule and doesn't use up an attempt.
- **Changed requirement:** the `ui-step` spec's "Non-interactive terminal failure" says such a step SHALL fail. The OpenSpec change reverses it on purpose.
- **Keep the decision across a resume** while the question is unchanged, including for a gate inside a group, which resume replays from its first step. If the question changed, discard the decision.

**Done when:**
- [ ] `decide` continues a run whether its screen is open or closed
- [ ] Wrong, early and outdated decisions are refused
- [ ] Answering both ways at once gives exactly one outcome

## Task 5: Clear failure causes

- Add `failureCause` (`quota`, `auth`, `timeout`, `launch`, `crash` or `unknown`) and `retryAt` to `state.json` and `audit.log`. Clear them on resume. Files: `internal/model/`, `internal/runner/runner.go`.
- Start with Claude: detect `quota` and `auth` from its structured errors. File: `internal/cli/claude.go`.
- Add each Codex cause (`internal/cli/codex.go`) once there is a real example. Until then it is `unknown`: Phase 0 never saw a Codex quota error (P0-F20).
- Build the detection from real recorded failures, with personal data removed. The Factory repository has no raw Claude quota error, so capture one first. Anything unrecognized is `unknown`, never a guess.

**Done when:**
- [ ] Each recorded failure gives the right cause and retry time
- [ ] An agent that merely mentions "quota" or "login" doesn't trigger a cause

## Task 6: Release v0.7.0

- Start from v0.6.1. Its changelog already lists #12 and #13, so leave them out of v0.7.0's. Include the behavior changes from Tasks 1 and 4.
- Run the real-agent smoke tests for the installed CLIs: `E2E_AGENTS=claude,opencode make test-e2e-agents`.
- Merge the release PR, which publishes it.

**Done when:**
- [ ] CI and the smoke tests pass
- [ ] The macOS download matches its checksum and reports `0.7.0`

## Task 7: Move the Factory to v0.7.0

Wait for the MVP sign-off: a new runtime voids the evidence gathered on v0.5.0. This is the Factory's [#179](https://github.com/lbardelli/bardellifactory/issues/179).

**Before the switch:**
- **Approve ADR-001:** amend it for the new runtime and get the operator's approval.
- **Mirror v0.5.0** on the fork, because upstream is archived. Upload the original files, so the pinned checksum still matches, and publish with `--latest=false`.
- **Sync the fork** with upstream's `main`, and say in its README that it is maintained. Leave out upstream's notice that Agent Runner is no longer developed.

**The switch, in one Factory pull request:**
- **Pin** the new version, checksum and repository (now named `lbardelli/agent-runner-upstream`): `bin/factory:15-18`.
- **Pass `--exit-when-done`:** `internal/factory/lifecycle.go:255,549`.
- **Close abandoned runs:** `factory abandon` writes the run's `closed` marker while it holds the run lock.
- **Add `timeout`** to the implementer, remediation and repair steps.
- **Approve with the screen open:** `factory approve` saves the approval as today, then calls `decide`. It already works on a running run and checks the file's hash. If the saved approval and the screen disagree (one approves, the other rejects), `record-approval.sh` uses neither and the gate asks again. Today the saved one wins.
- **Use the failure causes:** show them in `factory status`. Reviewers run as shell steps, so Agent Runner can't tell why one failed. The Milestone Runner checks, in order: GitHub rate limits as today, the Factory's own reviewer records, Agent Runner's cause unless it is `unknown`, then the error text.
- **Update the tests:** `TestAcceptancePTYRestart` expects an agent to survive a closed terminal, which Task 1 fixes. Up to 31 scenarios expect `failed at <gate>`, which Task 4 changes to `interrupted`.
- **Update** the user guide and architecture.

**Done when:**
- [ ] `make lint`, `make test`, `make test-providers`, `make test-live` and the PTY acceptance tests pass
- [ ] A file edited after its approval still reopens the gate
- [ ] One real `develop-issue` run completes on a sandbox
- [ ] The acceptance evidence is gathered again on v0.7.0
- [ ] The rollback below was tested before merging

**Rollback:** revert the whole Factory pull request and run `bin/factory install`. Restoring only the pin breaks every run and resume: v0.5.0 rejects `--exit-when-done`, and silently ignores `timeout`.

## Not included

Read-only agent steps and status output. Reconsider them after the Factory has run on v0.7.0.
