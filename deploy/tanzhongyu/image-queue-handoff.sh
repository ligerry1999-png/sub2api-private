#!/usr/bin/env bash
# Sourced by deploy-server.yml with errexit and pipefail enabled.
queue_pause_set=false
queue_owner="$RELEASE_SHA:$$:$RANDOM"

image_queue_redis() {
  docker exec sub2api-private-redis redis-cli -n "$IMAGE_QUEUE_DB" "$@"
}

pause_image_queue() {
  local result
  result="$(image_queue_redis SET "$IMAGE_QUEUE_PAUSE_KEY" "$queue_owner" EX 3600 NX)" || return 1
  if [ "$result" != "OK" ]; then
    echo "Could not acquire image queue pause. Another owner may be active." >&2
    return 1
  fi
  queue_pause_set=true
  echo "Paused image-job dequeue; new submissions remain queued"
}

require_queue_pause() {
  local result
  result="$(image_queue_redis EVAL '
    if redis.call("GET", KEYS[1]) == ARGV[1] and redis.call("TTL", KEYS[1]) > 120 then return 1 end
    return 0' 1 "$IMAGE_QUEUE_PAUSE_KEY" "$queue_owner")" || return 1
  [ "$result" = 1 ] || { echo "No safe queue pause for a restart" >&2; return 1; }
}

resume_image_queue() {
  local result
  [ "$queue_pause_set" = true ] || return 0
  result="$(image_queue_redis EVAL '
    if redis.call("GET", KEYS[1]) == ARGV[1] then return redis.call("DEL", KEYS[1]) end
    return 0' 1 "$IMAGE_QUEUE_PAUSE_KEY" "$queue_owner")" || return 1
  [ "$result" = 1 ] || { echo "Queue pause changed. Refusing to clear it." >&2; return 1; }
  queue_pause_set=false
  echo "Resumed image-job dequeue"
}

resume_queue_on_pre_restart_failure() {
  local exit_code="$?"
  trap - EXIT
  # Only the explicit completion block may report a successful rollout.
  if [ "$exit_code" = 0 ]; then exit_code=1; fi
  resume_image_queue || echo "Queue resume was not confirmed. Inspect the pause key." >&2
  exit "$exit_code"
}

read_image_job_counts() {
  local counts
  counts="$(python3 -I "$DEPLOY_DIR/image_queue_snapshot.py" "$RUNTIME_DIR/data/image_jobs")" || return 1
  [[ "$counts" =~ ^[0-9]+\ [0-9]+\ [0-9]+$ ]] || return 1
  read -r pending_jobs running_jobs protected_jobs <<< "$counts"
}

wait_for_running_image_jobs() {
  local attempt idle_checks=0 pending_jobs running_jobs protected_jobs
  for attempt in $(seq 1 120); do
    read_image_job_counts || return 1
    if [ "$running_jobs" = 0 ]; then
      idle_checks=$((idle_checks + 1))
      if [ "$idle_checks" -ge 2 ]; then
        echo "Preserving ${pending_jobs} pending image job(s) for recovery after restart"
        return 0
      fi
    else
      idle_checks=0
      echo "Waiting for ${running_jobs} running image job(s) before restart"
    fi
    sleep 15
  done
  echo "Timed out waiting for running image jobs. Stopping before restart." >&2
  return 1
}

restore_previous_image() {
  local rollback_attempt current_id health pending_jobs running_jobs protected_jobs
  read_image_job_counts || return 1
  if [ "$running_jobs" != 0 ] || [ "$protected_jobs" != 0 ]; then
    echo "Cannot hand off running or checkpointed jobs to an older worker. Roll forward." >&2
    return 1
  fi
  require_queue_pause || return 1
  [ "$(docker image inspect --format '{{.Id}}' "$rollback_image")" = "$previous_id" ] || return 1
  upsert_env "$RUNTIME_DIR/.env" "SUB2API_IMAGE" "$rollback_image" || return 1
  docker compose --env-file "$RUNTIME_DIR/.env" -p tanzhongyu -f docker-compose.yml \
    up -d --no-build --no-deps --force-recreate sub2api || return 1
  for rollback_attempt in $(seq 1 30); do
    current_id="$(docker inspect --format '{{.Image}}' sub2api-private)" || return 1
    [ "$current_id" = "$previous_id" ] || return 1
    health="$(docker inspect --format '{{.State.Health.Status}}' sub2api-private)" || return 1
    if [ "$health" = healthy ] && curl -fsS --max-time 3 http://127.0.0.1:18080/health >/dev/null; then
      echo "Previous Sub2API image restored"
      return 0
    fi
    sleep 2
  done
  return 1
}

rollback_sub2api() {
  local exit_code="$?"
  trap - EXIT
  if [ "$exit_code" = 0 ]; then exit_code=1; fi
  echo "Deployment failed. Checking whether it is safe to restore the previous image."
  echo "Database backup retained at: ${POSTGRES_BACKUP_FILE:-unknown}"
  if ! restore_previous_image || ! resume_image_queue; then
    echo "ALERT: Recovery incomplete. No forced dequeue. Check worker and pause TTL immediately." >&2
    exit 1
  fi
  exit "$exit_code"
}
