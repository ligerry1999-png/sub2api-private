#!/usr/bin/env python3
"""Local-only fault injection. Real Redis on a private socket. No Docker, SSH or network."""
import json
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import time
import unittest

DEPLOY = Path(__file__).resolve().parents[1] / "tanzhongyu"
SCRIPT = r'''
set -euo pipefail
RUNTIME_DIR="$PWD"
IMAGE_QUEUE_DB=3
IMAGE_QUEUE_PAUSE_KEY=paused
RELEASE_SHA=local
previous_id=previous
rollback_image=previous-tag
POSTGRES_BACKUP_FILE=fixture.dump
redis() { "$CLIENT" -s "$PWD/r.sock" "$@"; }
record() { echo "$1 $(redis -n 3 GET paused)" >> actions; }
sleep() { :; }
upsert_env() { record env; }
curl() { record health; [ "$fault" != http ]; }
docker() {
  case "$1" in
    exec)
      [ "$2" = sub2api-private-redis ] && [ "$3" = redis-cli ] || return 11
      shift 3
      if [ "$fault" = lost_ack ] && [[ "$*" = *DEL* ]]; then redis "$@" >/dev/null; return 8; fi
      redis "$@" ;;
    image)
      if [ "$fault" = retag ]; then echo unexpected; else echo previous; fi ;;
    compose)
      [[ "$*" = *"--no-build --no-deps --force-recreate sub2api" ]] || return 15
      record start
      [ "$fault" != compose ] ;;
    inspect)
      case "$3" in
        '{{.Image}}') if [ "$fault" = mismatch ]; then echo candidate; else echo previous; fi ;;
        '{{.State.Health.Status}}') if [ "$fault" = unhealthy ]; then echo unhealthy; else echo healthy; fi ;;
        *) return 16 ;;
      esac ;;
    *) return 17 ;;
  esac
}
source "$DEPLOY_DIR/image-queue-handoff.sh"
redis -n 0 SET paused unrelated-db >/dev/null
if [ "$fault" = busy ]; then redis -n 3 SET paused other-owner >/dev/null; fi
trap resume_queue_on_pre_restart_failure EXIT
pause_image_queue
record pause
wait_for_running_image_jobs
if [ "$fault" = backup ]; then exit 6; fi
if [ "$fault" = incomplete ]; then exit 0; fi
if [ "$fault" = expire ]; then redis -n 3 EXPIRE paused 10 >/dev/null; fi
require_queue_pause
trap rollback_sub2api EXIT
record candidate
case "$fault" in
  success|lost_ack)
    record routes
    require_queue_pause
    trap - EXIT
    resume_image_queue
    ;;
  steal) redis -n 3 SET paused other-owner >/dev/null; false ;;
  probe) exit 13 ;;
  truncated) exit 0 ;;
  *) false ;;
esac
'''


class Handoff(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory(dir="/tmp")
        self.addCleanup(tmp.cleanup)
        self.root = root = Path(tmp.name)
        self.socket = str(root / "r.sock")
        self.meta = root / "data/image_jobs/imgjob_1/meta.json"
        self.meta.parent.mkdir(parents=True)
        self.meta.write_text('{"job_id":"imgjob_1","status":"pending"}')
        self.client = shutil.which("redis-cli")
        self.assertTrue(self.client)
        # No Docker, curl, SSH, or systemctl binaries on the script's PATH.
        for binary in ("seq", "python3"):
            (root / binary).symlink_to(sys.executable if binary == "python3" else shutil.which(binary))
        server = subprocess.Popen([
            "redis-server", "--port", "0", "--unixsocket", self.socket, "--unixsocketperm", "700",
            "--save", "", "--appendonly", "no", "--dir", str(root),
        ], cwd=root, stdout=subprocess.DEVNULL)
        self.addCleanup(server.wait, 5)
        self.addCleanup(server.terminate)
        for _ in range(300):
            if Path(self.socket).exists() and self.redis(3, "PING") == "PONG":
                return
            self.assertIsNone(server.poll())
            time.sleep(0.01)
        self.fail("Private Redis did not start")

    def redis(self, number, *args):
        return subprocess.check_output(
            [self.client, "-s", self.socket, "-n", str(number), *args], text=True, env={}
        ).strip()

    def exercise(self, fault, expected, *, owner="", code=1):
        result = subprocess.run(
            ["/bin/bash", "-s"], cwd=self.root, env={
                "DEPLOY_DIR": str(DEPLOY), "PATH": str(self.root), "CLIENT": self.client, "fault": fault,
            }, input=SCRIPT, capture_output=True, text=True, timeout=20,
        )
        log = result.stdout + result.stderr
        self.assertEqual(result.returncode, code, log)
        actions = self.root / "actions"
        rows = [row.split() for row in actions.read_text().splitlines()] if actions.exists() else []
        self.assertEqual([r[0] for r in rows], expected.split(), log)
        self.assertTrue(all(len(r) == 2 and r[1].startswith("local:") for r in rows), rows)
        self.assertEqual(self.redis(0, "GET", "paused"), "unrelated-db")
        actual = self.redis(3, "GET", "paused")
        if owner == "ours":
            self.assertEqual(actual, rows[0][1])
            self.assertGreater(int(self.redis(3, "TTL", "paused")), 0)
        else:
            self.assertEqual(actual, owner)
        self.assertEqual("Previous Sub2API image restored" in log, fault in ("probe", "truncated"), log)
        self.assertNotIn("private-value", log)
        return log

    def test_pending_allowed_and_terminal_ignored(self):
        done = self.meta.parent.parent / "done"
        done.mkdir()
        (done / "meta.json").write_text('{"job_id":"done","status":"success","origin":{}}')
        log = self.exercise("success", "pause candidate routes", code=0)
        self.assertIn("Preserving 1 pending", log)
        self.assertEqual(json.loads(self.meta.read_bytes())["status"], "pending")

    def test_explicit_exit_after_route_failure(self):
        self.exercise("probe", "pause candidate env start health", code=13)

    def test_backup_failure(self):
        self.exercise("backup", "pause", code=6)

    def test_incomplete_script_before_backup_cannot_claim_success(self):
        self.exercise("incomplete", "pause")

    def test_truncated_script_after_restart_cannot_claim_success(self):
        self.exercise("truncated", "pause candidate env start health")

    def test_busy(self):
        self.exercise("busy", "", owner="other-owner")

    def test_ttl_insufficient(self):
        self.exercise("expire", "pause")

    def test_lost_ownership(self):
        self.exercise("steal", "pause candidate", owner="other-owner")

    def test_do_not_rollback_after_lost_ack(self):
        self.exercise("lost_ack", "pause candidate routes")

    def test_retagged(self):
        self.exercise("retag", "pause candidate", owner="ours")

    def test_compose_failure(self):
        self.exercise("compose", "pause candidate env start", owner="ours")

    def test_incorrect_container(self):
        self.exercise("mismatch", "pause candidate env start", owner="ours")

    def test_unhealthy(self):
        self.exercise("unhealthy", "pause candidate env start", owner="ours")

    def test_http_unavailable(self):
        self.exercise("http", "pause candidate env start" + " health" * 30, owner="ours")

    def test_checkpoint_blocks_old_worker(self):
        self.meta.write_text('{"job_id":"imgjob_1","status":"pending","origin":{"id":"private-value"}}')
        original = self.meta.read_bytes()
        self.exercise("checkpoint", "pause candidate", owner="ours")
        self.assertEqual(original, self.meta.read_bytes())

    def test_invalid_metadata_blocks_restart(self):
        self.meta.write_text('{"prompt":"private-value",')
        self.exercise("corrupt", "pause")

    def test_wrong_job_directory_blocks_restart(self):
        self.meta.write_text('{"job_id":"imgjob_other","status":"success"}')
        self.exercise("wrong_id", "pause")

    def test_unknown_state_blocks_restart(self):
        self.meta.write_text('{"job_id":"imgjob_1","status":"unverified"}')
        self.exercise("unknown", "pause")

    def test_missing_metadata_blocks_restart(self):
        self.meta.unlink()
        self.exercise("missing", "pause")

    def test_unpublished_temporary_job_is_ignored(self):
        (self.meta.parent.parent / ".tmp-imgjob_2-1234").mkdir()
        self.exercise("success", "pause candidate routes", code=0)

    def test_symlink_is_not_followed(self):
        target = self.meta.with_name("elsewhere")
        self.meta.rename(target)
        self.meta.symlink_to(target)
        self.exercise("link", "pause")

    def test_running_job_never_interrupted(self):
        self.meta.write_text('{"job_id":"imgjob_1","status":"running"}')
        self.exercise("running", "pause")


if __name__ == "__main__":
    unittest.main()
