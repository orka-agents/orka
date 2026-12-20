import argparse
import contextlib
import json
import subprocess
import tempfile
from pathlib import Path

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[2]


def compile_overlay(directory, name, package, filename, flags=()):
    binary = directory / name
    overlay = directory / f"{name}_overlay.json"
    source = HERE / f"testdata/{name}_test.go"
    target = ROOT / package / filename
    if target.exists():
        raise ValueError("overlay would obscure a source file")
    overlay.write_text(json.dumps({"Replace": {str(target): str(source)}}))
    subprocess.run(
        ["go", "test", "-c", *flags, "-overlay", overlay, "-o", binary, f"./{package}"],
        cwd=ROOT,
        check=True,
    )
    return binary


def build(directory):
    subprocess.run(["make", "ensure-ui-embed"], cwd=ROOT, check=True)
    return compile_overlay(
        directory,
        "render",
        "internal/controller",
        "repositorymonitor_replay_overlay_test.go",
    )


@contextlib.contextmanager
def renderer(binary=None):
    with tempfile.TemporaryDirectory() as tmp:
        executable = binary.resolve() if binary else build(Path(tmp))
        with subprocess.Popen(
            [executable, "-test.run", "^TestReviewReplay$"],
            cwd=ROOT / "internal/controller",
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            text=True,
            encoding="utf-8",
        ) as proc:

            def render(request):
                proc.stdin.write(json.dumps(request, allow_nan=False) + "\n")
                proc.stdin.flush()
                response = proc.stdout.readline()
                if not response.startswith("{"):
                    raise RuntimeError("Go renderer failed to return a record")
                return json.loads(response)

            try:
                yield render
            finally:
                proc.stdin.close()
                if proc.stdout.read().strip() != "PASS" or proc.wait() != 0:
                    raise RuntimeError("Go renderer failed")


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("directory", type=Path)
    args = parser.parse_args()
    directory = args.directory.resolve()
    directory.mkdir(mode=0o700)
    build(directory)
    compile_overlay(
        directory,
        "grade",
        "test/modeleval",
        "replay_grade_overlay_test.go",
        ("-tags", "modeleval"),
    )


if __name__ == "__main__":
    main()
