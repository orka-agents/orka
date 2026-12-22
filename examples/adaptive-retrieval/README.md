# Read approved references on demand

Use this pilot for a small, reviewed collection of public text. A Task asks for
excerpts first and can fetch a complete original if it needs more evidence.
Nothing watches a repository, writes memories, posts messages or starts a model
in the background. There is no new default tool.

## Prepare a snapshot

From the repository root, choose a reviewed Git revision and explicit paths.
This example builds a single document bundle. Review the source and resulting
file before approving the printed digest. Deliver the approved digest separately
from the file. The service checks the exact bytes at startup. It trusts the
revision label inside that file and does not access Git.

```sh
python3 - HEAD docs/development/teammate-event-signals.md <<'PY'
import hashlib, json, pathlib, subprocess, sys

def git(*args):
    return subprocess.check_output(["git", *args])

revision = git("rev-parse", "--verify", "--end-of-options", sys.argv[1] + "^{commit}").decode().strip()
documents = [
    {"path": path, "text": git("cat-file", "blob", revision + ":" + path).decode("utf-8")}
    for path in sys.argv[2:]
]
bundle = json.dumps({"revision": revision, "documents": documents}, ensure_ascii=False).encode()
with pathlib.Path("reference.json").open("xb") as output:
    output.write(bundle)
print(hashlib.sha256(bundle).hexdigest())
PY
```

Run the service on a trusted host. It listens on loopback only. Any local
client can read the entire bundle. Do not include private inboxes, user data,
secrets, unpublished changes or instructions that grant authority.

```sh
go run ./cmd/orka-reference -bundle reference.json -sha256 "$APPROVED_DIGEST"
```

In a second terminal, search and then read the source at the returned revision.

```sh
curl --fail --silent --show-error --json '{"query":"wake signals"}' http://127.0.0.1:8123/read
curl --fail --silent --show-error --json '{"source":"docs/development/teammate-event-signals.md","revision":"<returned commit>"}' http://127.0.0.1:8123/read
```

Use exactly one format per call. A query returns up to four matching excerpts
of at most 1,600 bytes each, with paths and half-open byte offsets in the
original UTF-8 files. Worker redaction can change displayed text. The sources
list contains only matching paths. An exact read can use any path in the
approved bundle, including one supplied by a trusted catalog in the prompt.
A stale revision fails. A missing match is insufficient evidence.

The server accepts up to 16 documents of at most 60 KiB each, a 2 MiB JSON
bundle, paths of up to 160 ASCII bytes, queries of up to 1,024 UTF-8 bytes
and requests of up to 4,096 bytes. Each encoded response must fit in 128 KiB.

## Connect Orka

1. Place an authenticated HTTPS proxy alongside the service. Restrict access
   to the intended callers and apply request limits. Keep queries and
   responses out of proxy logs. A worker in another pod cannot use the
   service's loopback address.
2. In a dedicated namespace, configure an approved Provider and replace the
   reserved URL in [tool.yaml](tool.yaml) with the permitted proxy endpoint.
   Configure the proxy's authentication through the supported Tool secret
   reference or transport. Keep endpoint and outbound policy checks enabled.
   Apply the Tool and confirm it is Ready before submitting a Task.
3. Adjust the namespace and Provider reference in [task.yaml](task.yaml).
   Submit the Task with `kubectl create -f examples/adaptive-retrieval/task.yaml`.
   This step uses model quota. Validate the cited path and revision against
   the approved snapshot before relying on an answer.
4. To stop access, remove `reference-read` from new Tasks, retire any
   outstanding readers and revoke proxy access before removing the Tool.

The one-search, one-optional-read budget is a model instruction. The endpoint
enforces the request format and document boundary, with no per-turn state.
Use normal Task budgets and proxy limits for hard caps. Short documents or
frequent fallback reads can make a direct read cheaper.

For a private [Teammate](../../docs/development/teammates.md), explicitly
allow the read Tool in both the Agent ceiling and Teammate purview. Include
the evidence and query rules in the reviewed charter. Keep chat rooms on
their existing reply-only policy. Never send private conversation text as a
search query. Do not enable this pilot where such disclosure is possible.

## Offline verification

```sh
make ensure-ui-embed
go test ./internal/retrieval ./cmd/orka-reference
go test ./workers/ai -run '^TestAdaptiveRetrievalAgentLoop$' -count=1
```

The worker test runs the normal model loop, Anthropic client and HTTP tool
executor against local fixtures. It checks the outgoing schema, retrieval,
rejection of a stale revision, exact fallback and disabled-tool behavior.
It consumes no model quota and does not verify a deployed proxy or ACP setup.
