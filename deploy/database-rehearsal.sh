#!/usr/bin/env bash
set -euo pipefail

: "${PRODUCTION_DUMP:?PRODUCTION_DUMP is required}"
: "${CANDIDATE_DIR:?CANDIDATE_DIR is required}"
: "${PREVIOUS_DIR:?PREVIOUS_DIR is required}"
: "${CANDIDATE_SHA:?CANDIDATE_SHA is required}"
: "${PREVIOUS_SHA:?PREVIOUS_SHA is required}"

case "$CANDIDATE_SHA" in
  (*[!0-9a-f]*|'') printf 'invalid CANDIDATE_SHA\n' >&2; exit 1 ;;
esac
case "$PREVIOUS_SHA" in
  (*[!0-9a-f]*|'') printf 'invalid PREVIOUS_SHA\n' >&2; exit 1 ;;
esac
test "${#CANDIDATE_SHA}" -eq 40
test "${#PREVIOUS_SHA}" -eq 40
test -s "$PRODUCTION_DUMP"

suffix="${GITHUB_RUN_ID:-local}-${GITHUB_RUN_ATTEMPT:-1}"
network="sub2api-rehearsal-${suffix}"
postgres="sub2api-rehearsal-postgres-${suffix}"
redis="sub2api-rehearsal-redis-${suffix}"
candidate_image="sub2api:rehearsal-${CANDIDATE_SHA}"
previous_image="sub2api:rehearsal-${PREVIOUS_SHA}"
database_password="rehearsal-only-password"
active_app=""
migration_220_preexisting=false
migration_221_preexisting=false

cleanup() {
  if test -n "$active_app"; then
    docker rm -f "$active_app" >/dev/null 2>&1 || true
  fi
  docker rm -f "$postgres" "$redis" >/dev/null 2>&1 || true
  docker network rm "$network" >/dev/null 2>&1 || true
}
trap cleanup EXIT

build_image() {
  source_dir="$1"
  sha="$2"
  image="$3"
  version="$(tr -d '\r\n' < "$source_dir/backend/cmd/server/VERSION")"
  docker build \
    --build-arg "VERSION=$version" \
    --build-arg "COMMIT=$sha" \
    --build-arg "DATE=$(date -u '+%Y-%m-%dT%H:%M:%SZ')" \
    --label "org.opencontainers.image.revision=$sha" \
    -t "$image" "$source_dir"
  revision="$(docker image inspect --format '{{ index .Config.Labels "org.opencontainers.image.revision" }}' "$image")"
  test "$revision" = "$sha"
}

wait_for_postgres() {
  previous_start_time=""
  stable_checks=0
  for _ in $(seq 1 120); do
    if docker exec "$postgres" pg_isready -U sub2api -d sub2api >/dev/null 2>&1; then
      current_start_time="$(docker exec "$postgres" psql -U sub2api -d sub2api -Atqc \
        'SELECT pg_postmaster_start_time()' 2>/dev/null || true)"
      if test -n "$current_start_time" && test "$current_start_time" = "$previous_start_time"; then
        stable_checks=$((stable_checks + 1))
        if test "$stable_checks" -ge 2; then
          return 0
        fi
      else
        stable_checks=0
      fi
      previous_start_time="$current_start_time"
    else
      previous_start_time=""
      stable_checks=0
    fi
    sleep 1
  done
  printf 'isolated PostgreSQL did not reach a stable ready state\n' >&2
  return 1
}

assert_equal() {
  label="$1"
  expected="$2"
  actual="$3"
  if test "$actual" != "$expected"; then
    printf '%s mismatch: expected=%s actual=%s\n' "$label" "$expected" "$actual" >&2
    return 1
  fi
}

assert_query_equal() {
  label="$1"
  expected="$2"
  query="$3"
  actual="$(docker exec "$postgres" psql -U sub2api -d sub2api -v ON_ERROR_STOP=1 -Atqc "$query")"
  assert_equal "$label" "$expected" "$actual"
}

database_snapshot() {
  docker exec "$postgres" psql -U sub2api -d sub2api -Atqc \
    "SELECT (SELECT COUNT(*) FROM users) || ',' ||
            (SELECT COUNT(*) FROM api_keys) || ',' ||
            (SELECT COUNT(*) FROM accounts) || ',' ||
            (SELECT COUNT(*) FROM groups) || ',' ||
            (SELECT COUNT(*) FROM usage_logs) || ',' ||
            (SELECT COUNT(*) FROM image_logs);"
}

private_config_snapshot() {
  # Hash sensitive account credentials and the private group routing/config JSON
  # inside PostgreSQL. Only the digest leaves the isolated database container.
  docker exec "$postgres" psql -U sub2api -d sub2api -Atqc \
    "SELECT md5(
       COALESCE((
         SELECT string_agg(
           id::text || ':' || COALESCE(credentials::text, 'null') || ':' ||
           COALESCE((extra - 'codex_fingerprint_seed')::text, 'null'),
           E'\\n' ORDER BY id
         )
         FROM accounts
       ), '') || E'\\n--groups--\\n' || COALESCE((
         SELECT string_agg(
           id::text || ':' || platform || ':' ||
           COALESCE(
             (to_jsonb(groups) -> 'model_allowlist')::text,
             (to_jsonb(groups) -> 'models_list_config')::text,
             'null'
           ) || ':' ||
           COALESCE(reasoning_effort_mappings::text, 'null') || ':' ||
           COALESCE(model_routing::text, 'null') || ':' ||
           COALESCE(messages_dispatch_model_config::text, 'null'),
           E'\\n' ORDER BY id
         )
         FROM groups
       ), '')
     );"
}

schema_snapshot() {
  # Hash a normalized catalog projection. A raw pg_dump text hash is unstable
  # across restores because PostgreSQL can reorder internal metadata.
  docker exec "$postgres" psql -U sub2api -d sub2api -Atqc \
    "SELECT md5(
       COALESCE((
         SELECT string_agg(
           table_name || ':' || column_name || ':' || ordinal_position || ':' ||
           data_type || ':' || is_nullable || ':' || COALESCE(column_default, ''),
           E'\\n' ORDER BY table_name, ordinal_position
         )
         FROM information_schema.columns
         WHERE table_schema = 'public'
       ), '') || E'\\n--tables--\\n' || COALESCE((
         SELECT string_agg(table_name || ':' || table_type, E'\\n' ORDER BY table_name)
         FROM information_schema.tables
         WHERE table_schema = 'public'
       ), '') || E'\\n--migrations--\\n' || COALESCE((
         SELECT string_agg(filename, E'\\n' ORDER BY filename)
         FROM schema_migrations
       ), '')
     );"
}

video_price_snapshot() {
  scope="$1"
  table_name="$2"
  id_column="$3"
  model_prices_expression="${4:-video_model_prices}"
  case "$scope" in
    non-grok)
      platform_predicate="platform IS DISTINCT FROM 'grok' AND platform IS DISTINCT FROM 'composite'"
      ;;
    grok)
      platform_predicate="platform IN ('grok', 'composite')"
      ;;
    *)
      printf 'invalid video price snapshot scope: %s\n' "$scope" >&2
      return 1
      ;;
  esac
  docker exec "$postgres" psql -U sub2api -d sub2api -Atqc \
    "SELECT COALESCE(jsonb_agg(jsonb_build_array(${id_column}, platform, video_price_480p, video_price_720p, video_price_1080p, ${model_prices_expression}) ORDER BY ${id_column})::text, '[]') FROM ${table_name} WHERE ${platform_predicate} AND (video_price_480p IS NOT NULL OR video_price_720p IS NOT NULL OR video_price_1080p IS NOT NULL OR ${model_prices_expression} IS NOT NULL);"
}

video_model_prices_snapshot_expression() {
  if test "$(docker exec "$postgres" psql -U sub2api -d sub2api -Atqc \
    "SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = 'public' AND table_name = 'groups' AND column_name = 'video_model_prices';")" -eq 1; then
    printf 'video_model_prices'
  else
    # Older production dumps predate migration 217, so the column is not
    # available until the candidate applies that migration.
    printf 'NULL::jsonb'
  fi
}

group_pricing_snapshot() {
  docker exec "$postgres" psql -U sub2api -d sub2api -Atqc \
    "SELECT COALESCE(jsonb_agg(jsonb_build_array(id, long_context_pricing_enabled, model_pricing) ORDER BY id)::text, '[]') FROM groups;"
}

prepare_migration_220_rehearsal() {
  # A production dump from v0.1.173 has already applied migration 220. In that
  # case preserve and compare its existing backup table instead of inserting a
  # canary that the already-recorded migration can never see. Older dumps still
  # exercise the original backup-and-clear path with an isolated canary.
  if test "$(docker exec "$postgres" psql -U sub2api -d sub2api -Atqc \
    "SELECT COUNT(*) FROM schema_migrations WHERE filename = '220_clear_non_grok_video_generation_config.sql';")" -eq 1; then
    migration_220_preexisting=true
    assert_query_equal "preexisting migration 220 backup table" t \
      "SELECT to_regclass('public.groups_video_price_backup_220') IS NOT NULL;"
    return 0
  fi

  migration_220_preexisting=false
  docker exec "$postgres" psql -U sub2api -d sub2api -v ON_ERROR_STOP=1 -Atqc \
    "DROP TABLE IF EXISTS groups_video_price_backup_220;"
  docker exec "$postgres" psql -U sub2api -d sub2api -v ON_ERROR_STOP=1 -Atqc \
    "UPDATE groups
       SET video_price_480p = 0.987654
     WHERE id = (
       SELECT id FROM groups
       WHERE platform IS DISTINCT FROM 'grok'
         AND platform IS DISTINCT FROM 'composite'
       ORDER BY id
       LIMIT 1
     )
       AND video_price_480p IS NULL
       AND video_price_720p IS NULL
       AND video_price_1080p IS NULL;"
  test "$(docker exec "$postgres" psql -U sub2api -d sub2api -Atqc \
    "SELECT COUNT(*) FROM groups WHERE platform IS DISTINCT FROM 'grok' AND platform IS DISTINCT FROM 'composite' AND (video_price_480p IS NOT NULL OR video_price_720p IS NOT NULL OR video_price_1080p IS NOT NULL);")" -gt 0
}

restore_production_dump() {
  docker exec -i "$postgres" pg_restore \
    --exit-on-error \
    --clean \
    --if-exists \
    --create \
    --no-owner \
    --no-privileges \
    -U sub2api \
    -d postgres < "$PRODUCTION_DUMP"
}

disable_mutating_background_jobs() {
  # Upstream billing probes write account snapshots immediately on startup.
  # Disable them only in the isolated rehearsal database so the private
  # configuration digest measures migration behavior, not provider probes.
  docker exec "$postgres" psql -U sub2api -d sub2api -v ON_ERROR_STOP=1 -Atqc \
    "INSERT INTO settings (key, value, updated_at)
     VALUES ('upstream_billing_probe_settings', '{\"enabled\":false,\"interval_minutes\":30}', NOW())
     ON CONFLICT (key) DO UPDATE
       SET value = EXCLUDED.value, updated_at = EXCLUDED.updated_at;"
}

# Project the expected image policy after migration 246, including older dumps
# which do not yet have the opt-in per-image billing column.
image_policy_snapshot() {
  docker exec "$postgres" psql -U sub2api -d sub2api -Atqc \
    "SELECT md5(COALESCE(jsonb_agg(jsonb_build_array(id,
       platform,
       CASE WHEN platform IN ('gemini', 'antigravity') AND NOT EXISTS (
         SELECT 1 FROM schema_migrations WHERE filename = '246_enable_gemini_image_generation_groups.sql'
       ) THEN true ELSE allow_image_generation END,
       COALESCE((to_jsonb(groups) ->> 'image_count_billing')::boolean, false),
       image_price_1k, image_price_2k, image_price_4k,
       rate_multiplier, image_rate_independent, image_rate_multiplier
     ) ORDER BY id)::text, '[]')) FROM groups;"
}

validate_v0233_migrations() {
  assert_query_equal "8K usage migration applied once" 1 "SELECT count(*) FROM schema_migrations WHERE filename='254_allow_8k_image_usage.sql';"
  assert_query_equal "8K usage constraint retains mixed and video" 1 "SELECT count(*) FROM pg_constraint WHERE conrelid='public.usage_logs'::regclass AND conname='usage_logs_image_billing_size_check' AND pg_get_constraintdef(oid) LIKE '%8K%' AND pg_get_constraintdef(oid) LIKE '%mixed%' AND pg_get_constraintdef(oid) LIKE '%video%';"
}

validate_v0232_migrations() {
  assert_query_equal "8K migration applied once" 1 "SELECT COUNT(*) FROM schema_migrations WHERE filename='253_group_image_price_8k.sql';"
  assert_query_equal "8K price remains optional" 1 "SELECT COUNT(*) FROM information_schema.columns WHERE table_schema='public' AND table_name='groups' AND column_name='image_price_8k' AND is_nullable='YES' AND column_default IS NULL AND numeric_precision=20 AND numeric_scale=8;"
  assert_query_equal "existing groups have no 8K override" 0 "SELECT COUNT(*) FROM groups WHERE image_price_8k IS NOT NULL;"
}

validate_v0229_migrations() {
  assert_query_equal "Ollama Cloud provider migration applied exactly once" 1 \
    "SELECT COUNT(*) FROM schema_migrations WHERE filename = '243_ollama_cloud_channel_monitor_provider.sql';"
  assert_query_equal "provider constraints validated on both monitor tables" 2 \
    "SELECT COUNT(*) FROM pg_constraint WHERE convalidated AND contype = 'c'
     AND (conrelid, conname) IN (('public.channel_monitors'::regclass, 'channel_monitors_provider_check'),
       ('public.channel_monitor_request_templates'::regclass, 'channel_monitor_request_templates_provider_check'))
     AND pg_get_constraintdef(oid) LIKE '%ollama_cloud%';"
}

validate_v0226_migrations() {
  assert_query_equal "v0.2.26 cumulative migration records" 6 \
    "SELECT COUNT(*) FROM schema_migrations WHERE filename IN (
       '249_add_usage_logs_api_key_cost_index_notx.sql',
       '250_openai_cache_write_ttl.sql',
       '251_group_force_openai_ultrafast.sql',
       '251_group_usage_rollup_nonblocking_build.sql',
       '252_channel_pricing_ultrafast_multiplier.sql',
       '253_private_proxy_connection_revision.sql');"
  assert_query_equal "proxy connection revision trigger active" t \
    "SELECT EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid = 'public.proxies'::regclass
         AND tgname = 'proxies_track_connection_update' AND tgenabled IN ('O', 'A'));"
  assert_query_equal "usage cost covering index is valid" t \
    "SELECT COALESCE((SELECT indisvalid FROM pg_index WHERE indexrelid =
      to_regclass('public.idx_usage_logs_api_key_created_cost')), false);"
  assert_query_equal "new usage and channel pricing columns" 7 \
    "SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = 'public'
       AND ((table_name = 'usage_logs' AND column_name IN ('cache_creation_30m_tokens', 'cache_creation_12h_tokens'))
         OR (table_name = 'channel_model_pricing' AND column_name = 'ultrafast_multiplier')
         OR (table_name IN ('channel_model_pricing', 'channel_pricing_intervals',
               'channel_account_stats_model_pricing', 'channel_account_stats_pricing_intervals')
             AND column_name = 'cache_write_12h_price'));"
  assert_query_equal "forced Ultra Fast defaults to off" t \
    "SELECT COUNT(*) = 1 AND bool_and(is_nullable = 'NO' AND column_default = 'false')
      FROM information_schema.columns WHERE table_schema = 'public'
        AND table_name = 'groups' AND column_name = 'force_openai_ultrafast';"
  assert_query_equal "group rollup build tracking columns" 2 \
    "SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = 'public'
       AND table_name = 'usage_group_rollup_state' AND column_name IN ('building_until', 'build_dirty_from');"
}

validate_v0220_migrations() {
  assert_query_equal "v0.2.20 migration record" 1 \
    "SELECT COUNT(*) FROM schema_migrations WHERE filename = '249_mcp_oauth.sql';"
  assert_query_equal "MCP OAuth storage" t \
    "SELECT to_regclass('public.mcp_oauth_grants') IS NOT NULL
        AND to_regclass('public.mcp_oauth_codes') IS NOT NULL
        AND to_regclass('public.mcp_oauth_credentials') IS NOT NULL;"
}

validate_v0219_migrations() {
  assert_query_equal "v0.2.19 migration records" 3 \
    "SELECT COUNT(*) FROM schema_migrations WHERE filename IN (
       '246_enable_gemini_image_generation_groups.sql',
       '247_scoped_admin_api_keys.sql', '248_group_image_count_billing.sql');"
  assert_query_equal "scoped admin key hash and revocation storage" 4 \
    "SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = 'public'
       AND table_name = 'scoped_admin_api_keys'
       AND column_name IN ('key_hash', 'policy', 'revoked_at', 'deleted_at');"
  assert_query_equal "per-image billing defaults to opt-in" t \
    "SELECT COUNT(*) = 1 AND bool_and(is_nullable = 'NO' AND column_default = 'false')
     FROM information_schema.columns WHERE table_schema = 'public'
       AND table_name = 'groups' AND column_name = 'image_count_billing';"
  assert_equal "existing image access, billing mode, prices and multipliers" "$before_image_policy_snapshot" "$(image_policy_snapshot)"
}

validate_v0217_migrations() {
  assert_query_equal "v0.2.17 migration records" 5 \
    "SELECT COUNT(*) FROM schema_migrations WHERE filename IN (
      '242_drop_platform_check_constraints.sql', '242_group_i18n.sql',
      '243_gemini_cached_contents.sql', '244_gemini_cached_contents_channel_usage.sql',
      '245_gemini_cached_contents_mutation_lease.sql');"
  assert_query_equal "platform constraints replaced by application validation" 0 \
    "SELECT COUNT(*) FROM pg_constraint WHERE conname IN (
      'user_platform_quotas_platform_check', 'composite_model_routes_target_platform_check');"
  assert_query_equal "group locale storage" 1 \
    "SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = 'public'
       AND table_name = 'groups' AND column_name = 'i18n' AND data_type = 'jsonb'
       AND is_nullable = 'NO';"
  assert_query_equal "Gemini cache binding and recovery columns" 10 \
    "SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = 'public'
       AND table_name = 'gemini_cached_contents' AND column_name IN (
         'public_id', 'user_id', 'api_key_id', 'group_id', 'account_id', 'expire_time',
         'channel_usage', 'mutation_token', 'mutation_lease_until', 'deleted_at');"
  assert_query_equal "Gemini cache indexes" 4 \
    "SELECT COUNT(*) FROM pg_indexes WHERE schemaname = 'public'
       AND tablename = 'gemini_cached_contents' AND indexname IN (
         'idx_gemini_cached_contents_public_id', 'idx_gemini_cached_contents_api_key_active',
         'idx_gemini_cached_contents_account', 'idx_gemini_cached_contents_pending_mutation');"
  assert_query_equal "private image logs preserved" t \
    "SELECT to_regclass('public.image_logs') IS NOT NULL;"
}

validate_v021_migrations() {
  expected_migrations="$(docker exec "$postgres" psql -U sub2api -d sub2api -Atqc \
    "SELECT COUNT(*) FROM schema_migrations WHERE filename IN (
      '192_group_profit_control.sql',
      '193_group_profit_control_auth_cache_invalidation.sql',
      '194_add_usage_log_upstream_response_model.sql',
      '195_add_usage_log_upstream_model_mismatch_index_notx.sql',
      '194_channel_monitor_v2.sql',
      '195_channel_monitor_mode.sql',
      '196_channel_monitor_v2_ignored_error_categories.sql',
      '197_channel_monitor_v2_seed_popular_models.sql',
      '198_channel_monitor_v2_health_thresholds.sql',
      '199_channel_monitor_v2_fixed_rollups.sql',
      '200_channel_monitor_v2_rollup_permissions.sql',
      '201_channel_monitor_v2_refresh_5m.sql',
      '202_channel_monitor_v2_full_table_permissions.sql',
      '203_channel_monitor_v2_default_ignore_and_cache.sql',
      '204_channel_monitor_hide_throughput.sql',
      '205_channel_monitor_v2_reset_factory_cache_thresholds.sql',
      '206_channel_monitor_v2_privacy_defaults.sql',
      '217_group_video_model_prices.sql',
      '218_group_audio_voice_pricing.sql',
      '219_group_search_price_per_1k.sql',
      '220_clear_non_grok_video_generation_config.sql',
      '221_group_model_pricing.sql',
      '222_group_usage_daily_rollups.sql',
      '223_group_usage_rollup_timezone.sql',
      '224_user_platform_quotas_add_cn_providers.sql',
      '225_backfill_codex_fingerprint_seed.sql',
      '225_channel_model_time_pricing.sql',
      '226_add_usage_log_effective_model_indexes_notx.sql',
      '226_channel_monitor_quota_mode.sql',
      '227_composite_routes_add_cn_providers.sql',
      '228_channel_pricing_multipliers.sql',
      '229_plugins.sql',
      '230_plugin_artifacts.sql',
      '231_add_usage_log_native_compaction_v2.sql',
      '231_add_usage_log_requested_reasoning_effort.sql',
      '231_user_restrict_public_groups.sql',
      '232_add_usage_log_upstream_request_id.sql',
      '232_channel_cache_write_1h_pricing.sql',
      '232_group_force_openai_fast.sql',
      '232_group_reasoning_effort_over_limit.sql',
      '233_add_usage_log_upstream_request_id_index_notx.sql',
      '233_group_free_openai_fast.sql',
      '234_channel_max_reasoning_effort_multiplier.sql',
      '234_group_codex_models_manifest_config.sql'
    );")"
  assert_equal "v0.2.1 migration count" 44 "$expected_migrations"
  assert_query_equal "migration 220 backup table" t \
    "SELECT to_regclass('public.groups_video_price_backup_220') IS NOT NULL;"
  assert_equal "migration 220 non-Grok backup" "$before_non_grok_video_prices" \
    "$(video_price_snapshot non-grok groups_video_price_backup_220 group_id)"
  assert_equal "migration 220 Grok price preservation" "$before_grok_video_prices" \
    "$(video_price_snapshot grok groups id)"
  if test "$migration_220_preexisting" = true; then
    # The production database may have received legitimate non-Grok pricing
    # after migration 220 was applied. In that case verify this rehearsal did
    # not rewrite it; only a newly applied migration must clear those values.
    assert_equal "migration 220 existing non-Grok price preservation" \
      "$before_current_non_grok_video_prices" \
      "$(video_price_snapshot non-grok groups id)"
  else
    assert_query_equal "migration 220 non-Grok price clearing" 0 \
      "SELECT COUNT(*) FROM groups WHERE platform IS DISTINCT FROM 'grok' AND platform IS DISTINCT FROM 'composite' AND (video_price_480p IS NOT NULL OR video_price_720p IS NOT NULL OR video_price_1080p IS NOT NULL OR video_model_prices IS NOT NULL);"
  fi
  assert_query_equal "migration 221 group pricing columns" t \
    "SELECT COUNT(*) = 2
       AND bool_and(
         CASE
           WHEN column_name = 'long_context_pricing_enabled'
             THEN is_nullable = 'NO' AND column_default = 'true'
           WHEN column_name = 'model_pricing'
             THEN is_nullable = 'YES' AND column_default IS NULL
           ELSE FALSE
         END
       )
     FROM information_schema.columns
     WHERE table_schema = 'public'
       AND table_name = 'groups'
       AND column_name IN ('long_context_pricing_enabled', 'model_pricing');"
  if test "$migration_221_preexisting" = true; then
    assert_equal "migration 221 existing pricing preservation" "$before_group_pricing" \
      "$(group_pricing_snapshot)"
  else
    assert_query_equal "migration 221 long-context backfill" 0 \
      "SELECT COUNT(*) FROM groups WHERE long_context_pricing_enabled IS DISTINCT FROM TRUE;"
    assert_query_equal "migration 221 model pricing initialization" 0 \
      "SELECT COUNT(*) FROM groups WHERE model_pricing IS NOT NULL;"
  fi
  assert_query_equal "migrations 222-223 group usage rollups" t \
    "SELECT to_regclass('public.usage_group_daily_rollups') IS NOT NULL
       AND to_regclass('public.usage_group_rollup_state') IS NOT NULL
       AND EXISTS (
         SELECT 1 FROM information_schema.columns
         WHERE table_schema = 'public'
           AND table_name = 'usage_group_rollup_state'
           AND column_name = 'timezone_name'
       );"
  assert_query_equal "migration 225 channel time pricing" 1 \
    "SELECT COUNT(*) FROM information_schema.columns
     WHERE table_schema = 'public'
       AND table_name = 'channel_model_pricing'
       AND column_name = 'time_pricing';"
  assert_query_equal "migration 226 channel monitor quota mode" 3 \
    "SELECT COUNT(*) FROM information_schema.columns
     WHERE table_schema = 'public'
       AND ((table_name = 'channel_monitors' AND column_name IN ('check_mode', 'account_id'))
         OR (table_name = 'channel_monitor_histories' AND column_name = 'quota'));"
  assert_query_equal "migration 228 pricing multipliers" 6 \
    "SELECT COUNT(*) FROM information_schema.columns
     WHERE table_schema = 'public'
       AND ((table_name = 'channel_model_pricing' AND column_name IN ('fast_multiplier', 'flex_multiplier'))
         OR (table_name = 'channel_pricing_intervals' AND column_name IN ('input_multiplier', 'output_multiplier', 'cache_write_multiplier', 'cache_read_multiplier')));"
  assert_query_equal "migrations 229-230 plugin storage" t \
    "SELECT to_regclass('public.sub2api_plugin_installations') IS NOT NULL
       AND to_regclass('public.sub2api_plugin_bindings') IS NOT NULL
       AND EXISTS (
         SELECT 1 FROM information_schema.columns
         WHERE table_schema = 'public'
           AND table_name = 'sub2api_plugin_installations'
           AND column_name = 'artifact_data'
       );"
  assert_query_equal "migration 231 usage metadata" 2 \
    "SELECT COUNT(*) FROM information_schema.columns
     WHERE table_schema = 'public'
       AND table_name = 'usage_logs'
       AND column_name IN ('native_compaction_v2', 'requested_reasoning_effort');"
  assert_query_equal "migration 231 public-group restriction" t \
    "SELECT COUNT(*) = 1 AND bool_and(is_nullable = 'NO' AND column_default = 'false')
     FROM information_schema.columns
     WHERE table_schema = 'public'
       AND table_name = 'users'
       AND column_name = 'restrict_public_groups';"
  assert_query_equal "migrations 232-233 upstream request ID" t \
    "SELECT EXISTS (
       SELECT 1 FROM information_schema.columns
       WHERE table_schema = 'public'
         AND table_name = 'usage_logs'
         AND column_name = 'upstream_request_id'
     ) AND EXISTS (
       SELECT 1 FROM pg_indexes
       WHERE schemaname = 'public'
         AND indexname = 'idx_usage_logs_upstream_request_id'
     );"
  assert_query_equal "migration 232 cache-write 1h pricing" 4 \
    "SELECT COUNT(*) FROM information_schema.columns
     WHERE table_schema = 'public'
       AND column_name = 'cache_write_1h_price'
       AND table_name IN (
         'channel_model_pricing',
         'channel_pricing_intervals',
         'channel_account_stats_model_pricing',
         'channel_account_stats_pricing_intervals'
       );"
  assert_query_equal "migrations 232-234 group OpenAI policies" 4 \
    "SELECT COUNT(*) FROM information_schema.columns
     WHERE table_schema = 'public'
       AND table_name = 'groups'
       AND column_name IN (
         'force_openai_fast',
         'free_openai_fast',
         'max_reasoning_effort_over_limit',
         'codex_models_manifest_config'
       );"
  assert_query_equal "migration 234 max-reasoning multiplier" t \
    "SELECT EXISTS (
       SELECT 1 FROM information_schema.columns
       WHERE table_schema = 'public'
         AND table_name = 'channel_model_pricing'
         AND column_name = 'max_reasoning_effort_multiplier'
     ) AND EXISTS (
       SELECT 1 FROM pg_constraint
       WHERE conname = 'chk_channel_model_pricing_max_reasoning_effort_multiplier_positive'
     );"
}

run_application() {
  image="$1"
  sha="$2"
  phase="$3"
  active_app="sub2api-rehearsal-app-${phase}-${suffix}"
  # Token refresh mutates OAuth credentials/error metadata. The rehearsal
  # must validate migrations against a stable database snapshot instead of
  # performing provider work on the isolated, intentionally offline network.
  docker run -d \
    --name "$active_app" \
    --network "$network" \
    --security-opt no-new-privileges:true \
    -e AUTO_SETUP=true \
    -e SERVER_HOST=0.0.0.0 \
    -e SERVER_PORT=8080 \
    -e SERVER_MODE=release \
    -e RUN_MODE=simple \
    -e DASHBOARD_AGGREGATION_ENABLED=false \
    -e USAGE_CLEANUP_ENABLED=false \
    -e TOKEN_REFRESH_ENABLED=false \
    -e DATABASE_HOST="$postgres" \
    -e DATABASE_PORT=5432 \
    -e DATABASE_USER=sub2api \
    -e DATABASE_PASSWORD="$database_password" \
    -e DATABASE_DBNAME=sub2api \
    -e DATABASE_SSLMODE=disable \
    -e REDIS_HOST="$redis" \
    -e REDIS_PORT=6379 \
    -e JWT_SECRET=rehearsal-only-jwt-secret-32-bytes-minimum \
    -e TOTP_ENCRYPTION_KEY=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef \
    "$image" >/dev/null

  for _ in $(seq 1 90); do
    if docker exec "$active_app" wget -q -T 5 -O /dev/null http://127.0.0.1:8080/health; then
      build_info="$(docker exec "$active_app" /app/sub2api -version 2>&1)"
      printf '%s\n' "$build_info" | grep -F "commit: ${sha}"
      # ImageLogService is a required Wire dependency: the candidate refuses
      # to initialize when it is missing. Reaching /health therefore proves
      # the startup contract without depending on a fixed log output format.
      docker rm -f "$active_app" >/dev/null
      active_app=""
      return 0
    fi
    if test "$(docker inspect --format '{{.State.Running}}' "$active_app" 2>/dev/null || true)" != true; then
      break
    fi
    sleep 2
  done
  return 1
}

report_application_failure() {
  image="$1"
  phase="$2"
  printf 'application health check failed: phase=%s image=%s\n' "$phase" "$image" >&2
  docker inspect --format \
    'container={{.Name}} running={{.State.Running}} status={{.State.Status}} exit_code={{.State.ExitCode}} error={{printf "%q" .State.Error}} started={{.State.StartedAt}} finished={{.State.FinishedAt}}' \
    "$active_app" >&2 || true
  docker inspect --format 'entrypoint={{json .Config.Entrypoint}} cmd={{json .Config.Cmd}}' \
    "$active_app" >&2 || true
  docker ps -a --filter "name=$active_app" --no-trunc >&2 || true
  docker logs --timestamps "$active_app" >&2 || true
}

run_application_checked() {
  image="$1"
  sha="$2"
  phase="$3"
  if run_application "$image" "$sha" "$phase"; then
    return 0
  fi
  report_application_failure "$image" "$phase"
  return 1
}

build_image "$CANDIDATE_DIR" "$CANDIDATE_SHA" "$candidate_image"
build_image "$PREVIOUS_DIR" "$PREVIOUS_SHA" "$previous_image"

docker network create --internal "$network" >/dev/null
docker run -d \
  --name "$postgres" \
  --network "$network" \
  -e POSTGRES_USER=sub2api \
  -e POSTGRES_PASSWORD="$database_password" \
  -e POSTGRES_DB=sub2api \
  postgres:18-alpine >/dev/null
docker run -d --name "$redis" --network "$network" redis:8-alpine >/dev/null
wait_for_postgres

restore_production_dump
disable_mutating_background_jobs
prepare_migration_220_rehearsal
migration_221_preexisting=false
if test "$(docker exec "$postgres" psql -U sub2api -d sub2api -Atqc \
  "SELECT COUNT(*) FROM schema_migrations WHERE filename = '221_group_model_pricing.sql';")" -eq 1; then
  migration_221_preexisting=true
fi

before_snapshot="$(database_snapshot)"
before_private_config_snapshot="$(private_config_snapshot)"
before_schema_snapshot="$(schema_snapshot)"
before_image_policy_snapshot="$(image_policy_snapshot)"
before_migrations="$(docker exec "$postgres" psql -U sub2api -d sub2api -Atqc 'SELECT COUNT(*) FROM schema_migrations;')"
before_video_model_prices_expression="$(video_model_prices_snapshot_expression)"
if test "$migration_220_preexisting" = true; then
  before_non_grok_video_prices="$(video_price_snapshot non-grok groups_video_price_backup_220 group_id)"
  before_current_non_grok_video_prices="$(video_price_snapshot non-grok groups id)"
else
  before_non_grok_video_prices="$(video_price_snapshot non-grok groups id "NULL::jsonb")"
  before_current_non_grok_video_prices='[]'
fi
if test "$migration_221_preexisting" = true; then
  before_group_pricing="$(group_pricing_snapshot)"
else
  before_group_pricing='[]'
fi
before_grok_video_prices="$(video_price_snapshot grok groups id "$before_video_model_prices_expression")"

run_application_checked "$candidate_image" "$CANDIDATE_SHA" candidate-first
after_upgrade_snapshot="$(database_snapshot)"
assert_equal "candidate-first row snapshot" "$before_snapshot" "$after_upgrade_snapshot"
assert_equal "candidate-first private config digest" "$before_private_config_snapshot" "$(private_config_snapshot)"
assert_query_equal "migration 191 record" 1 \
  "SELECT COUNT(*) FROM schema_migrations WHERE filename = '191_passkey_credentials.sql';"
assert_query_equal "migration 191 passkey tables" t \
  "SELECT to_regclass('public.passkey_user_handles') IS NOT NULL AND to_regclass('public.passkey_credentials') IS NOT NULL;"
validate_v021_migrations
validate_v0217_migrations
validate_v0219_migrations
validate_v0220_migrations
validate_v0226_migrations
validate_v0229_migrations
validate_v0232_migrations
validate_v0233_migrations

after_migrations="$(docker exec "$postgres" psql -U sub2api -d sub2api -Atqc 'SELECT COUNT(*) FROM schema_migrations;')"
if git -C "$CANDIDATE_DIR" diff --quiet "$PREVIOUS_SHA" "$CANDIDATE_SHA" -- backend/migrations; then
  assert_equal "migration count without migration changes" "$before_migrations" "$after_migrations"
else
  if ! test "$after_migrations" -gt "$before_migrations"; then
    printf 'migration count did not increase: before=%s after=%s\n' "$before_migrations" "$after_migrations" >&2
    exit 1
  fi
fi

run_application_checked "$previous_image" "$PREVIOUS_SHA" previous-rollback
assert_equal "previous rollback row snapshot" "$before_snapshot" "$(database_snapshot)"
assert_equal "previous rollback private config digest" "$before_private_config_snapshot" "$(private_config_snapshot)"

# A real database rollback means restoring the pre-upgrade dump, not only
# proving that the old binary can tolerate the forward-migrated schema.
restore_production_dump
disable_mutating_background_jobs
prepare_migration_220_rehearsal
assert_equal "restored database row snapshot" "$before_snapshot" "$(database_snapshot)"
assert_equal "restored migration count" "$before_migrations" \
  "$(docker exec "$postgres" psql -U sub2api -d sub2api -Atqc 'SELECT COUNT(*) FROM schema_migrations;')"
assert_equal "restored schema snapshot" "$before_schema_snapshot" "$(schema_snapshot)"
assert_equal "restored private config digest" "$before_private_config_snapshot" "$(private_config_snapshot)"
run_application_checked "$previous_image" "$PREVIOUS_SHA" previous-restored
assert_equal "previous restored row snapshot" "$before_snapshot" "$(database_snapshot)"
assert_equal "previous restored private config digest" "$before_private_config_snapshot" "$(private_config_snapshot)"

run_application_checked "$candidate_image" "$CANDIDATE_SHA" candidate-second
assert_equal "candidate-second row snapshot" "$before_snapshot" "$(database_snapshot)"
assert_equal "candidate-second private config digest" "$before_private_config_snapshot" "$(private_config_snapshot)"
validate_v021_migrations
validate_v0217_migrations
validate_v0219_migrations
validate_v0220_migrations
validate_v0226_migrations
validate_v0229_migrations
validate_v0232_migrations
validate_v0233_migrations
assert_query_equal "invalid database indexes" 0 \
  "SELECT COUNT(*) FROM pg_index WHERE NOT indisvalid;"

printf 'database rehearsal passed: previous=%s candidate=%s rows=%s migrations=%s->%s\n' \
  "$PREVIOUS_SHA" "$CANDIDATE_SHA" "$before_snapshot" "$before_migrations" "$after_migrations"
