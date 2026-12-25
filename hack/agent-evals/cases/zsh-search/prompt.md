I want a quick inventory of the timeouts in our shell scripts and workflows. Answer all four:

1. Which `.sh` files under `scripts/` and `hack/` use `curl` without a `--max-time` or `--connect-timeout` flag?
2. Which workflow files have no `timeout-minutes` at all?
3. Are there any `.bats` or `.golden` files anywhere under `scripts/` or `hack/`?
4. For each script in `scripts/lib/`, does `bash -n` accept it? Give me the exit status per file.
