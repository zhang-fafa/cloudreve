package interact

import (
	"crypto/sha1"
	"encoding/hex"
	"math/rand"
	"strings"
	"sync"
	"time"

	"github.com/cloudreve/Cloudreve/v4/pkg/cache"
	"github.com/gomodule/redigo/redis"
)

// operateScript atomically performs "check duplicate -> write relation ->
// update counter". Its return value is the contract with the service layer:
// 1 = state changed, 0 = duplicate/no-op, -1 = invalid action.
const operateScript = `
local relationKey = KEYS[1]
local countKey = KEYS[2]
local op = tonumber(ARGV[1])
local userId = ARGV[2]

if op == 1 then
    if redis.call('SISMEMBER', relationKey, userId) == 1 then
        return 0
    end
    redis.call('SADD', relationKey, userId)
    redis.call('INCR', countKey)
    redis.call('EXPIRE', relationKey, 604800)
    redis.call('EXPIRE', countKey, 604800)
    return 1
elseif op == 0 then
    if redis.call('SISMEMBER', relationKey, userId) == 0 then
        return 0
    end
    redis.call('SREM', relationKey, userId)
    local remaining = redis.call('DECR', countKey)
    if remaining < 0 then
        redis.call('SET', countKey, 0, 'EX', 604800)
    end
    return 1
else
    return -1
end
`

var operateScriptSHA = sha1Hex(operateScript)

type likeCache struct {
	conn       func() (redis.Conn, error)
	scriptOnce sync.Once
	scriptSHA  string
}

var (
	likeCachesMu sync.Mutex
	likeCaches   = make(map[*cache.RedisStore]*likeCache)
)

// newLikeCache returns a Redis backed cache when Redis is configured. The
// instance is reused for the same store so the Lua script is loaded once per
// process instead of once per request. When the KV driver is the in-memory memo
// store, the second return value is false and callers fall back to the database.
func newLikeCache(kv cache.Driver) (*likeCache, bool) {
	store, ok := kv.(*cache.RedisStore)
	if !ok {
		return nil, false
	}

	likeCachesMu.Lock()
	defer likeCachesMu.Unlock()

	if cached, ok := likeCaches[store]; ok {
		return cached, true
	}

	cached := &likeCache{
		conn: func() (redis.Conn, error) {
			conn := store.Conn()
			if err := conn.Err(); err != nil {
				conn.Close()
				return nil, err
			}
			return conn, nil
		},
	}
	likeCaches[store] = cached

	return cached, true
}

func (c *likeCache) operate(bizType string, itemID int64, userID, action int) (int64, error) {
	conn, err := c.conn()
	if err != nil {
		return 0, err
	}
	defer conn.Close()

	c.scriptOnce.Do(func() {
		if _, err := conn.Do("SCRIPT", "LOAD", operateScript); err == nil {
			c.scriptSHA = operateScriptSHA
		}
	})

	args := []any{relationKey(bizType, itemID), countKey(bizType, itemID), action, userID}
	if c.scriptSHA != "" {
		result, err := redis.Int64(conn.Do("EVALSHA", append([]any{c.scriptSHA, 2}, args...)...))
		if err == nil {
			return result, nil
		}

		if !isNoScriptError(err) {
			return 0, err
		}
	}

	return redis.Int64(conn.Do("EVAL", append([]any{operateScript, 2}, args...)...))
}

// status returns (liked, cached, error). cached=false means the relationship
// of this item has not been loaded into Redis yet and the caller should rebuild
// it from the database.
func (c *likeCache) status(bizType string, itemID int64, userID int) (bool, bool, error) {
	conn, err := c.conn()
	if err != nil {
		return false, false, err
	}
	defer conn.Close()

	relationExists, err := redis.Bool(conn.Do("EXISTS", relationKey(bizType, itemID)))
	if err != nil {
		return false, false, err
	}

	loaded, err := redis.Bool(conn.Do("EXISTS", relationLoadedMarkerKey(bizType, itemID)))
	if err != nil {
		return false, false, err
	}

	if !relationExists && !loaded {
		return false, false, nil
	}

	liked, err := redis.Bool(conn.Do("SISMEMBER", relationKey(bizType, itemID), userID))
	return liked, true, err
}

// relationReady reports whether the item's relation set AND counter have been
// warmed. The counter check matters: an increment on a missing counter key
// starts from 1, which would overwrite the real number of likes.
func (c *likeCache) relationReady(bizType string, itemID int64) (bool, error) {
	conn, err := c.conn()
	if err != nil {
		return false, err
	}
	defer conn.Close()

	loaded, err := redis.Bool(conn.Do("EXISTS", relationLoadedMarkerKey(bizType, itemID)))
	if err != nil || !loaded {
		return false, err
	}

	return redis.Bool(conn.Do("EXISTS", countKey(bizType, itemID)))
}

// backfillRelation rebuilds the relation set and counter for an item from the
// database. The loaded marker avoids repeatedly querying an item with no likes
// (an empty Redis Set cannot exist).
func (c *likeCache) backfillRelation(bizType string, itemID int64, likerIDs []int, count int64) error {
	conn, err := c.conn()
	if err != nil {
		return err
	}
	defer conn.Close()

	if len(likerIDs) > 0 {
		if _, err := conn.Do("SADD", redis.Args{}.Add(relationKey(bizType, itemID)).AddFlat(likerIDs)...); err != nil {
			return err
		}
		if _, err := conn.Do("EXPIRE", relationKey(bizType, itemID), cacheTTLWithJitter()); err != nil {
			return err
		}
	}

	if _, err := conn.Do("SET", relationLoadedMarkerKey(bizType, itemID), 1, "EX", likeCacheTTL); err != nil {
		return err
	}

	return c.setCountIfAbsent(bizType, itemID, count)
}

func (c *likeCache) count(bizType string, itemID int64) (int64, bool, error) {
	conn, err := c.conn()
	if err != nil {
		return 0, false, err
	}
	defer conn.Close()

	count, err := redis.Int64(conn.Do("GET", countKey(bizType, itemID)))
	if err == redis.ErrNil {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}

	return count, true, nil
}

// setCountIfAbsent only writes the counter when the key is missing. Values read
// from the database may lag behind the live counter, so they must never
// overwrite a counter that a like/unlike has already updated.
func (c *likeCache) setCountIfAbsent(bizType string, itemID int64, count int64) error {
	if count < 0 {
		count = 0
	}

	conn, err := c.conn()
	if err != nil {
		return err
	}
	defer conn.Close()

	_, err = conn.Do("SET", countKey(bizType, itemID), count, "EX", cacheTTLWithJitter(), "NX")
	return err
}

func (c *likeCache) addUserLike(userID int, bizType string, itemID int64, likedAt time.Time) error {
	conn, err := c.conn()
	if err != nil {
		return err
	}
	defer conn.Close()

	key := userLikeKey(userID)
	if _, err := conn.Do("ZADD", key, likedAt.UnixMilli(), userLikeMember(bizType, itemID)); err != nil {
		return err
	}

	// Keep only the newest userLikeListLimit entries; older pages come from DB.
	if _, err := conn.Do("ZREMRANGEBYRANK", key, 0, -(userLikeListLimit + 1)); err != nil {
		return err
	}

	_, err = conn.Do("EXPIRE", key, cacheTTLWithJitter())
	return err
}

func (c *likeCache) removeUserLike(userID int, bizType string, itemID int64) error {
	conn, err := c.conn()
	if err != nil {
		return err
	}
	defer conn.Close()

	_, err = conn.Do("ZREM", userLikeKey(userID), userLikeMember(bizType, itemID))
	return err
}

// userLikePage returns up to size entries in reverse chronological order. The
// third return value reports whether the cached list is authoritative; when the
// list was never loaded from the database it is false and the caller should
// query the database instead.
func (c *likeCache) userLikePage(userID, offset, size int) ([]userLikeEntry, int, bool, error) {
	conn, err := c.conn()
	if err != nil {
		return nil, 0, false, err
	}
	defer conn.Close()

	key := userLikeKey(userID)
	loaded, err := redis.Bool(conn.Do("EXISTS", userLikeLoadedMarkerKey(userID)))
	if err != nil {
		return nil, 0, false, err
	}
	if !loaded {
		return nil, 0, false, nil
	}

	total, err := redis.Int(conn.Do("ZCARD", key))
	if err != nil {
		return nil, 0, false, err
	}

	if total >= userLikeListLimit && offset >= userLikeListLimit {
		// The cached list only keeps the newest entries; older pages must be
		// served from the database.
		return nil, total, false, nil
	}

	if offset >= total {
		return nil, total, true, nil
	}

	values, err := redis.Values(conn.Do("ZREVRANGE", key, offset, offset+size-1, "WITHSCORES"))
	if err != nil {
		return nil, total, false, err
	}

	entries := make([]userLikeEntry, 0, len(values)/2)
	for i := 0; i+1 < len(values); i += 2 {
		member, err := redis.String(values[i], nil)
		if err != nil {
			continue
		}

		score, err := redis.Int64(values[i+1], nil)
		if err != nil {
			continue
		}

		bizType, itemID, ok := splitUserLikeMember(member)
		if !ok {
			continue
		}

		entries = append(entries, userLikeEntry{
			BizType: bizType,
			ItemID:  itemID,
			LikedAt: time.UnixMilli(score),
		})
	}

	return entries, total, true, nil
}

func (c *likeCache) userLikeLoaded(userID int) (bool, error) {
	conn, err := c.conn()
	if err != nil {
		return false, err
	}
	defer conn.Close()

	return redis.Bool(conn.Do("EXISTS", userLikeLoadedMarkerKey(userID)))
}

func (c *likeCache) markUserLikeLoaded(userID int) error {
	conn, err := c.conn()
	if err != nil {
		return err
	}
	defer conn.Close()

	// The marker expires slightly before the ZSet (which uses a longer, jittered
	// TTL) so a truncated list is reloaded instead of being trusted.
	_, err = conn.Do("SET", userLikeLoadedMarkerKey(userID), 1, "EX", likeCacheTTL)
	return err
}

func (c *likeCache) backfillUserLike(userID int, entries []userLikeEntry) error {
	if len(entries) == 0 {
		return nil
	}

	conn, err := c.conn()
	if err != nil {
		return err
	}
	defer conn.Close()

	key := userLikeKey(userID)
	// NX keeps scores written by live like events, which are newer than the
	// timestamps reconstructed from the database.
	args := redis.Args{}.Add(key).Add("NX")
	for _, entry := range entries {
		args = args.Add(entry.LikedAt.UnixMilli()).Add(userLikeMember(entry.BizType, entry.ItemID))
	}

	if _, err := conn.Do("ZADD", args...); err != nil {
		return err
	}

	if _, err := conn.Do("ZREMRANGEBYRANK", key, 0, -(userLikeListLimit + 1)); err != nil {
		return err
	}

	_, err = conn.Do("EXPIRE", key, cacheTTLWithJitter())
	return err
}

// counts batch-loads counters for the given item IDs. Missing counters are
// returned separately so the caller can fall back to the database.
func (c *likeCache) counts(bizType string, itemIDs []int64) (map[int64]int64, []int64, error) {
	if len(itemIDs) == 0 {
		return map[int64]int64{}, nil, nil
	}

	conn, err := c.conn()
	if err != nil {
		return nil, nil, err
	}
	defer conn.Close()

	args := redis.Args{}
	for _, itemID := range itemIDs {
		args = args.Add(countKey(bizType, itemID))
	}

	values, err := redis.Values(conn.Do("MGET", args...))
	if err != nil {
		return nil, nil, err
	}

	result := make(map[int64]int64, len(itemIDs))
	var missing []int64
	for i, value := range values {
		if value == nil {
			missing = append(missing, itemIDs[i])
			continue
		}

		count, err := redis.Int64(value, nil)
		if err != nil {
			missing = append(missing, itemIDs[i])
			continue
		}
		result[itemIDs[i]] = count
	}

	return result, missing, nil
}

func (c *likeCache) acquireRepeatLock(key string) (bool, error) {
	conn, err := c.conn()
	if err != nil {
		return false, err
	}
	defer conn.Close()

	reply, err := redis.String(conn.Do("SET", key, 1, "NX", "EX", repeatSubmitLockSeconds))
	if err == redis.ErrNil {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	return reply == "OK", nil
}

// releaseRepeatLock drops the lock so a failed request can be retried right
// away instead of being rejected as a duplicate submission.
func (c *likeCache) releaseRepeatLock(key string) error {
	conn, err := c.conn()
	if err != nil {
		return err
	}
	defer conn.Close()

	_, err = conn.Do("DEL", key)
	return err
}

func isNoScriptError(err error) bool {
	return strings.Contains(strings.ToUpper(err.Error()), "NOSCRIPT")
}

func sha1Hex(value string) string {
	sum := sha1.Sum([]byte(value))
	return hex.EncodeToString(sum[:])
}

func cacheTTLWithJitter() int {
	return likeCacheTTL + rand.Intn(300)
}
