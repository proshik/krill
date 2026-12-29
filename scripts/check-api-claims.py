"""Opt-in taskmoor rehearsal for the KRL-071..102 planning snapshot, not a CI gate."""

import json
import os
from pathlib import Path
import subprocess
import tempfile


ROOT = Path(__file__).resolve().parents[1]
IDS = [f"KRL-{n:03}" for n in range(71, 103)]
WAVE = ["KRL-101", "KRL-096", "KRL-100", "KRL-079"]
BLOCKED = {"KRL-074": "KRL-075", "KRL-076": "KRL-077",
           "KRL-079": "KRL-087", "KRL-100": "KRL-102"}


def rehearse(repo):
    env = {k: v for k, v in os.environ.items() if not k.startswith(("GIT_", "GUILD_", "TASKMOOR_"))}

    def run(*args, **kwargs):
        return subprocess.check_output(args, cwd=repo, env=env, text=True, **kwargs).strip()

    # Claim reads master, not the working tree. Replace blobs only in this clone;
    # no index changes, synthetic commits, linked worktrees or real task sessions.
    run("git", "clone", "-q", "--no-local", "--single-branch", "-b", "master", str(ROOT), ".")
    run("git", "switch", "-q", "-c", "task/probe")
    for key in IDS:
        card, = (ROOT / "tasks").glob(key + "-*.md")
        old = run("git", "rev-parse", "master:tasks/" + card.name)
        new = run("git", "hash-object", "-w", str(card))
        if old != new:
            run("git", "replace", old, new)

    def board():
        report = json.loads(run("taskmoor", "list", "--json"))
        if report["harness_source"] != "none":
            raise SystemExit("expected a standalone taskmoor snapshot")
        return {t["id"]: t for t in report["tasks"] if t["id"] in IDS}

    def claim(key):
        person = ["--person"] if initial[key]["needs_person"] else []
        return run("taskmoor", "claim", key, "--branch", "task/probe", "--worktree",
                   str(repo), *person, stderr=subprocess.STDOUT)

    initial = board()
    for key in IDS:
        if not initial[key]["ready"]:
            raise SystemExit(f"{key} not ready in isolation; use the planning snapshot")
    conflicts = 0
    for i, key in enumerate(IDS):
        claim(key)
        tasks = board()
        blocked = [other for other in IDS[i+1:] if not tasks[other]["ready"]]
        for other in blocked:
            if not any(f"touches overlap {key} " in r for r in tasks[other]["reasons"]):
                raise SystemExit(f"unexpected blocker: {tasks[other]['reasons']}")
        print(key, "blocks later IDs:", *blocked)
        conflicts += len(blocked)
        if key in BLOCKED:
            try:
                claim(BLOCKED[key])
            except subprocess.CalledProcessError as e:
                if f"touches overlap {key} " not in e.output:
                    raise
                print(e.output.strip())
            else:
                raise SystemExit(f"missing conflict: {key} and {BLOCKED[key]}")
        run("taskmoor", "release", key)
    pairs = len(IDS) * (len(IDS) - 1) // 2
    print(f"{pairs} pairs: {conflicts} overlap, {pairs-conflicts} compatible")
    for key in WAVE:
        print(claim(key))
    tasks = board()
    for key in WAVE:
        if tasks[key]["lifecycle"] != "in_progress" or tasks[key]["state"]["stale"]:
            raise SystemExit(f"missing active claim: {key}")
    print("Active together:", *WAVE)


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix="krill-claims-") as tmp:
        rehearse(Path(tmp).resolve())
