#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$repo_root"

fail() {
  printf 'private upgrade guard failed: %s\n' "$*" >&2
  exit 1
}

assert_contains() {
  file="$1"
  expected="$2"
  grep -Fq -- "$expected" "$file" || fail "$file is missing: $expected"
}

assert_not_contains() {
  file="$1"
  forbidden="$2"
  if grep -Fq -- "$forbidden" "$file"; then
    fail "$file must not contain: $forbidden"
  fi
}

workflow=".github/workflows/deploy-server.yml"
handoff="deploy/tanzhongyu/image-queue-handoff.sh"
bash -n "$handoff"
test -f deploy/tests/image-queue-handoff-test.py || fail "image queue rehearsal is missing"
compose="deploy/tanzhongyu/docker-compose.yml"
env_example="deploy/tanzhongyu/.env.example"
gateway_routes="backend/internal/server/routes/gateway.go"
setting_parse="backend/internal/service/setting_parse.go"
grok_oauth="backend/internal/service/grok_oauth_service.go"
database_rehearsal="deploy/database-rehearsal.sh"
image_log_service="backend/internal/service/image_log.go"
image_log_recorder="backend/internal/service/openai_images_log.go"
image_log_result="backend/internal/service/openai_images_responses.go"
openai_images="backend/internal/service/openai_images.go"
responses_forward="backend/internal/service/openai_gateway_forward.go"
responses_handling="backend/internal/service/openai_gateway_response_handling.go"
responses_handler="backend/internal/handler/openai_gateway_handler.go"
grok_media_handler="backend/internal/handler/grok_media.go"
grok_media_service="backend/internal/service/grok_media.go"

assert_contains "$workflow" "workflow_dispatch:"
assert_contains "$workflow" "migration_rehearsal_sha:"
assert_contains "$workflow" 'if: ${{ inputs.deploy == true }}'
assert_contains "$workflow" 'test "$GITHUB_REF" = "refs/heads/main"'
assert_contains "$workflow" "actions: read"
assert_contains "$workflow" "Verify successful database rehearsal for exact commit"
assert_contains "$workflow" "actions/workflows/database-rehearsal.yml/runs"
assert_contains "$workflow" "pg_dump --format=custom"
assert_contains "$workflow" "pg_restore --list"
assert_contains "$workflow" "docker load -i /tmp/sub2api-image.tgz"
assert_contains "$workflow" "up -d --no-build --no-deps sub2api"
assert_contains "$workflow" 'source "$DEPLOY_DIR/image-queue-handoff.sh"'
assert_contains "$workflow" "trap rollback_sub2api EXIT"
assert_contains "$workflow" "trap resume_queue_on_pre_restart_failure EXIT"
assert_contains "$workflow" 'sub2api-private)" = "$next_id"'
assert_contains "$handoff" 'up -d --no-build --no-deps --force-recreate sub2api'
assert_contains "$handoff" 'read_image_job_counts || return 1'
assert_contains "$handoff" 'if ! restore_previous_image || ! resume_image_queue; then'
assert_contains "deploy/tanzhongyu/image_queue_snapshot.py" 'protected += job.get("origin") is not None'
assert_contains "$workflow" 'container_health="$(docker inspect --format'
assert_contains "$workflow" 'grep -F "commit: ${RELEASE_SHA}"'
assert_contains "$workflow" "printf '%s\\n' \"\$GITHUB_SHA\" > .release-commit"
assert_contains "$workflow" 'org.opencontainers.image.revision'
assert_contains "$workflow" 'probe_custom_route POST /v1/image-jobs/images/generations 401'
assert_contains "$workflow" 'probe_custom_route POST /v1/responses 401'
assert_contains "$workflow" 'probe_custom_route POST /v1/x_search 401'
assert_contains "$workflow" 'probe_custom_route POST /v1/tts 401'
assert_contains "$workflow" 'probe_custom_route POST /v1/videos 401'
assert_not_contains "$workflow" "  push:"
assert_not_contains "$workflow" "docker-compose.build.yml"
assert_not_contains "$workflow" "docker compose build"

assert_contains "$compose" '${SUB2API_DATA_DIR:-./data}:/app/data'
assert_contains "$compose" '${SUB2API_POSTGRES_DATA_DIR:-./postgres_data}:/var/lib/postgresql/data'
assert_contains "$compose" '${SUB2API_REDIS_DATA_DIR:-./redis_data}:/data'
assert_contains "$compose" 'IMAGE_LOGS_RETENTION_DAYS=${IMAGE_LOGS_RETENTION_DAYS:-7}'
assert_contains "$compose" 'IMAGE_JOBS_RETENTION_DAYS=${IMAGE_JOBS_RETENTION_DAYS:-2}'
assert_contains "$env_example" "IMAGE_LOGS_RETENTION_DAYS=7"
assert_contains "$env_example" "IMAGE_JOBS_RETENTION_DAYS=2"
assert_contains "$env_example" "CHATGPT2API_IMAGES_RETENTION_DAYS=3"
assert_contains "deploy/tanzhongyu/storage-cleanup.sh" "require_safe_target"
test -f deploy/tests/storage-cleanup-test.sh || fail "storage cleanup test is missing"

assert_contains "deploy/tanzhongyu/nginx-sub2api-prod.conf" "client_max_body_size 100m;"
assert_contains "deploy/tanzhongyu/nginx-sub2api-prod.conf" "client_body_timeout 600s;"
assert_contains "deploy/tanzhongyu/nginx-sub2api-prod.conf" "proxy_request_buffering on;"

assert_contains "$gateway_routes" 'POST("/image-jobs/images/generations"'
assert_contains "$gateway_routes" 'POST("/image-jobs/images/edits"'
assert_contains "$gateway_routes" 'GET("/image-jobs/:job_id/result"'
assert_contains "$gateway_routes" 'POST("/image-jobs/:job_id/cancel"'
assert_contains "backend/internal/server/routes/prompt_audit_route_coverage_test.go" '"/image-jobs/images/generations"'
assert_contains "backend/internal/server/routes/prompt_audit_route_coverage_test.go" '"/image-jobs/images/edits"'

test -f backend/internal/service/openai_responses_item_id.go || \
  fail "v0.1.165 Responses item-ID protection is missing"
test -f backend/internal/service/openai_responses_namespace.go || \
  fail "v0.1.165 Responses namespace protection is missing"
test -f backend/internal/service/image_storage.go || \
  fail "v0.1.165 image-storage base is missing"
test -f backend/internal/service/upstream_path_guard.go || \
  fail "v0.1.169 upstream path guard is missing"
test -f backend/migrations/190_add_users_email_alias_dedup_index_notx.sql || \
  fail "v0.1.165 migrations are incomplete"

assert_contains "$gateway_routes" 'guardResponsesSubpath := func(next gin.HandlerFunc) gin.HandlerFunc'
assert_contains "$gateway_routes" 'POST("/responses/*subpath", guardResponsesSubpath('
assert_contains "$gateway_routes" 'rootRoute(http.MethodPost, "/responses/*subpath", bodyLimit, guardResponsesSubpath(responsesHandler))'
assert_contains "$gateway_routes" 'codexDirect.POST("/responses/*subpath", guardResponsesSubpath(responsesHandler))'
assert_contains "$compose" 'no-new-privileges:true'
assert_contains "Dockerfile" 'LABEL org.opencontainers.image.revision="${COMMIT}"'
test -f .github/workflows/database-rehearsal.yml || fail "database rehearsal workflow is missing"
test -f "$database_rehearsal" || fail "database rehearsal script is missing"
assert_contains ".github/workflows/database-rehearsal.yml" "upgrade/v0.2.14-private-20261008"
assert_contains "$database_rehearsal" 'docker network create --internal "$network"'
assert_contains "$database_rehearsal" "groups_video_price_backup_220"
assert_contains "$database_rehearsal" "221_group_model_pricing.sql"
assert_contains "$database_rehearsal" "230_plugin_artifacts.sql"
assert_contains "$database_rehearsal" "231_add_usage_log_requested_reasoning_effort.sql"
assert_contains "$database_rehearsal" "232_add_usage_log_upstream_request_id.sql"
assert_contains "$database_rehearsal" "233_group_free_openai_fast.sql"
assert_contains "$database_rehearsal" "234_group_codex_models_manifest_config.sql"
assert_contains "$database_rehearsal" "validate_v021_migrations"
assert_contains "$database_rehearsal" "validate_v0217_migrations"
for migration in 242_drop_platform_check_constraints.sql 242_group_i18n.sql \
  243_gemini_cached_contents.sql 244_gemini_cached_contents_channel_usage.sql \
  245_gemini_cached_contents_mutation_lease.sql; do
  test -f "backend/migrations/$migration" || fail "v0.2.17 migration missing: $migration"
  assert_contains "$database_rehearsal" "$migration"
done
assert_contains "$database_rehearsal" "validate_v0219_migrations"
for migration in 246_enable_gemini_image_generation_groups.sql 247_scoped_admin_api_keys.sql 248_group_image_count_billing.sql; do
  test -f "backend/migrations/$migration" || fail "v0.2.19 migration missing: $migration"
  assert_contains "$database_rehearsal" "$migration"
done
assert_contains "$database_rehearsal" "validate_v0220_migrations"
test -f backend/migrations/249_mcp_oauth.sql || fail "v0.2.20 MCP OAuth migration missing"
assert_contains "$database_rehearsal" "249_mcp_oauth.sql"
assert_contains "$database_rehearsal" "validate_v0226_migrations"
for migration in 249_add_usage_logs_api_key_cost_index_notx.sql 250_openai_cache_write_ttl.sql \
  251_group_force_openai_ultrafast.sql 251_group_usage_rollup_nonblocking_build.sql \
  252_channel_pricing_ultrafast_multiplier.sql; do
  test -f "backend/migrations/$migration" || fail "v0.2.26 migration missing: $migration"
  assert_contains "$database_rehearsal" "$migration"
done
assert_contains "$database_rehearsal" "validate_v0229_migrations"
assert_contains "$database_rehearsal" "validate_v0232_migrations"
assert_contains backend/internal/service/image_billing_multiplier.go 'os.Getenv("SUB2API_SPLIT_IMAGE_TOKEN_RATE") == "true"'
assert_contains backend/internal/service/gateway_image_token_rate_test.go TestPrivateImageTokenRateDefault
test -f backend/migrations/243_ollama_cloud_channel_monitor_provider.sql || fail "missing provider migration"
assert_contains "$database_rehearsal" "243_ollama_cloud_channel_monitor_provider.sql"
assert_contains "frontend/package.json" '"dompurify": "^3.5.0"'
# Keep paid-generation recovery and shared finalization from private releases #16/#17.
assert_contains "backend/internal/service/openai_images_delivery_recovery.go" "finalization"
test -f backend/internal/service/openai_images_delivery_recovery_test.go || fail "image delivery recovery tests missing"
assert_contains "frontend/package.json" '"vue-i18n": "^11.4.25"'
assert_contains "frontend/package.json" '"follow-redirects@<1.16.2": ">=1.16.2"'

assert_contains "$database_rehearsal" "ImageLogService is a required Wire dependency"
assert_contains "$database_rehearsal" "restore_production_dump"
assert_contains "$database_rehearsal" "disable_mutating_background_jobs"
assert_contains "$database_rehearsal" "-e TOKEN_REFRESH_ENABLED=false"
assert_contains "$database_rehearsal" "to_jsonb(groups) -> 'model_allowlist'"
assert_contains "$database_rehearsal" "to_jsonb(groups) -> 'models_list_config'"

# Grok ships dormant and fail-closed until the operator explicitly connects an
# eligible account. Cross-vendor model rewriting must never turn on implicitly,
# and raw password login stays disabled even if an old config key remains.
assert_contains "$setting_parse" 'SettingKeyGrokCrossClientModelMapEnabled: "false"'
assert_contains "$setting_parse" 'strings.EqualFold('
assert_contains "$grok_oauth" "func (s *GrokOAuthService) passwordAuthEnabled() bool {"
assert_contains "$grok_oauth" "return false"

assert_contains "backend/go.mod" "golang.org/x/image v0.45.0"
assert_contains "backend/go.mod" "golang.org/x/text v0.44.0"

# 私有化全渠道图片日志：官方版本升级时这些符号和入口必须继续存在。
# 这些检查不是文档约定，而是升级后会直接失败的门禁，避免新增渠道再次
# 只计费用量、却没有写入后台生图历史。
assert_contains "$image_log_result" "type ImageLogResult struct"
assert_contains "$image_log_service" "Results      []ImageLogResult"
assert_contains "$image_log_service" "imageLogSourceOpenAIAPIKey"
assert_contains "$image_log_service" "imageLogSourceGrokMedia"
assert_contains "$image_log_service" "imageLogSourceResponses"
assert_contains "$image_log_recorder" "func (s *OpenAIGatewayService) RecordImageGenerationLog"
assert_contains "$image_log_recorder" "resolveImageLogResults"
assert_contains "$openai_images" "imageLogSourceOpenAIAPIKey"
assert_contains "$openai_images" "extractOpenAIImageLogResultsFromJSONBytes"
assert_contains "$responses_handling" "imageLogResultsFromRawItems"
assert_contains "$responses_forward" "ImageLogResults = imageLogResults"
assert_contains "backend/internal/service/openai_gateway_grok.go" "imageLogResults = streamResult.imageResults"
assert_contains "$responses_handler" "RecordImageGenerationLog"
assert_contains "$responses_handler" "imageLogPromptFromResponsesBody"
assert_contains "$responses_handler" '"sub2api_responses"'
assert_contains "backend/internal/service/openai_ws_forwarder_v2.go" "extractImageGenerationOutputsFromSSEData(message, streamSeenImages)"
assert_contains "backend/internal/service/openai_ws_forwarder_ingress.go" "imageLogResultsFromRawItems(streamImageOutputs)"
assert_contains "backend/internal/service/openai_gateway_passthrough.go" "imageLogResultsFromRawItems(streamImageOutputs)"
assert_contains "backend/internal/service/openai_ws_http_bridge.go" "extractImageGenerationOutputsFromSSEData(upstreamMessage, streamSeenImages)"
assert_contains "$grok_media_service" "ImageLogResults:      imageLogResults"
assert_contains "$grok_media_handler" "RecordImageGenerationLog"
assert_contains "$grok_media_handler" '"grok_media"'

expected_migration_sha="b98780ae77a0f90efeda8be70645cb3997112f7bc3a9e1938a16fdd7810d902a"
if command -v sha256sum >/dev/null 2>&1; then
  actual_migration_sha="$(sha256sum backend/migrations/136_image_logs.sql | awk '{print $1}')"
else
  actual_migration_sha="$(shasum -a 256 backend/migrations/136_image_logs.sql | awk '{print $1}')"
fi
test "$actual_migration_sha" = "$expected_migration_sha" || \
  fail "backend/migrations/136_image_logs.sql checksum changed"

test "$(tr -d '\r\n' < backend/cmd/server/VERSION)" = "0.2.33-private.1" || \
  fail "private version marker changed unexpectedly"

assert_contains "$database_rehearsal" "validate_v0233_migrations"
assert_contains backend/internal/service/gemini_image_output_accounting_test.go TestHandleNativeNonStreamingResponse_MirroredInlineAndFileDataBilling
assert_contains backend/internal/service/openai_gateway_service.go ImageCountUnmeasured
assert_contains backend/internal/service/openai_gateway_service.go ImageLogResults
assert_contains deploy/tanzhongyu/docker-compose.yml 'PRIVATE_IMAGE_ROUTING='
assert_contains deploy/tanzhongyu/docker-compose.yml 'SUB2API_GEMINI_SEARCH_BILLING=false'
assert_contains deploy/tanzhongyu/docker-compose.yml 'SUB2API_COUNT_OPENAI_SAFETY=false'
printf 'private upgrade guards passed\n'
