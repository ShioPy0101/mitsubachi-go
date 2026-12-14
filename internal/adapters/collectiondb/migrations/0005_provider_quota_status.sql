-- The Gateway's latest provider quota report, written by the audio worker for
-- the system administrator's view. It holds limits and counts, never content.
-- ai_gateway_settings is no longer read; it is dropped after Rails stops
-- editing it.
CREATE TABLE ai_provider_quota_status (
    id integer PRIMARY KEY CHECK (id = 1),
    report jsonb NOT NULL,
    observed_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL
);
