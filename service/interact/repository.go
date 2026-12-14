package interact

import (
	"context"
	"strings"
	"time"

	"github.com/cloudreve/Cloudreve/v4/application/constants"
	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/ent/file"
	"github.com/cloudreve/Cloudreve/v4/ent/likecount"
	"github.com/cloudreve/Cloudreve/v4/ent/likerecord"
	"github.com/cloudreve/Cloudreve/v4/ent/metadata"
	"github.com/cloudreve/Cloudreve/v4/ent/predicate"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/fs"
)

// likeEvent is the minimal payload needed by the asynchronous persistence
// worker. Only operations that actually changed Redis state are enqueued.
type likeEvent struct {
	UserID    int
	BizType   string
	ItemID    int64
	Action    int
	Timestamp time.Time
}

func (e likeEvent) delta() int64 {
	if e.Action == likeActionLike {
		return 1
	}
	return -1
}

// applyLikeChangeDB applies one event in its own transaction. It is used when
// Redis is unavailable so the request path stays correct without the cache.
func applyLikeChangeDB(ctx context.Context, client *ent.Client, event likeEvent) (bool, error) {
	tx, err := client.Tx(ctx)
	if err != nil {
		return false, err
	}
	defer func() {
		_ = tx.Rollback()
	}()

	changed, err := applyLikeChangeTx(ctx, tx, event)
	if err != nil {
		return false, err
	}

	if err := tx.Commit(); err != nil {
		return false, err
	}

	return changed, nil
}

// applyLikeChangesDB applies a batch of events in one transaction. The unique
// index plus the status transition check make every event idempotent.
func applyLikeChangesDB(ctx context.Context, client *ent.Client, events []likeEvent) error {
	if len(events) == 0 {
		return nil
	}

	tx, err := client.Tx(ctx)
	if err != nil {
		return err
	}
	defer func() {
		_ = tx.Rollback()
	}()

	for _, event := range events {
		if _, err := applyLikeChangeTx(ctx, tx, event); err != nil {
			return err
		}
	}

	return tx.Commit()
}

func applyLikeChangeTx(ctx context.Context, tx *ent.Tx, event likeEvent) (bool, error) {
	changed, err := applyLikeRecordTx(ctx, tx, event)
	if err != nil {
		return false, err
	}
	if !changed {
		return false, nil
	}

	if err := applyLikeCountDeltaTx(ctx, tx, event.BizType, event.ItemID, event.delta()); err != nil {
		return false, err
	}

	return true, nil
}

func applyLikeRecordTx(ctx context.Context, tx *ent.Tx, event likeEvent) (bool, error) {
	userID := event.UserID
	bizType := event.BizType
	itemID := event.ItemID

	if event.Action == likeActionLike {
		// A cancelled record transitioning back to liked is the only update
		// that should increase the counter.
		affected, err := tx.LikeRecord.Update().
			Where(
				likerecord.UserIDEQ(userID),
				likerecord.BizTypeEQ(bizType),
				likerecord.ItemIDEQ(itemID),
				likerecord.StatusEQ(0),
			).
			SetStatus(1).
			Save(ctx)
		if err != nil {
			return false, err
		}
		if affected > 0 {
			return true, nil
		}

		exists, err := tx.LikeRecord.Query().
			Where(
				likerecord.UserIDEQ(userID),
				likerecord.BizTypeEQ(bizType),
				likerecord.ItemIDEQ(itemID),
			).
			Exist(ctx)
		if err != nil {
			return false, err
		}
		if exists {
			// Already liked, or concurrently liked by a duplicate request.
			return false, nil
		}

		_, err = tx.LikeRecord.Create().
			SetUserID(userID).
			SetBizType(bizType).
			SetItemID(itemID).
			SetStatus(1).
			Save(ctx)
		if err != nil {
			if ent.IsConstraintError(err) {
				// Lost the insert race; the winner already changed the state.
				return false, nil
			}
			return false, err
		}

		return true, nil
	}

	// Cancelling only affects records that are currently liked.
	affected, err := tx.LikeRecord.Update().
		Where(
			likerecord.UserIDEQ(userID),
			likerecord.BizTypeEQ(bizType),
			likerecord.ItemIDEQ(itemID),
			likerecord.StatusEQ(1),
		).
		SetStatus(0).
		Save(ctx)
	if err != nil {
		return false, err
	}

	return affected > 0, nil
}

func applyLikeCountDeltaTx(ctx context.Context, tx *ent.Tx, bizType string, itemID, delta int64) error {
	predicates := []predicate.LikeCount{
		likecount.BizTypeEQ(bizType),
		likecount.ItemIDEQ(itemID),
	}
	if delta < 0 {
		// Never let the counter go below zero even if the cache drifted.
		predicates = append(predicates, likecount.CountGT(0))
	}

	affected, err := tx.LikeCount.Update().
		Where(predicates...).
		AddCount(delta).
		Save(ctx)
	if err != nil {
		return err
	}
	if affected > 0 || delta < 0 {
		return nil
	}

	// First like of an item: insert the counter row.
	_, err = tx.LikeCount.Create().
		SetBizType(bizType).
		SetItemID(itemID).
		SetCount(delta).
		Save(ctx)
	if err != nil {
		if ent.IsConstraintError(err) {
			// Another request created the row concurrently, retry the update.
			_, retryErr := tx.LikeCount.Update().
				Where(likecount.BizTypeEQ(bizType), likecount.ItemIDEQ(itemID)).
				AddCount(delta).
				Save(ctx)
			return retryErr
		}
		return err
	}

	return nil
}

func likedDB(ctx context.Context, client *ent.Client, userID int, bizType string, itemID int64) (bool, error) {
	return client.LikeRecord.Query().
		Where(
			likerecord.UserIDEQ(userID),
			likerecord.BizTypeEQ(bizType),
			likerecord.ItemIDEQ(itemID),
			likerecord.StatusEQ(1),
		).
		Exist(ctx)
}

// likersDB returns all user IDs that liked an item. It is used to rebuild the
// Redis relation Set after an expiration or a cache flush.
func likersDB(ctx context.Context, client *ent.Client, bizType string, itemID int64) ([]int, error) {
	records, err := client.LikeRecord.Query().
		Where(
			likerecord.BizTypeEQ(bizType),
			likerecord.ItemIDEQ(itemID),
			likerecord.StatusEQ(1),
		).
		Select(likerecord.FieldUserID).
		All(ctx)
	if err != nil {
		return nil, err
	}

	ids := make([]int, 0, len(records))
	for _, record := range records {
		ids = append(ids, record.UserID)
	}

	return ids, nil
}

func likeCountDB(ctx context.Context, client *ent.Client, bizType string, itemID int64) (int64, error) {
	countRow, err := client.LikeCount.Query().
		Where(likecount.BizTypeEQ(bizType), likecount.ItemIDEQ(itemID)).
		Only(ctx)
	if err == nil {
		return countRow.Count, nil
	}
	if !ent.IsNotFound(err) {
		return 0, err
	}

	// The counter row may not exist for legacy data, derive it from records.
	count, err := client.LikeRecord.Query().
		Where(
			likerecord.BizTypeEQ(bizType),
			likerecord.ItemIDEQ(itemID),
			likerecord.StatusEQ(1),
		).
		Count(ctx)
	if err != nil {
		return 0, err
	}

	return int64(count), nil
}

// likedPageDB returns one page of liked items ordered by the last like time.
// updated_at is used instead of created_at so re-liking an item moves it back
// to the top of the list.
func likedPageDB(ctx context.Context, client *ent.Client, userID int, bizType string, offset, size int) ([]*ent.LikeRecord, bool, error) {
	query := client.LikeRecord.Query().
		Where(likerecord.UserIDEQ(userID), likerecord.StatusEQ(1))
	if bizType != "" {
		query = query.Where(likerecord.BizTypeEQ(bizType))
	}

	records, err := query.
		Order(ent.Desc(likerecord.FieldUpdatedAt), ent.Desc(likerecord.FieldID)).
		Offset(offset).
		Limit(size + 1).
		All(ctx)
	if err != nil {
		return nil, false, err
	}

	hasMore := len(records) > size
	if hasMore {
		records = records[:size]
	}

	return records, hasMore, nil
}

func likeCountsDB(ctx context.Context, client *ent.Client, bizType string, itemIDs []int64) (map[int64]int64, error) {
	result := make(map[int64]int64, len(itemIDs))
	if len(itemIDs) == 0 {
		return result, nil
	}

	rows, err := client.LikeCount.Query().
		Where(likecount.BizTypeEQ(bizType), likecount.ItemIDIn(itemIDs...)).
		All(ctx)
	if err != nil {
		return nil, err
	}

	for _, row := range rows {
		result[row.ItemID] = row.Count
	}

	// Legacy rows may not have a counter entry yet.
	for _, itemID := range itemIDs {
		if _, ok := result[itemID]; ok {
			continue
		}

		count, err := likeCountDB(ctx, client, bizType, itemID)
		if err != nil {
			return nil, err
		}
		result[itemID] = count
	}

	return result, nil
}

// fileInfoDB loads the requested files together with their ancestor chain so
// their full paths can be built without querying once per row. Ancestors are
// fetched level by level in batches.
func fileInfoDB(ctx context.Context, client *ent.Client, ids []int64) (map[int64]*ent.File, map[int64]string, error) {
	files := make(map[int64]*ent.File, len(ids))
	paths := make(map[int64]string, len(ids))
	if len(ids) == 0 {
		return files, paths, nil
	}

	topIDs := make(map[int]struct{}, len(ids))
	frontier := make([]int, 0, len(ids))
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		fileID := int(id)
		if _, ok := topIDs[fileID]; ok {
			continue
		}
		topIDs[fileID] = struct{}{}
		frontier = append(frontier, fileID)
	}

	const maxDepth = 64
	all := make(map[int]*ent.File, len(frontier))
	visited := make(map[int]struct{}, len(frontier))

	for depth := 0; depth < maxDepth && len(frontier) > 0; depth++ {
		rows, err := client.File.Query().Where(file.IDIn(frontier...)).All(ctx)
		if err != nil {
			return nil, nil, err
		}

		next := make([]int, 0, len(rows))
		for _, row := range rows {
			all[row.ID] = row
			if _, ok := visited[row.ID]; ok {
				continue
			}
			visited[row.ID] = struct{}{}
			if row.FileChildren > 0 {
				if _, ok := visited[row.FileChildren]; !ok {
					next = append(next, row.FileChildren)
				}
			}
		}

		frontier = next
	}

	for id := range topIDs {
		f, ok := all[id]
		if !ok {
			continue
		}
		files[int64(id)] = f
		paths[int64(id)] = buildFilePath(f, all)
	}

	return files, paths, nil
}

// buildFilePath walks the loaded ancestor chain and returns the URI in the same
// format as the file list API, e.g. cloudreve://my/movies/demo.mp4. The root
// folder has an empty name and is skipped.
func buildFilePath(f *ent.File, all map[int]*ent.File) string {
	parts := make([]string, 0, 8)
	seen := make(map[int]struct{}, 8)

	current := f
	for depth := 0; depth < 64 && current != nil; depth++ {
		if _, ok := seen[current.ID]; ok {
			break
		}
		seen[current.ID] = struct{}{}

		if current.Name != "" {
			parts = append(parts, current.Name)
		}

		if current.FileChildren <= 0 {
			break
		}
		parent, ok := all[current.FileChildren]
		if !ok {
			break
		}
		current = parent
	}

	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}

	root, err := fs.NewUriFromString(constants.CloudreveScheme + "://" + string(constants.FileSystemMy))
	if err != nil {
		return "/" + strings.Join(parts, "/")
	}
	if len(parts) == 0 {
		return root.String()
	}

	return root.Join(parts...).String()
}

// fileMetadataDB loads metadata of the given files in one query.
func fileMetadataDB(ctx context.Context, client *ent.Client, ids []int64) (map[int64]map[string]string, error) {
	result := make(map[int64]map[string]string, len(ids))
	if len(ids) == 0 {
		return result, nil
	}

	fileIDs := make([]int, 0, len(ids))
	for _, id := range ids {
		if id > 0 {
			fileIDs = append(fileIDs, int(id))
		}
	}

	rows, err := client.Metadata.Query().
		Where(metadata.FileIDIn(fileIDs...), metadata.IsPublic(true)).
		All(ctx)
	if err != nil {
		return nil, err
	}

	for _, row := range rows {
		if _, ok := result[int64(row.FileID)]; !ok {
			result[int64(row.FileID)] = make(map[string]string)
		}
		result[int64(row.FileID)][row.Name] = row.Value
	}

	return result, nil
}
