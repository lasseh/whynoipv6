-- db/query/changelog.sql — changelog read surface (07-api.md §4.8).
-- The paginating global + per-domain feeds are builder-built in
-- internal/postgres/changeloglist.go (05-schema §10.2 — one seek builder
-- derives both walk directions); the scoped country/campaign feeds below
-- are capped to the latest-50 recent window (OPEN-15 guardrail) and stay
-- sqlc. The 90-day ts floor makes the window real: without it a sparse
-- scope walks past the 60d columnstore boundary (no btree there) and can
-- decompress the whole forever-retained table.

--
-- Run it through postgres.ChangelogByCountry, not the generated method: the
-- right plan depends on the country, and a cached one walks the whole window.
-- name: ChangelogByCountry :many
SELECT cl.ts, d.host, cl.field, cl.old_value, cl.new_value
FROM changelog cl JOIN domain d ON d.id = cl.domain_id
WHERE d.country_id = @country_id
  AND cl.ts >= now() - INTERVAL '90 days'
ORDER BY cl.ts DESC, cl.domain_id DESC, cl.field DESC
LIMIT 50;

-- name: ChangelogByCampaign :many
SELECT cl.ts, d.host, cl.field, cl.old_value, cl.new_value
FROM changelog cl
JOIN domain d ON d.id = cl.domain_id
JOIN campaign_domain cd ON cd.domain_id = cl.domain_id AND cd.campaign_id = @campaign_id
WHERE cl.ts >= now() - INTERVAL '90 days'
ORDER BY cl.ts DESC, cl.domain_id DESC, cl.field DESC
LIMIT 50;

-- The ?scope=campaign global feed (07 §4.8): transitions of domains in ANY
-- campaign. Walks the global ts index and stops at 50 members. The set is
-- about 1% of all domains, so that is a few thousand rows; reading each
-- member's own history instead decompressed every member's old chunks.
-- Same latest-50 recent-window cap as the other scoped feeds.
-- name: ChangelogAnyCampaign :many
SELECT cl.ts, d.host, cl.field, cl.old_value, cl.new_value
FROM changelog cl JOIN domain d ON d.id = cl.domain_id
WHERE cl.ts >= now() - INTERVAL '90 days'
  AND EXISTS (SELECT 1 FROM campaign_domain cd WHERE cd.domain_id = cl.domain_id)
ORDER BY cl.ts DESC, cl.domain_id DESC, cl.field DESC
LIMIT 50;

-- name: CampaignHasMember :one
SELECT EXISTS(
  SELECT 1 FROM campaign_domain WHERE campaign_id = @campaign_id AND domain_id = @domain_id
)::bool;

-- The daily transition roll-up behind GET /stats/changes (000009).
--
-- field = 'base' is the correctness core, not a default. changelog carries one
-- row per confirmed dimension transition (base|www|ns|mx|conn|resources), so
-- an unfiltered count multiplies a single adoption across several rows — and
-- worse, biases gained against lost, because shadowTransition suppresses the
-- conn/resources -> not_applicable rows that mirror a loss but not their gain
-- path. base is what "gained IPv6" means and what stats_global_daily
-- .base_supported counts.
-- name: StatsChangesRange :many
SELECT day::timestamptz AS day, gained, lost
FROM changelog_daily
WHERE field = 'base'
  AND day >= @from_day::timestamptz AND day <= @to_day::timestamptz
ORDER BY day ASC;

-- name: ChangelogMaxTS :one
SELECT COALESCE(max(ts), 'epoch'::timestamptz)::timestamptz FROM changelog;

-- The §4.9 confirmed-trajectory replay: the full transition history of one
-- domain, ascending, reconstructed API-side (never raw scan observations).
-- name: ChangelogReplay :many
SELECT ts, field, old_value, new_value FROM changelog
WHERE domain_id = @domain_id ORDER BY ts ASC, field ASC;

-- The §4.9 latency overlay: last scan measurement per day — the only value
-- history takes from the scan hypertable.
-- name: ScanLatencyDaily :many
SELECT DISTINCT ON (ts::date) ts::date AS day, latency_v4_ms, latency_v6_ms
FROM scan
WHERE domain_id = @domain_id AND ts >= @from_ts::TIMESTAMPTZ AND ts < @to_ts::TIMESTAMPTZ
ORDER BY ts::date, ts DESC;

