ALTER TABLE ai_devkit_gateway_settings RENAME TO ai_gateway_settings;

ALTER TABLE ai_gateway_settings
    ADD COLUMN monthly_limit_micro_usd bigint CHECK (monthly_limit_micro_usd > 0),
    ADD COLUMN daily_audio_ms_limit bigint CHECK (daily_audio_ms_limit > 0),
    ADD COLUMN daily_gemini_call_limit integer CHECK (daily_gemini_call_limit > 0),
    ADD COLUMN requests_per_minute integer CHECK (requests_per_minute > 0),
    ADD COLUMN maximum_concurrency integer CHECK (maximum_concurrency > 0);
