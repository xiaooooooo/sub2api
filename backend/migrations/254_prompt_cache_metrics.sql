ALTER TABLE usage_logs ADD COLUMN IF NOT EXISTS prompt_cache jsonb;
