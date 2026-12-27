-- Run only after all instances have reverted to a version without the column.
ALTER TABLE usage_logs DROP COLUMN IF EXISTS prompt_cache;
