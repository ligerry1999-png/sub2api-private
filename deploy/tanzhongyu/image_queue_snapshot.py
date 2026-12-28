"""Read only published job metadata. Never print request data or upstream IDs."""
import json
import re
import sys
from pathlib import Path


def snapshot(root):
    pending = running = protected = 0
    if root.is_symlink():
        raise ValueError
    try:
        jobs = list(root.iterdir())
    except FileNotFoundError:
        root.parent.stat()  # Only a missing jobs directory is expected on first use.
        return 0, 0, 0
    for path in jobs:
        # The writer publishes a new job with one rename from .tmp-<id>-...
        if not re.fullmatch(r"[a-zA-Z0-9_-]{1,80}", path.name):
            continue
        meta = path / "meta.json"
        if path.is_symlink() or meta.is_symlink():
            raise ValueError
        if not path.is_dir():
            continue
        try:
            job = json.loads(meta.read_bytes())
        except FileNotFoundError:
            # Terminal jobs can be removed concurrently by retention cleanup.
            if not path.exists():
                continue
            raise
        if not isinstance(job, dict) or job.get("job_id") != path.name:
            raise ValueError
        status = job.get("status")
        if status in ("success", "failed", "canceled"):
            continue
        if status not in ("pending", "running"):
            raise ValueError
        pending += status == "pending"
        running += status == "running"
        protected += job.get("origin") is not None
    return pending, running, protected


if __name__ == "__main__":
    try:
        print(*snapshot(Path(sys.argv[1])))
    except (ValueError, OSError, RecursionError):
        sys.exit("Cannot verify image job metadata. Refusing to replace the worker.")
