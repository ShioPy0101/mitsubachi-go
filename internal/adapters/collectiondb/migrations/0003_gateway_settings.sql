CREATE TABLE ai_gateway_settings (
    id integer PRIMARY KEY CHECK (id = 1),
    request_limit integer NOT NULL CHECK (request_limit >= 0),
    monthly_limit_micro_usd bigint CHECK (monthly_limit_micro_usd > 0),
    daily_audio_ms_limit bigint CHECK (daily_audio_ms_limit > 0),
    daily_gemini_call_limit integer CHECK (daily_gemini_call_limit > 0),
    requests_per_minute integer CHECK (requests_per_minute > 0),
    maximum_concurrency integer CHECK (maximum_concurrency > 0)
);

INSERT INTO ai_gateway_settings (id, request_limit) VALUES (1, 20);
