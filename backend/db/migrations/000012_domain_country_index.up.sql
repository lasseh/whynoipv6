-- =============================================================================
-- 000012_domain_country_index.up.sql — a country's domains, unranked and
-- disabled ones included
--
-- idx_domain_country is partial (rank IS NOT NULL AND NOT disabled), so the
-- country changelog, which covers every domain of the country, could not use
-- it and seq-scanned domain.
-- =============================================================================

CREATE INDEX idx_domain_country_all ON domain (country_id);
