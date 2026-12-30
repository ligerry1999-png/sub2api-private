#!/bin/sh
set -eu

repo_root=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
cd "$repo_root"

check_application_security_opt() {
  file=$1
  count=$(
    awk '
      $0 == "  sub2api:" {
        in_application = 1
        next
      }
      in_application && $0 ~ /^  [A-Za-z0-9_-]+:$/ {
        in_application = 0
      }
      in_application && $0 == "    security_opt:" {
        in_security_opt = 1
        next
      }
      in_application && in_security_opt && $0 == "      - no-new-privileges:true" {
        count++
      }
      END { print count + 0 }
    ' "$file"
  )

  if [ "$count" -ne 1 ]; then
    printf '%s must enable no-new-privileges exactly once for the sub2api service\n' "$file" >&2
    exit 1
  fi
}

check_async_image_queue_environment() {
  file=$1
  for key in \
    GATEWAY_ASYNC_IMAGE_QUEUE_ENABLED \
    GATEWAY_ASYNC_IMAGE_QUEUE_MAX_PENDING_TASKS \
    GATEWAY_ASYNC_IMAGE_QUEUE_MAX_PENDING_BYTES \
    GATEWAY_ASYNC_IMAGE_QUEUE_WORKER_CEILING \
    GATEWAY_ASYNC_IMAGE_QUEUE_MAX_ATTEMPTS \
    GATEWAY_ASYNC_IMAGE_QUEUE_RETRY_BASE_SECONDS \
    GATEWAY_ASYNC_IMAGE_QUEUE_RETRY_MAX_SECONDS \
    GATEWAY_ASYNC_IMAGE_QUEUE_LEASE_TTL_SECONDS \
    GATEWAY_ASYNC_IMAGE_QUEUE_STALE_AFTER_SECONDS \
    GATEWAY_ASYNC_IMAGE_QUEUE_READY_KEY \
    GATEWAY_ASYNC_IMAGE_QUEUE_DELAYED_KEY \
    GATEWAY_ASYNC_IMAGE_QUEUE_ACTIVE_KEY \
    GATEWAY_ASYNC_IMAGE_QUEUE_PAUSE_KEY \
    GATEWAY_ASYNC_IMAGE_QUEUE_INFLIGHT_KEY_PREFIX \
    GATEWAY_ASYNC_IMAGE_QUEUE_IDEMPOTENCY_KEY_PREFIX
  do
    if ! grep -Fq "      - $key=" "$file"; then
      printf '%s must pass %s into the sub2api container\n' "$file" "$key" >&2
      exit 1
    fi
  done
}

for compose_file in \
  deploy/docker-compose.yml \
  deploy/docker-compose.local.yml \
  deploy/docker-compose.standalone.yml \
  deploy/docker-compose.dev.yml \
  deploy/tanzhongyu/docker-compose.yml
do
  check_application_security_opt "$compose_file"
  check_async_image_queue_environment "$compose_file"
done

if grep -Fq 'ASYNC_IMAGE_MAX_CONCURRENT' \
  deploy/tanzhongyu/docker-compose.yml \
  deploy/tanzhongyu/.env.example; then
  printf 'deprecated ASYNC_IMAGE_MAX_CONCURRENT must not control async admission\n' >&2
  exit 1
fi

if grep -Fq 'upsert_env "$RUNTIME_DIR/.env" "ASYNC_IMAGE_MAX_CONCURRENT"' .github/workflows/deploy-server.yml; then
  printf 'deployment must not configure the deprecated async admission limit\n' >&2
  exit 1
fi

handoff=deploy/tanzhongyu/image-queue-handoff.sh
workflow=.github/workflows/deploy-server.yml
grep -Fq 'source "$DEPLOY_DIR/image-queue-handoff.sh"' "$workflow"
grep -Fq 'Preserving ${pending_jobs} pending image job(s) for recovery after restart' "$handoff"
grep -Fq 'image_queue_redis SET "$IMAGE_QUEUE_PAUSE_KEY" "$queue_owner" EX 3600 NX' "$handoff"
grep -Fq 'if redis.call("GET", KEYS[1]) == ARGV[1] then return redis.call("DEL", KEYS[1]) end' "$handoff"
if grep -Eq '(redis-cli|image_queue_redis) DEL ' "$handoff" "$workflow"; then
  echo "deployment must only release its own pause key" >&2
  exit 1
fi
grep -Fq 'if ! restore_previous_image || ! resume_image_queue; then' "$handoff"
grep -Fq 'if [ "$running_jobs" = 0 ]; then' "$handoff"
last_probe=$(grep -n '^[[:space:]]*probe_custom_route [PG]' "$workflow" | tail -n 1 | cut -d: -f1)
first_resume=$(grep -n '^[[:space:]]*resume_image_queue' "$workflow" | head -n 1 | cut -d: -f1)
test "$first_resume" -gt "$last_probe"
awk '
  $1 == "pause_image_queue" { pause=NR }
  $1 == "wait_for_running_image_jobs" { drain=NR }
  $1 == "create_verified_postgres_backup" { backup=NR }
  $1 == "trap" && $2 == "rollback_sub2api" && $3 == "EXIT" { rollback=NR }
  /up -d --no-build --no-deps sub2api/ { start=NR }
  $1 == "probe_custom_route" { probe=NR }
  $1 == "trap" && $2 == "-" && $3 == "EXIT" { disarmed=NR }
  $1 == "resume_image_queue" { resume=NR }
  END {
    if (!(pause && pause < drain && drain < backup && backup < rollback && rollback < start &&
      start < probe && probe < disarmed && disarmed < resume)) {
      print "invalid image queue handoff order" > "/dev/stderr"
      exit 1
    }
  }
' "$workflow"
container_healthy_line=$(grep -nF 'test "$container_health" = "healthy"' \
  .github/workflows/deploy-server.yml | tail -n 1 | cut -d: -f1)
final_resume_line=$(grep -nF 'resume_image_queue' \
  .github/workflows/deploy-server.yml | tail -n 1 | cut -d: -f1)
test -n "$container_healthy_line" || {
  printf 'deployment must verify container health\n' >&2
  exit 1
}
test -n "$final_resume_line" || {
  printf 'deployment must resume image dequeue after deploy\n' >&2
  exit 1
}
test "$final_resume_line" -gt "$container_healthy_line" || {
  printf 'deployment must resume image dequeue only after container health passes\n' >&2
  exit 1
}

if grep -Fq '"(pending|running)"' "$workflow" "$handoff"; then
  printf 'deployment must wait for running jobs only, not pending jobs\n' >&2
  exit 1
fi

printf 'docker compose security test passed\n'

# Keep the private repair policy opt-in and supplied by the runtime env file.
grep -Fqx '      - PRIVATE_IMAGE_REPAIR=${PRIVATE_IMAGE_REPAIR:-}' deploy/tanzhongyu/docker-compose.yml
grep -Fqx '      - PRIVATE_IMAGE_PROBES=${PRIVATE_IMAGE_PROBES:-}' deploy/tanzhongyu/docker-compose.yml
