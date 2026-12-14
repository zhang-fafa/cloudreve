package danmaku

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"sync"
	"time"

	"github.com/cloudreve/Cloudreve/v4/application/dependency"
	"github.com/cloudreve/Cloudreve/v4/pkg/serializer"
	"github.com/gomodule/redigo/redis"
)

const (
	segmentKeyPrefix      = "danmaku:seg:"
	segmentLoadedPrefix   = "danmaku:seg:loaded:"
	recentKeyPrefix       = "danmaku:recent:"
	ticketKeyPrefix       = "ws:ticket:"
	sendIntervalKeyPrefix = "rate:danmaku:2s:"
	sendMinuteKeyPrefix   = "rate:danmaku:min:"
	sendDayKeyPrefix      = "rate:danmaku:day:"
	duplicateKeyPrefix    = "idem:danmaku:dup:"
)

type redisConnProvider interface {
	Conn() redis.Conn
}

func redisConn(dep dependency.Dep) redis.Conn {
	if dep.KV() == nil {
		return nil
	}
	provider, ok := dep.KV().(redisConnProvider)
	if !ok {
		return nil
	}
	return provider.Conn()
}

func segmentKey(fileID, bucket int) string {
	return segmentKeyPrefix + strconv.Itoa(fileID) + ":" + strconv.Itoa(bucket)
}

func segmentLoadedKey(fileID, bucket int) string {
	return segmentLoadedPrefix + strconv.Itoa(fileID) + ":" + strconv.Itoa(bucket)
}

func recentKey(fileID int) string {
	return recentKeyPrefix + strconv.Itoa(fileID)
}

func ticketKey(ticket string) string {
	return ticketKeyPrefix + ticket
}

func bucketOf(positionMs int) int {
	if positionMs < 0 {
		return 0
	}
	return positionMs / BucketSizeMs
}

// acquireSendRate enforces the per-user send interval, minute quota and daily
// quota. Redis is used when available; otherwise an in-process limiter keeps
// the same limits.
func acquireSendRate(ctx context.Context, dep dependency.Dep, userID int) error {
	conn := redisConn(dep)
	if conn != nil {
		defer conn.Close()

		minuteKey := sendMinuteKeyPrefix + strconv.Itoa(userID)
		minute, err := redis.Int(conn.Do("INCR", minuteKey))
		if err == nil {
			if minute == 1 {
				_, _ = conn.Do("EXPIRE", minuteKey, 60)
			}
			if minute > MaxUserMinuteDanmaku {
				return serializer.NewError(serializer.CodeDanmakuTooFrequent, "Too many danmaku, please try again later", nil)
			}
		}

		dayKey := sendDayKeyPrefix + strconv.Itoa(userID)
		day, err := redis.Int(conn.Do("INCR", dayKey))
		if err == nil {
			if day == 1 {
				_, _ = conn.Do("EXPIRE", dayKey, 24*60*60)
			}
			if day > MaxUserDailyDanmaku {
				return serializer.NewError(serializer.CodeDanmakuTooFrequent, "Daily danmaku limit reached", nil)
			}
		}

		intervalKey := sendIntervalKeyPrefix + strconv.Itoa(userID)
		_, err = redis.String(conn.Do("SET", intervalKey, "1", "NX", "EX", 2))
		if err == nil {
			return nil
		}
		if err == redis.ErrNil {
			return serializer.NewError(serializer.CodeDanmakuTooFrequent, "You are sending danmaku too fast", nil)
		}
	}

	if !memoryRate.allow(userID) {
		return serializer.NewError(serializer.CodeDanmakuTooFrequent, "You are sending danmaku too fast", nil)
	}
	return nil
}

// acquireDuplicateCheck rejects identical content from the same user on the
// same file within ten minutes.
func acquireDuplicateCheck(ctx context.Context, dep dependency.Dep, fileID, userID int, content string) error {
	sum := sha256.Sum256([]byte(content))
	hash := hex.EncodeToString(sum[:])

	conn := redisConn(dep)
	if conn != nil {
		defer conn.Close()
		key := duplicateKeyPrefix + strconv.Itoa(fileID) + ":" + strconv.Itoa(userID) + ":" + hash
		_, err := redis.String(conn.Do("SET", key, "1", "NX", "EX", 600))
		if err == nil {
			return nil
		}
		if err == redis.ErrNil {
			return serializer.NewError(serializer.CodeDanmakuDuplicate, "Duplicate danmaku content", nil)
		}
	}

	if !memoryDuplicate.acquire(fileID, userID, hash) {
		return serializer.NewError(serializer.CodeDanmakuDuplicate, "Duplicate danmaku content", nil)
	}
	return nil
}

// storeTicket persists a one-time websocket ticket.
func storeTicket(dep dependency.Dep, ticket string, payload wsTicket) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return dep.KV().Set(ticketKey(ticket), string(raw), WSTicketTTL)
}

// consumeTicket returns and deletes a websocket ticket.
func consumeTicket(dep dependency.Dep, ticket string) (wsTicket, bool) {
	var payload wsTicket
	value, ok := dep.KV().Get(ticketKey(ticket))
	if !ok {
		return payload, false
	}

	if err := dep.KV().Delete("", ticketKey(ticket)); err != nil {
		dep.Logger().Warning("Failed to delete websocket ticket: %s", err)
	}

	switch v := value.(type) {
	case string:
		if err := json.Unmarshal([]byte(v), &payload); err != nil {
			return payload, false
		}
	case []byte:
		if err := json.Unmarshal(v, &payload); err != nil {
			return payload, false
		}
	default:
		return payload, false
	}

	return payload, payload.UserID > 0 && payload.FileID > 0
}

// cacheAppendSegment adds a newly published danmaku to its bucket cache.
func cacheAppendSegment(dep dependency.Dep, item *DanmakuItem) {
	conn := redisConn(dep)
	if conn == nil {
		return
	}
	defer conn.Close()

	raw, err := json.Marshal(item)
	if err != nil {
		return
	}

	key := segmentKey(item.FileID, bucketOf(item.PositionMs))
	if _, err := conn.Do("LPUSH", key, raw); err != nil {
		_, _ = conn.Do("DEL", segmentLoadedKey(item.FileID, bucketOf(item.PositionMs)))
		dep.Logger().Warning("Failed to append danmaku segment cache: %s", err)
		return
	}
	_, _ = conn.Do("LTRIM", key, 0, SegmentCacheSize-1)
	_, _ = conn.Do("EXPIRE", key, 7200)

	if length, err := redis.Int(conn.Do("LLEN", key)); err == nil && length >= SegmentCacheSize {
		// The bucket may not contain every row anymore; force a database
		// reload on the next list request.
		_, _ = conn.Do("DEL", segmentLoadedKey(item.FileID, bucketOf(item.PositionMs)))
	}
}

// cacheAppendRecent records a published danmaku for reconnect replay.
func cacheAppendRecent(dep dependency.Dep, fileID int, item *DanmakuItem) {
	conn := redisConn(dep)
	if conn == nil {
		return
	}
	defer conn.Close()

	raw, err := json.Marshal(item)
	if err != nil {
		return
	}

	key := recentKey(fileID)
	if _, err := conn.Do("LPUSH", key, raw); err != nil {
		dep.Logger().Warning("Failed to append recent danmaku cache: %s", err)
		return
	}
	_, _ = conn.Do("LTRIM", key, 0, RecentCacheSize-1)
	_, _ = conn.Do("EXPIRE", key, 600)
}

// cacheReadWindow returns cached danmaku for a window when every bucket is
// marked as loaded. The second return value indicates a full cache hit.
func cacheReadWindow(dep dependency.Dep, fileID, fromMs, toMs int, blocked map[int]struct{}) ([]*DanmakuItem, bool) {
	if len(blocked) > 0 {
		// Blocked users are filtered in the database path. Bypass the cache so
		// the filter is always applied.
		return nil, false
	}

	conn := redisConn(dep)
	if conn == nil {
		return nil, false
	}
	defer conn.Close()

	fromBucket := fromMs / BucketSizeMs
	toBucket := toMs / BucketSizeMs

	seen := make(map[int64]struct{})
	items := make([]*DanmakuItem, 0)
	for bucket := fromBucket; bucket <= toBucket; bucket++ {
		loaded, err := redis.Bool(conn.Do("EXISTS", segmentLoadedKey(fileID, bucket)))
		if err != nil || !loaded {
			return nil, false
		}

		rawItems, err := redis.ByteSlices(conn.Do("LRANGE", segmentKey(fileID, bucket), 0, -1))
		if err != nil {
			return nil, false
		}

		for _, raw := range rawItems {
			var item DanmakuItem
			if err := json.Unmarshal(raw, &item); err != nil {
				continue
			}
			if item.PositionMs < fromMs || item.PositionMs > toMs {
				continue
			}
			if item.Status != StatusPublished {
				continue
			}
			if _, found := seen[item.ID]; found {
				continue
			}
			seen[item.ID] = struct{}{}
			items = append(items, &item)
		}
	}

	return items, true
}

// cacheFillWindow writes a DB result window into the segment cache. A bucket is
// marked as loaded only when it contains fewer than SegmentCacheSize rows, so
// truncated buckets always fall back to the database.
func cacheFillWindow(dep dependency.Dep, fileID, fromMs, toMs int, items []*DanmakuItem) {
	conn := redisConn(dep)
	if conn == nil {
		return
	}
	defer conn.Close()

	fromBucket := fromMs / BucketSizeMs
	toBucket := toMs / BucketSizeMs

	groups := make(map[int][]*DanmakuItem, toBucket-fromBucket+1)
	for _, item := range items {
		groups[bucketOf(item.PositionMs)] = append(groups[bucketOf(item.PositionMs)], item)
	}

	for bucket := fromBucket; bucket <= toBucket; bucket++ {
		group := groups[bucket]
		if len(group) >= SegmentCacheSize {
			continue
		}

		key := segmentKey(fileID, bucket)
		rawList := make([][]byte, 0, len(group))
		for _, item := range group {
			cached := *item
			cached.Self = false
			raw, err := json.Marshal(&cached)
			if err != nil {
				continue
			}
			rawList = append(rawList, raw)
		}

		existing, _ := redis.Int(conn.Do("LLEN", key))
		if existing+len(rawList) >= SegmentCacheSize {
			_, _ = conn.Do("DEL", segmentLoadedKey(fileID, bucket))
			continue
		}

		if len(rawList) == 0 {
			// Keep existing write-through entries but mark the bucket as loaded.
			_, _ = conn.Do("EXPIRE", key, 7200)
		} else {
			args := make([]any, 0, len(rawList)+1)
			args = append(args, key)
			for _, raw := range rawList {
				args = append(args, raw)
			}
			if _, err := conn.Do("RPUSH", args...); err != nil {
				continue
			}
			_, _ = conn.Do("LTRIM", key, 0, SegmentCacheSize-1)
			_, _ = conn.Do("EXPIRE", key, 7200)
		}

		_, _ = conn.Do("SET", segmentLoadedKey(fileID, bucket), "1", "EX", 7200)
	}
}

// cacheInvalidateBucket drops the bucket cache so the next list request reloads
// it from the database.
func cacheInvalidateBucket(ctx context.Context, dep dependency.Dep, fileID, positionMs int) {
	conn := redisConn(dep)
	if conn == nil {
		return
	}
	defer conn.Close()

	bucket := bucketOf(positionMs)
	_, _ = conn.Do("DEL", segmentKey(fileID, bucket), segmentLoadedKey(fileID, bucket))
}

// cacheInvalidateRecent drops the reconnect replay list.
func cacheInvalidateRecent(dep dependency.Dep, fileID int) {
	conn := redisConn(dep)
	if conn == nil {
		return
	}
	defer conn.Close()
	_, _ = conn.Do("DEL", recentKey(fileID))
}

// cacheRecent returns recent danmaku in chronological order.
func cacheRecent(dep dependency.Dep, fileID int) []*DanmakuItem {
	conn := redisConn(dep)
	if conn == nil {
		return nil
	}
	defer conn.Close()

	rawItems, err := redis.ByteSlices(conn.Do("LRANGE", recentKey(fileID), 0, -1))
	if err != nil {
		return nil
	}

	items := make([]*DanmakuItem, 0, len(rawItems))
	for i := len(rawItems) - 1; i >= 0; i-- {
		var item DanmakuItem
		if err := json.Unmarshal(rawItems[i], &item); err != nil {
			continue
		}
		if item.Status != StatusPublished {
			continue
		}
		items = append(items, &item)
	}
	return items
}

// memoryRateLimiter is the in-process fallback used when Redis is unavailable.
type memoryRateLimiter struct {
	mu      sync.Mutex
	entries map[int]*rateState
}

type rateState struct {
	lastSend    time.Time
	minuteStart time.Time
	minuteCount int
	dayStart    time.Time
	dayCount    int
}

var memoryRate = &memoryRateLimiter{entries: make(map[int]*rateState)}

func (l *memoryRateLimiter) allow(userID int) bool {
	now := time.Now()

	l.mu.Lock()
	defer l.mu.Unlock()

	state, ok := l.entries[userID]
	if !ok {
		state = &rateState{dayStart: now.Truncate(24 * time.Hour), minuteStart: now}
		l.entries[userID] = state
	}
	if now.Sub(state.minuteStart) >= time.Minute {
		state.minuteStart = now
		state.minuteCount = 0
	}
	if now.Truncate(24*time.Hour) != state.dayStart {
		state.dayStart = now.Truncate(24 * time.Hour)
		state.dayCount = 0
	}
	if state.minuteCount >= MaxUserMinuteDanmaku || state.dayCount >= MaxUserDailyDanmaku {
		return false
	}
	if !state.lastSend.IsZero() && now.Sub(state.lastSend) < UserSendIntervalMs*time.Millisecond {
		return false
	}

	state.lastSend = now
	state.minuteCount++
	state.dayCount++
	return true
}

// memoryDuplicateLimiter is the in-process fallback for duplicate detection.
type memoryDuplicateLimiter struct {
	mu      sync.Mutex
	entries map[string]time.Time
}

var memoryDuplicate = &memoryDuplicateLimiter{entries: make(map[string]time.Time)}

func (l *memoryDuplicateLimiter) acquire(fileID, userID int, hash string) bool {
	now := time.Now()
	key := strconv.Itoa(fileID) + ":" + strconv.Itoa(userID) + ":" + hash

	l.mu.Lock()
	defer l.mu.Unlock()

	if expiry, ok := l.entries[key]; ok && expiry.After(now) {
		return false
	}
	l.entries[key] = now.Add(10 * time.Minute)
	if len(l.entries) > 10000 {
		for k, expiry := range l.entries {
			if !expiry.After(now) {
				delete(l.entries, k)
			}
		}
	}
	return true
}
