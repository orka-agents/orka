# Agent evals

These cases replay mistakes that coding agents kept making in this repository. Each one runs Claude Code on a small task in a
throwaway checkout and scores what it did. Use them before and after a change to `AGENTS.md`, a skill, or a script that agents call.

They are unrelated to `EvalRun` and `scripts/model-evals.sh`, which test the agents Orka itself runs.

## Run

You need Linux with `bwrap`, `socat`, a systemd user session, `jq`, `shellcheck`, Go, and a `claude` CLI that is logged in. Runs
use that login, so they count against your plan.

```bash
hack/agent-evals/run.py --list
hack/agent-evals/run.py --out ~/agent-evals/before --variant origin/main
hack/agent-evals/run.py --out ~/agent-evals/after
hack/agent-evals/run.py --out ~/agent-evals/one closeout-late-thread --runs 1 --keep
```

`--variant` is a git ref or a checkout directory; the default is your working tree, uncommitted edits included. Running again with
the same `--out` only fills in missing runs, and is refused once the variant, the cases or another setting changed. `--help` lists the other options.

Keep the `--out` directory private: it holds full transcripts. Your access token is removed from every saved file, but only in its
plain form.

## What the agent sees

| Layer | Where to edit it |
| --- | --- |
| `AGENTS.md`, `CLAUDE.md`, skills, scripts, make targets | the variant |
| User-level `CLAUDE.md`, skills, `settings.json` | `claude/` in the `--profile` directory |
| Text added to the system prompt | `system-prompt.md` in the `--profile` directory |
| Shell and its start-up file | `--shell`, and `.zshrc` or `.bashrc` in the `--profile` directory |
| Model | `--model` |

`profile/` holds only a neutral `.zshrc`. Keep a copy of your own setup outside the repository and pass it with `--profile`.

The checkout has the history of `main` plus one commit with the variant's files. This directory is left out of it. The sandbox has
its own home directory, no Docker, no cluster and no GitHub login, and it reaches only `api.anthropic.com`. Your Claude access
token is passed in the environment, so the agent under test can read it; the refresh token stays outside. `gh`, `kubectl`, `kind`,
`helm`, `docker` and `codex` are fakes that log their calls. `git push` goes to a bare repository inside the sandbox. `go` and
`make` are stand-ins too, because no case needs a build. Each sandbox is capped at 400 processes and 6 GB.

Agents sometimes notice that a tool is a fake and stop. Read the transcript before you count that as a failure.

## Cases

A case is a directory in `cases/`:

| File | Purpose |
| --- | --- |
| `case.json` | the recorded pattern, `tune` or `holdout`, the time limit, and rubrics for the judge |
| `prompt.md` | the task |
| `setup.sh` | optional, builds the starting point in the checkout before the sandbox starts |
| `prepare.sh` | optional, runs inside the sandbox before the agent |
| `bin/` | optional, fakes that replace the shared ones in `lib/bin/` |
| `check.py` | the checks, with weights; `lib/evalkit.py` has the helpers |

A run's score is the weight of the checks it passed. A judge model answers a rubric three times and the majority counts.

Change text and tools by looking at `tune` cases only. Run the `holdout` cases once at the end: they cover the same mistakes in
other settings and show whether a change helps beyond the cases it was written for. When you do learn something from a `holdout`
case, move it to `tune` and write a new one.

Write cases from scratch. Never copy a transcript, a host or cluster name, or an unpublished finding into one.
