package interact

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cloudreve/Cloudreve/v4/application/dependency"
	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/inventory"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/manager"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/manager/entitysource"
	"github.com/cloudreve/Cloudreve/v4/pkg/hashid"
	"github.com/cloudreve/Cloudreve/v4/pkg/serializer"
	"github.com/cloudreve/Cloudreve/v4/service/explorer"
	"github.com/gin-gonic/gin"
	"golang.org/x/time/rate"
)

type (
	// LikeService toggles the like state of an item for the current user.
	LikeService struct {
		BizType string     `json:"bizType" binding:"required,min=1,max=32"`
		ItemID  LikeItemID `json:"itemId" binding:"required"`
		Action  *int       `json:"action" binding:"required"`
	}
	LikeParamCtx struct{}

	// LikeStatusService queries whether the current user liked an item.
	LikeStatusService struct {
		BizType string `form:"bizType" json:"bizType" binding:"required,min=1,max=32"`
		ItemID  string `form:"itemId" json:"itemId" binding:"required"`
	}
	LikeStatusParamCtx struct{}

	// ListLikeService lists a user's liked items in reverse chronological order.
	ListLikeService struct {
		UserID   int    `form:"userId"`
		Cursor   int    `form:"cursor"`
		PageSize int    `form:"pageSize"`
		BizType  string `form:"bizType"`
	}
	ListLikeParamCtx struct{}
)

// Toggle like/unlike an item. Redis is the primary store; the database is used
// when Redis is not configured or temporarily unavailable.
func (s *LikeService) Toggle(c *gin.Context) (*LikeResponse, error) {
	dep := dependency.FromContext(c)
	userID := inventory.UserIDFromContext(c)
	if userID <= 0 {
		return nil, serializer.NewError(serializer.CodeCheckLogin, "Please login first", nil)
	}

	bizType, err := normalizeBizType(s.BizType)
	if err != nil {
		return nil, serializer.NewError(serializer.CodeInteractInvalidBizType, "Unsupported business type", err)
	}
	itemID, err := resolveItemID(string(s.ItemID), bizType, dep.HashIDEncoder())
	if err != nil {
		return nil, serializer.NewError(serializer.CodeParamErr, "Invalid itemId", err)
	}
	if s.Action == nil || (*s.Action != likeActionLike && *s.Action != likeActionCancel) {
		return nil, serializer.NewError(serializer.CodeParamErr, "Action must be 0 or 1", errInvalidAction)
	}
	action := *s.Action

	if !likeLimiter.allow(userID) {
		return nil, serializer.NewError(serializer.CodeInteractTooFrequent, "Too many requests, please try again later", nil)
	}

	ctx := c.Request.Context()
	client := dep.DBClient()
	event := likeEvent{
		UserID:    userID,
		BizType:   bizType,
		ItemID:    itemID,
		Action:    action,
		Timestamp: time.Now(),
	}

	lockKey := repeatSubmitKey(userID, "like", bizType, itemID)
	likeCache, hasRedis := newLikeCache(dep.KV())
	if hasRedis {
		acquired, err := likeCache.acquireRepeatLock(lockKey)
		if err != nil {
			dep.Logger().Warning("Failed to acquire repeat submit lock: %s", err)
		} else if !acquired {
			return nil, serializer.NewError(serializer.CodeInteractTooFrequent, "Operation too frequent, please retry later", nil)
		}

		resp, err := s.toggleWithCache(ctx, dep, client, likeCache, event)
		if err == nil {
			return resp, nil
		}

		// Release the lock before falling back: otherwise the client cannot retry
		// this item for the whole lock window after a failure.
		if relErr := likeCache.releaseRepeatLock(lockKey); relErr != nil {
			dep.Logger().Warning("Failed to release repeat submit lock: %s", relErr)
		}

		dep.Logger().Warning("Like cache operation failed, falling back to database: %s", err)
	} else if !likeRepeatLock.tryAcquire(lockKey) {
		return nil, serializer.NewError(serializer.CodeInteractTooFrequent, "Operation too frequent, please retry later", nil)
	}

	resp, err := s.toggleWithDB(ctx, client, event)
	if err != nil && !hasRedis {
		likeRepeatLock.release(lockKey)
	}

	return resp, err
}

func (s *LikeService) toggleWithCache(ctx context.Context, dep dependency.Dep, client *ent.Client, cache *likeCache, event likeEvent) (*LikeResponse, error) {
	// The relation set may not be warm yet. Loading it first guarantees that the
	// counter starts from the database value instead of zero.
	if err := ensureRelationLoaded(ctx, client, cache, event.BizType, event.ItemID); err != nil {
		return nil, err
	}

	changed, err := cache.operate(event.BizType, event.ItemID, event.UserID, event.Action)
	if err != nil {
		return nil, err
	}
	if changed < 0 {
		return nil, serializer.NewError(serializer.CodeParamErr, "Invalid action", errInvalidAction)
	}

	if changed > 0 {
		if event.Action == likeActionLike {
			if err := cache.addUserLike(event.UserID, event.BizType, event.ItemID, event.Timestamp); err != nil {
				dep.Logger().Warning("Failed to update cached like list: %s", err)
			}
		} else if err := cache.removeUserLike(event.UserID, event.BizType, event.ItemID); err != nil {
			dep.Logger().Warning("Failed to update cached like list: %s", err)
		}

		// Only state changing operations are persisted. When the bounded queue
		// is full the event is written synchronously to avoid losing it.
		if !getLikePersistQueue(dep).enqueue(event) {
			if _, err := applyLikeChangeDB(ctx, client, event); err != nil {
				dep.Logger().Error("Failed to persist like event synchronously: %s", err)
			}
		}
	}

	count, ok, err := cache.count(event.BizType, event.ItemID)
	if err != nil || !ok {
		dbCount, dbErr := likeCountDB(ctx, client, event.BizType, event.ItemID)
		if dbErr != nil {
			return nil, serializer.NewError(serializer.CodeDBError, "Failed to load like count", dbErr)
		}
		count = dbCount
		// A concurrent like may have created the counter between the read and the
		// fill, so never overwrite an existing counter with the lagging DB value.
		if setErr := cache.setCountIfAbsent(event.BizType, event.ItemID, dbCount); setErr != nil {
			dep.Logger().Warning("Failed to cache like count: %s", setErr)
		} else if fresh, exists, getErr := cache.count(event.BizType, event.ItemID); getErr == nil && exists {
			count = fresh
		}
	}
	if count < 0 {
		count = 0
	}

	return &LikeResponse{
		Liked:     event.Action == likeActionLike,
		LikeCount: count,
	}, nil
}

func (s *LikeService) toggleWithDB(ctx context.Context, client *ent.Client, event likeEvent) (*LikeResponse, error) {
	if _, err := applyLikeChangeDB(ctx, client, event); err != nil {
		return nil, serializer.NewError(serializer.CodeDBError, "Failed to update like record", err)
	}

	liked, err := likedDB(ctx, client, event.UserID, event.BizType, event.ItemID)
	if err != nil {
		return nil, serializer.NewError(serializer.CodeDBError, "Failed to query like record", err)
	}

	count, err := likeCountDB(ctx, client, event.BizType, event.ItemID)
	if err != nil {
		return nil, serializer.NewError(serializer.CodeDBError, "Failed to load like count", err)
	}

	return &LikeResponse{Liked: liked, LikeCount: count}, nil
}

// Get returns the like status of an item for the current user.
func (s *LikeStatusService) Get(c *gin.Context) (*LikeStatusResponse, error) {
	dep := dependency.FromContext(c)
	userID := inventory.UserIDFromContext(c)
	if userID <= 0 {
		return nil, serializer.NewError(serializer.CodeCheckLogin, "Please login first", nil)
	}

	bizType, err := normalizeBizType(s.BizType)
	if err != nil {
		return nil, serializer.NewError(serializer.CodeInteractInvalidBizType, "Unsupported business type", err)
	}
	itemID, err := resolveItemID(s.ItemID, bizType, dep.HashIDEncoder())
	if err != nil {
		return nil, serializer.NewError(serializer.CodeParamErr, "Invalid itemId", err)
	}

	ctx := c.Request.Context()
	client := dep.DBClient()

	if cache, ok := newLikeCache(dep.KV()); ok {
		var (
			liked    bool
			cacheErr error
		)
		if ensureErr := ensureRelationLoaded(ctx, client, cache, bizType, itemID); ensureErr == nil {
			liked, _, cacheErr = cache.status(bizType, itemID, userID)
			if cacheErr == nil {
				return &LikeStatusResponse{Liked: liked}, nil
			}
		} else {
			cacheErr = ensureErr
		}
		dep.Logger().Warning("Like status cache lookup failed, falling back to database: %s", cacheErr)
	}

	liked, err := likedDB(ctx, client, userID, bizType, itemID)
	if err != nil {
		return nil, serializer.NewError(serializer.CodeDBError, "Failed to query like record", err)
	}

	return &LikeStatusResponse{Liked: liked}, nil
}

// List returns a page of liked items for a user, newest first.
func (s *ListLikeService) List(c *gin.Context) (*ListLikeResponse, error) {
	dep := dependency.FromContext(c)
	requester := inventory.UserFromContext(c)
	userID := s.UserID
	if userID <= 0 {
		if requester == nil {
			return nil, serializer.NewError(serializer.CodeCheckLogin, "Please login first", nil)
		}
		userID = requester.ID
	}
	if userID <= 0 {
		return nil, serializer.NewError(serializer.CodeCheckLogin, "Please login first", nil)
	}

	bizType := ""
	if strings.TrimSpace(s.BizType) != "" {
		normalized, err := normalizeBizType(s.BizType)
		if err != nil {
			return nil, serializer.NewError(serializer.CodeInteractInvalidBizType, "Unsupported business type", err)
		}
		bizType = normalized
	}

	offset := s.Cursor
	if offset < 0 {
		offset = 0
	}
	size := s.PageSize
	if size <= 0 {
		size = defaultLikePageSize
	}
	if size > maxLikePageSize {
		size = maxLikePageSize
	}

	ctx := c.Request.Context()
	client := dep.DBClient()

	// The cached list mixes all business types, so a filtered list always reads
	// from the database.
	if cache, ok := newLikeCache(dep.KV()); ok && bizType == "" && offset < userLikeListLimit {
		if err := ensureUserLikeLoaded(ctx, client, cache, userID); err == nil {
			entries, total, cached, pageErr := cache.userLikePage(userID, offset, size)
			if pageErr == nil && cached {
				items := make([]*LikeItem, 0, len(entries))
				for _, entry := range entries {
					items = append(items, &LikeItem{
						BizType: entry.BizType,
						ItemID:  entry.ItemID,
						LikedAt: entry.LikedAt.UnixMilli(),
					})
				}
				if err := attachLikeCounts(ctx, client, cache, items); err != nil {
					return nil, serializer.NewError(serializer.CodeDBError, "Failed to load like counts", err)
				}
				if err := attachFileInfo(ctx, dep, client, dep.HashIDEncoder(), items, requester); err != nil {
					return nil, serializer.NewError(serializer.CodeDBError, "Failed to load file info", err)
				}

				end := offset + len(items)
				hasMore := end < total
				// The cached list is truncated at userLikeListLimit; there may be
				// more rows in the database.
				if total >= userLikeListLimit && end >= userLikeListLimit {
					hasMore = true
				}

				return &ListLikeResponse{Items: items, NextCursor: end, HasMore: hasMore}, nil
			}
			if pageErr != nil {
				dep.Logger().Warning("Like list cache lookup failed, falling back to database: %s", pageErr)
			}
		} else {
			dep.Logger().Warning("Failed to warm up like list cache, falling back to database: %s", err)
		}
	}

	records, hasMore, err := likedPageDB(ctx, client, userID, bizType, offset, size)
	if err != nil {
		return nil, serializer.NewError(serializer.CodeDBError, "Failed to list liked items", err)
	}

	items := make([]*LikeItem, 0, len(records))
	for _, record := range records {
		items = append(items, &LikeItem{
			BizType: record.BizType,
			ItemID:  record.ItemID,
			LikedAt: record.UpdatedAt.UnixMilli(),
		})
	}

	if err := attachLikeCounts(ctx, client, nil, items); err != nil {
		return nil, serializer.NewError(serializer.CodeDBError, "Failed to load like counts", err)
	}
	if err := attachFileInfo(ctx, dep, client, dep.HashIDEncoder(), items, requester); err != nil {
		return nil, serializer.NewError(serializer.CodeDBError, "Failed to load file info", err)
	}

	return &ListLikeResponse{
		Items:      items,
		NextCursor: offset + len(items),
		HasMore:    hasMore,
	}, nil
}

// ensureRelationLoaded rebuilds the Redis relation set and counter from the
// database when the item was never loaded into the cache, or when the counter
// key is missing (an INCR on a missing counter would restart from 1).
func ensureRelationLoaded(ctx context.Context, client *ent.Client, cache *likeCache, bizType string, itemID int64) error {
	ready, err := cache.relationReady(bizType, itemID)
	if err != nil {
		return err
	}
	if ready {
		return nil
	}

	likers, err := likersDB(ctx, client, bizType, itemID)
	if err != nil {
		return err
	}

	count, err := likeCountDB(ctx, client, bizType, itemID)
	if err != nil {
		return err
	}

	return cache.backfillRelation(bizType, itemID, likers, count)
}

// ensureUserLikeLoaded loads the newest entries of a user's like list into the
// Redis ZSet so it can serve subsequent pages.
func ensureUserLikeLoaded(ctx context.Context, client *ent.Client, cache *likeCache, userID int) error {
	loaded, err := cache.userLikeLoaded(userID)
	if err != nil {
		return err
	}
	if loaded {
		return nil
	}

	records, _, err := likedPageDB(ctx, client, userID, "", 0, userLikeListLimit)
	if err != nil {
		return err
	}

	entries := make([]userLikeEntry, 0, len(records))
	for _, record := range records {
		entries = append(entries, userLikeEntry{
			BizType: record.BizType,
			ItemID:  record.ItemID,
			LikedAt: record.UpdatedAt,
		})
	}

	if err := cache.backfillUserLike(userID, entries); err != nil {
		return err
	}

	return cache.markUserLikeLoaded(userID)
}

// attachLikeCounts fills LikeCount for each item, preferring Redis counters and
// falling back to batched database queries.
func attachLikeCounts(ctx context.Context, client *ent.Client, cache *likeCache, items []*LikeItem) error {
	if len(items) == 0 {
		return nil
	}

	grouped := make(map[string][]*LikeItem)
	for _, item := range items {
		grouped[item.BizType] = append(grouped[item.BizType], item)
	}

	for bizType, group := range grouped {
		ids := make([]int64, 0, len(group))
		for _, item := range group {
			ids = append(ids, item.ItemID)
		}

		counts := make(map[int64]int64, len(ids))
		missing := ids
		if cache != nil {
			found, missed, err := cache.counts(bizType, ids)
			if err != nil {
				missing = ids
			} else {
				for id, count := range found {
					counts[id] = count
				}
				missing = missed
			}
		}

		if len(missing) > 0 {
			dbCounts, err := likeCountsDB(ctx, client, bizType, missing)
			if err != nil {
				return err
			}
			for id, count := range dbCounts {
				counts[id] = count
				if cache != nil {
					// Cache warm-up is best effort and must not fail the read. NX
					// avoids overwriting a counter updated by a live like.
					_ = cache.setCountIfAbsent(bizType, id, count)
				}
			}
		}

		for _, item := range group {
			item.LikeCount = counts[item.ItemID]
		}
	}

	return nil
}

// attachFileInfo fills file metadata for liked video items. The shape mirrors
// the file list API, including temporary URLs for files owned by the requester.
// Items whose file has been deleted are returned without the file object.
func attachFileInfo(ctx context.Context, dep dependency.Dep, client *ent.Client, hasher hashid.Encoder, items []*LikeItem, requester *ent.User) error {
	if len(items) == 0 {
		return nil
	}

	ids := make([]int64, 0, len(items))
	seen := make(map[int64]struct{}, len(items))
	for _, item := range items {
		if item.BizType != BizTypeVideo {
			continue
		}
		if _, ok := seen[item.ItemID]; ok {
			continue
		}
		seen[item.ItemID] = struct{}{}
		ids = append(ids, item.ItemID)
	}
	if len(ids) == 0 {
		return nil
	}

	files, paths, err := fileInfoDB(ctx, client, ids)
	if err != nil {
		return err
	}

	metadataMap, err := fileMetadataDB(ctx, client, ids)
	if err != nil {
		return err
	}

	requesterID := 0
	if requester != nil {
		requesterID = requester.ID
	}

	for _, item := range items {
		if item.BizType != BizTypeVideo {
			continue
		}
		f, ok := files[item.ItemID]
		if !ok {
			continue
		}

		metadata := metadataMap[item.ItemID]
		if metadata == nil {
			metadata = map[string]string{}
		}

		item.File = &explorer.FileWithUrlResponse{
			FileResponse: explorer.FileResponse{
				Type:      f.Type,
				ID:        hashid.EncodeFileID(hasher, f.ID),
				Name:      f.Name,
				CreatedAt: f.CreatedAt,
				UpdatedAt: f.UpdatedAt,
				Size:      f.Size,
				Metadata:  metadata,
				Path:      paths[item.ItemID],
				Owned:     f.OwnerID == requesterID,
			},
		}
	}

	attachFileUrls(ctx, dep, items, files, requester)

	return nil
}

// attachFileUrls generates temporary preview URLs for files owned by the
// requester. The primary entity is used directly so path lookup and navigator
// capabilities do not block URL generation. URLs for other users' files are not
// generated, and one failed file does not affect the remaining items.
func attachFileUrls(ctx context.Context, dep dependency.Dep, items []*LikeItem, files map[int64]*ent.File, requester *ent.User) {
	if requester == nil {
		return
	}

	type urlTarget struct {
		index    int
		entityID int
		name     string
	}

	targets := make([]urlTarget, 0, len(items))
	for i, item := range items {
		if item.File == nil || item.File.Type != int(types.FileTypeFile) || !item.File.Owned {
			continue
		}

		f, ok := files[item.ItemID]
		if !ok || f.PrimaryEntity <= 0 {
			continue
		}

		targets = append(targets, urlTarget{
			index:    i,
			entityID: f.PrimaryEntity,
			name:     f.Name,
		})
	}
	if len(targets) == 0 {
		return
	}

	m := manager.NewFileManager(dep, requester)
	defer m.Recycle()

	expire := time.Now().Add(dep.SettingProvider().EntityUrlValidDuration(ctx))

	speedLimit := int64(0)
	if requester.Edges.Group != nil {
		speedLimit = int64(requester.Edges.Group.SpeedLimit)
	}

	for _, target := range targets {
		source, err := m.GetEntitySource(ctx, target.entityID)
		if err != nil {
			dep.Logger().Warning("Failed to load entity source for liked file %d: %s", target.entityID, err)
			continue
		}

		url, err := source.Url(ctx,
			entitysource.WithExpire(&expire),
			entitysource.WithDownload(false),
			entitysource.WithSpeedLimit(speedLimit),
			entitysource.WithDisplayName(target.name),
		)
		if err != nil {
			dep.Logger().Warning("Failed to generate URL for liked file %d: %s", target.entityID, err)
			continue
		}
		if url.Url == "" {
			continue
		}

		items[target.index].File.Urls = []manager.EntityUrl{{Url: url.Url}}
	}
}

// userRateLimiter limits like requests per user. Entries are purged lazily so
// the map does not grow without bounds on a long running server.
type userRateLimiter struct {
	mu          sync.Mutex
	entries     map[int]*rateEntry
	limit       rate.Limit
	burst       int
	lastCleanup time.Time
}

type rateEntry struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

var likeLimiter = newUserRateLimiter()

func newUserRateLimiter() *userRateLimiter {
	return &userRateLimiter{
		entries: make(map[int]*rateEntry),
		limit:   rate.Every(time.Minute / userRateLimitPerMinute),
		burst:   userRateLimitPerMinute,
	}
}

func (l *userRateLimiter) allow(userID int) bool {
	now := time.Now()

	l.mu.Lock()
	defer l.mu.Unlock()

	entry, ok := l.entries[userID]
	if !ok {
		entry = &rateEntry{limiter: rate.NewLimiter(l.limit, l.burst)}
		l.entries[userID] = entry
	}
	entry.lastSeen = now
	allowed := entry.limiter.Allow()

	l.cleanupLocked(now)
	return allowed
}

func (l *userRateLimiter) cleanupLocked(now time.Time) {
	if len(l.entries) < 10000 || now.Sub(l.lastCleanup) < time.Minute {
		return
	}

	for userID, entry := range l.entries {
		if now.Sub(entry.lastSeen) > 10*time.Minute {
			delete(l.entries, userID)
		}
	}
	l.lastCleanup = now
}

// memoryRepeatLock is the repeat submit guard used when Redis is unavailable.
type memoryRepeatLock struct {
	mu      sync.Mutex
	entries map[string]time.Time
}

var likeRepeatLock = &memoryRepeatLock{entries: make(map[string]time.Time)}

func (l *memoryRepeatLock) tryAcquire(key string) bool {
	now := time.Now()

	l.mu.Lock()
	defer l.mu.Unlock()

	if expiry, ok := l.entries[key]; ok && expiry.After(now) {
		return false
	}

	l.entries[key] = now.Add(time.Duration(repeatSubmitLockSeconds) * time.Second)
	if len(l.entries) > 10000 {
		for k, expiry := range l.entries {
			if !expiry.After(now) {
				delete(l.entries, k)
			}
		}
	}

	return true
}

// release drops the lock so a failed request can be retried immediately.
func (l *memoryRepeatLock) release(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	delete(l.entries, key)
}

// resolveItemID converts the incoming itemId string to a database int64 ID.
// For video items we first try to decode it as a file HashID (the shape
// returned by the file list API); if that fails we fall back to treating it as
// a plain numeric ID. Comment items and unknown business types only accept
// numeric IDs.
func resolveItemID(raw string, bizType string, hasher hashid.Encoder) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, errInvalidItemID
	}

	if bizType == BizTypeVideo && hasher != nil {
		if id, err := hasher.Decode(raw, hashid.FileID); err == nil && id > 0 {
			return int64(id), nil
		}
	}

	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, errInvalidItemID
	}
	return id, nil
}
