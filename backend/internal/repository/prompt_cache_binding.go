package repository

import (
	"context"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

var promptBindingScript = redis.NewScript(`
local value = redis.call('GET', KEYS[1]) or ''
if value == '' and ARGV[2] ~= '' then
  redis.call('SET', KEYS[1], ARGV[2], 'PX', ARGV[3])
  return ARGV[2]
end
if ARGV[2] ~= '' and value == ARGV[1] then
  redis.call('SET', KEYS[1], ARGV[2], 'PX', ARGV[3])
  return ARGV[2]
end
if value ~= '' and ARGV[2] == '' then redis.call('PEXPIRE', KEYS[1], ARGV[3]) end
return value
`)

var promptFailureScript = redis.NewScript(`
local now_parts = redis.call('TIME')
local now = tonumber(now_parts[1]) * 1000 + math.floor(tonumber(now_parts[2]) / 1000)
local field = ARGV[1]
if ARGV[2] == '1' then
  local previous = tonumber(redis.call('HGET', KEYS[1], field .. ':at') or '0')
  local count = tonumber(redis.call('HGET', KEYS[1], field) or '0')
  if previous == 0 or now - previous > tonumber(ARGV[4]) then count = 0 end
  count = count + 1
  redis.call('HSET', KEYS[1], field, count, field .. ':at', now)
  redis.call('PEXPIRE', KEYS[1], tonumber(ARGV[4]) * 2)
else
  redis.call('HDEL', KEYS[1], field, field .. ':at')
  return 0
end
for i = 5, #ARGV do
  local member = ARGV[i]
  local member_count = tonumber(redis.call('HGET', KEYS[1], member) or '0')
  local member_at = tonumber(redis.call('HGET', KEYS[1], member .. ':at') or '0')
  if member_count < tonumber(ARGV[3]) or member_at == 0 or now - member_at > tonumber(ARGV[4]) then
    return 0
  end
end
return 1
`)

var promptColdStartReleaseScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('DEL', KEYS[1])
end
return 0
`)

func (c *gatewayCache) PromptBinding(ctx context.Context, key, expected, replacement string, ttl time.Duration) (string, error) {
	return promptBindingScript.Run(ctx, c.rdb, []string{"prompt_cache:v1:" + key}, expected, replacement, ttl.Milliseconds()).Text()
}

func (c *gatewayCache) PromptFailure(ctx context.Context, key string, accountID int64, hard bool, members []int64, threshold int, window time.Duration) (bool, error) {
	mode := "0"
	if hard {
		mode = "1"
	}
	args := []any{strconv.FormatInt(accountID, 10), mode, threshold, window.Milliseconds()}
	for _, member := range members {
		args = append(args, strconv.FormatInt(member, 10))
	}
	value, err := promptFailureScript.Run(ctx, c.rdb, []string{"prompt_cache:failure:v1:" + key}, args...).Int()
	return value == 1, err
}

func (c *gatewayCache) AcquirePromptColdStart(ctx context.Context, key, owner string, ttl time.Duration) (bool, error) {
	return c.rdb.SetNX(ctx, "prompt_cache:cold:v1:"+key, owner, ttl).Result()
}

func (c *gatewayCache) PromptColdStartActive(ctx context.Context, key string) (bool, error) {
	count, err := c.rdb.Exists(ctx, "prompt_cache:cold:v1:"+key).Result()
	return count > 0, err
}

func (c *gatewayCache) ReleasePromptColdStart(ctx context.Context, key, owner string) error {
	return promptColdStartReleaseScript.Run(ctx, c.rdb, []string{"prompt_cache:cold:v1:" + key}, owner).Err()
}
