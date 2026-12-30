# Tanzhongyu Sub2API Deployment

This directory contains the private deployment layer for Sub2API.

## Production rules

- GitHub Actions builds the Docker image. The production server must never run
  `docker build` or `docker compose build`.
- The `Deploy Server` workflow defaults to `deploy=false`, which only verifies
  that the image can be built.
- A production deployment requires an explicit `deploy=true` run after CI,
  security scans, database rehearsal, and a running-image-job drain check have
  passed. The running service can still accept pending jobs while dequeue is
  paused. Replacing a single container can interrupt HTTP access. Coordinate
  with the factory to pause new claims and drain its active jobs first. Keep
  its Web intake open and release its claim lock only after relay verification.
- The server only receives the release files and prebuilt image, runs
  `docker load`, then restarts the Sub2API container.
- Application files, PostgreSQL, and Redis use fixed paths under
  `/opt/sub2api-src/deploy/tanzhongyu`; replacing a release must not replace
  persistent data.
- Keep the verified PostgreSQL dump and previous image until the upgraded
  version has passed real health, Codex, and image-generation checks.

## Private behavior that deployment must preserve

- Image logs and thumbnails: 7-day retention.
- Asynchronous `/v1/image-jobs/*` terminal results: 2-day retention. Pending,
  running, leased, and unknown-state directories are never removed by the host
  cleanup timer.
- Asynchronous image admission uses a durable Redis-backed queue with capacity
  limits of 2,000 tasks and 5 GiB of stored request bodies. The 64 worker
  ceiling is a process safety bound; actual upstream concurrency still follows
  each account's configured concurrency slots.
- ChatGPT2API image copies: 3-day retention.
- Nginx image uploads: 100 MB request limit and 600-second request-body timeout.
- Production image worker bridge remains disabled by default; native OAuth
  image generation stays available as the fallback path.
- Direct, explicitly ordered, non-streaming API key routes get a new 120-second
  deadline from HTTP 200 for the whole response body and required downloads.
  On timeout before delivery, advance once to the next eligible account.
  Observe the original response for up to 20 minutes from the headers, subject
  to transport limits. Only the winner publishes files and records usage.
  Join `openai.images.delivery_timeout` and `openai.images.late_result` by
  `upstream_attempt_id`. Only validated images marked `unused` count as waste.
  A missing event or `unconfirmed` is not proof of an image or upstream charge.
  For a queued request with a durable upstream submission checkpoint, resolve
  the recorded attempt or stop. A late response alone cannot authorize a new
  paid submission.
- Async image URL delivery saves a private `delivery-source.json` receipt before
  downloading. A download timeout retries the same URL with a fresh 60-second
  attempt deadline, up to three GET attempts in the original forwarding request.
  A timely recovered download completes the existing usage, billing, and image-log path.
  After those attempts are exhausted or a process restarts with a receipt,
  the job stops safely with its source available for reconciliation; it does not
  bypass finalization or repeat paid generation automatically.
  Receipts follow the existing terminal-job retention and are never public files.

## Manual workflow

1. Run `Deploy Server` with `deploy=false`.
2. Confirm the normal CI and security scan are green for the same commit.
3. Rehearse database migration and old-image rollback against a restored copy
   of the production PostgreSQL dump.
4. Confirm that Python 3 is available to read job metadata and that no image
   jobs are running. Pending jobs resume after the actual image, container
   health, revision, routes and host configuration have passed their checks.
5. Only then run the same commit with `deploy=true`.

The workflow must stop before restart if it cannot create and verify a real
PostgreSQL backup.

The rollout uses the Redis database selected by `REDIS_DB` and an owned,
one-hour pause. A rollback requires an immutable previous image ID and no
running or checkpointed unfinished jobs. Inspect any recovery alert immediately,
including the remaining pause TTL. Verify the proxy and host timers separately.
See [queue recovery and local rehearsals](../../docs/PRIVATE_IMAGE_JOB_QUEUE_CN.md).

See [ordered image route quarantine and isolated probes](../../docs/PRIVATE_IMAGE_PROBES_CN.md).

See [scoped image routing, emergency budgets and factory administration](../../docs/PRIVATE_IMAGE_ROUTING_CN.md).
