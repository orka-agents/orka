# 73. Native validation helpers and fail-closed Pod confinement

Date: 2026-12-09

## Status

Accepted. Records the design invariants of the native C helpers (`orka-validation-git` and
`orka-validation-guard`) and the controller's non-recreating `NetworkPolicy` verification for
report remediation and patch verification ([ADR 0062](0062-code-carries-no-comments.md)).

## Context

Report remediation and patch verification execute untrusted repository archives, patches,
build scripts, and check binaries inside Kubernetes Pods. Three properties cannot be
achieved reliably in Go or via recreate-on-drift reconciliation alone:

1. **Git resource limits vs. Go runtime virtual memory:** `git` unpacks and diffs untrusted
   objects under tight `RLIMIT_AS`, `RLIMIT_CPU`, `RLIMIT_FSIZE`, `RLIMIT_NOFILE`, and
   `RLIMIT_CORE` ceilings. Applying `RLIMIT_AS` inside a multi-threaded Go process before
   `execve` can fail Go's own heap, stack, or argument/environment allocation in the
   post-limit window.
2. **Per-role privilege drop and seccomp-BPF confinement:** The validation supervisor runs
   without `CAP_DAC_OVERRIDE` and launches untrusted subject, loopback-test, and fixture
   processes under distinct UIDs (`20000`–`60000`) with strict syscall, socket, and
   descriptor invariants before `execv`.
3. **Continuous `NetworkPolicy` enforcement:** Once a bounded-archive check Job is created
   or a full-checkout side Job's network gate is released, recreating a missing or altered
   deny-all `NetworkPolicy` during observation would mask an intervening loss of network
   confinement while still accepting the Pod's output as valid evidence.

## Decision

### Single-threaded native Git launcher (`workers/general/gitlauncher/launcher.c`)

- **Post-limit interval owned by a single-threaded C binary** (`orka-validation-git`,
  `workers/general/gitlauncher/launcher.c`): Go prepares arguments and environment first,
  then invokes `orka-validation-git`. That single-threaded native binary installs hard/soft
  `RLIMIT_AS` (`2 GiB`), `RLIMIT_CPU` (`120s`), `RLIMIT_FSIZE` (`512 MiB`),
  `RLIMIT_NOFILE` (`256`), and `RLIMIT_CORE` (`0`), sets `PR_SET_NO_NEW_PRIVS`, and calls
  `execv("/usr/bin/git", &argv[1])` with zero intervening heap, argument, or environment
  allocation. Any failure exits `125` with no fallback.

### Native validation process guard (`workers/validation/guard/guard.c`)

- **Positional invocation protocol** (`orka-validation-guard`, `main` in
  `workers/validation/guard/guard.c`): The supervisor invokes `orka-validation-guard` with
  positional arguments `<uid> <profile> <role> <port> -- <command...>`, where `<profile>` is
  `offline` or `local-services`, `<role>` is `subject`, `loopback`, or `fixture`, and
  `<port>` is `1024..65535` for `fixture` (`0` otherwise). Status readiness is reported over
  inherited FIFO descriptor `3` (`4` for `fixture`, where `3` is the pre-opened listener).
- **Enter `0700` role workspace only after dropping identity** (`drop_identity` and `chdir`
  in `workers/validation/guard/guard.c`): Because the root supervisor runs without
  `CAP_DAC_OVERRIDE`, root cannot `chdir` into a role's `0700` `/work/<uid>` directory. The
  guard drops supplementary groups, GID, UID, and all capabilities first, verifies empty
  capabilities and non-dumpability, and only then calls `chdir("/work/<uid>")`.
- **Container cgroup PIDs instead of `RLIMIT_NPROC`** (`install_resource_limits` in
  `workers/validation/guard/guard.c`, `patchverification.CheckWorkerCgroupBounds`,
  `patchverification.CheckWorkerSideCgroupBounds`): Linux charges `RLIMIT_NPROC` against the
  real UID across containers on the same host kernel. `install_resource_limits` therefore
  bounds `RLIMIT_CORE` (`0`), `RLIMIT_NOFILE` (`2048`), and `RLIMIT_FSIZE` (`512 MiB`),
  while the supervisor verifies a finite container-scoped cgroup-v2 `pids.max` before
  launching any role.
- **Block `MSG_FASTOPEN` on `sendto`/`sendmsg`/`sendmmsg`** (`send_rule` in
  `workers/validation/guard/guard.c`): TCP Fast Open can initiate a connection through
  `sendto`/`sendmsg`/`sendmmsg` without calling `connect(2)`, so `send_rule` masks
  `MSG_FASTOPEN` and requires it to be zero even when `connect(2)` is disallowed.
- **Exact pre-opened IPv6 listener shapes for `fixture` roles** (`listener_valid` in
  `workers/validation/guard/guard.c`): Linux forces `IPV6_V6ONLY=1` on a socket bound to
  `::1` even after clearing `IPV6_V6ONLY`. `listener_valid` accepts only two listener
  shapes on descriptor `3`: an IPv6 loopback listener (`::1` with `IPV6_V6ONLY == 1`, used
  for protected HTTP checks) or a dual-stack wildcard listener (`::` with
  `IPV6_V6ONLY == 0`, used for local service fixtures).
- **Default-deny escape syscalls** (`build_policy` in `workers/validation/guard/guard.c`):
  The seccomp-BPF filter kills foreign architectures and x32 syscalls, blocks namespace/mount
  flags on `clone` (`clone3` and `openat2` return `ENOSYS`), and defaults to `EPERM` so
  namespace, `mount`, `ptrace`, `process_vm_*`, `pidfd_getfd`, `bpf`, keyring,
  `userfaultfd`, `io_uring`, raw/packet/netlink sockets, device creation, and
  privilege-changing syscalls remain denied.

### Non-recreating, non-overlapping `NetworkPolicy` verification (`internal/patchverification/kube`)

- **Create `NetworkPolicy` only before workload execution; reject overlapping allow policies
  and fail closed if isolation is lost afterward**
  (`kube.Service.ensureNetworkPolicy`, `kube.Service.verifyExistingNetworkPolicy`,
  `kube.Service.verifyNoOverlappingNetworkPolicies`,
  `kube.Service.verifyDispatchedNetworkPolicy`, `kube.Service.observeCheckJob`,
  `kube.Service.reconcileSideCheckoutGate`):
  `ensureNetworkPolicy` is restricted to pre-dispatch setup (before `Create(Job)` for
  bounded-archive checks, and before releasing `<job>-gate` after `prepare-checkout` exits
  for full-checkout side Jobs). Because Kubernetes `NetworkPolicy` rules are additive, both
  pre-execution admission (`ensureNetworkPolicy`) and post-release observation
  (`verifyDispatchedNetworkPolicy`) scan all `NetworkPolicy` objects in the validation
  namespace (`verifyNoOverlappingNetworkPolicies`) against the Job template, projected Job
  controller labels, and observed Pod labels: any other `NetworkPolicy` selecting the
  validation Pod with non-empty `Ingress` or `Egress` rules is rejected before Job creation
  or gate release and invalidates active dispatches (`MarkKubernetesValidationDispatchFailed`)
  if introduced later. Once execution begins, missing, mutated, or overlapped policies are
  never recreated or ignored so unconfined execution can never be sealed as valid evidence.

## Consequences

- `orka-validation-git` and `orka-validation-guard` remain small static C11 binaries
  compiled with `-Wall -Wextra -Werror -static -fstack-protector-strong -D_FORTIFY_SOURCE=2`
  and carry zero inline code comments.
- Deleting or mutating a validation Job's `NetworkPolicy` mid-run permanently fails that
  dispatch (`UnableToValidate` / `UnableToVerify`) instead of self-healing.
