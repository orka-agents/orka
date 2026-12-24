# AGENTS.md

Orka is a Kubernetes-native task execution platform.

- Run `make check` before you finish. It regenerates, lints and tests what changed, and each failure says how to fix it.
- Never commit, log or print credentials or tokens, including in Task specs and status.
- When a step starts a device-code login, show the user the URL and code and wait. Never complete it for them.
- Never merge or enable auto-merge unless asked.
