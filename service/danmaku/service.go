package danmaku

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/cloudreve/Cloudreve/v4/application/dependency"
	"github.com/cloudreve/Cloudreve/v4/ent"
	entdanmaku "github.com/cloudreve/Cloudreve/v4/ent/danmaku"
	entdanmakublock "github.com/cloudreve/Cloudreve/v4/ent/danmakublock"
	entuser "github.com/cloudreve/Cloudreve/v4/ent/user"
	"github.com/cloudreve/Cloudreve/v4/inventory"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/fs"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/manager"
	"github.com/cloudreve/Cloudreve/v4/pkg/hashid"
	"github.com/cloudreve/Cloudreve/v4/pkg/mediameta"
	"github.com/cloudreve/Cloudreve/v4/pkg/serializer"
	"github.com/gin-gonic/gin"
	"github.com/gofrs/uuid"
)

const fallbackDurationMs = 24 * 60 * 60 * 1000

type createParams struct {
	FileID      int
	Content     string
	PositionMs  int
	Mode        int
	Color       int
	FontSize    int
	ClientMsgID string
}

// Send creates a danmaku for the current user.
func (s *SendService) Send(c *gin.Context) (*SendResponse, error) {
	dep := dependency.FromContext(c)
	user := inventory.UserFromContext(c)
	if user == nil || user.ID == 0 {
		return nil, serializer.NewError(serializer.CodeCheckLogin, "Please login first", nil)
	}

	ctx := c.Request.Context()
	if !dep.SettingProvider().DanmakuEnabled(ctx) {
		return nil, danmakuError(serializer.CodeDanmakuDisabled, "Danmaku is disabled", nil)
	}

	fileID, err := decodeFileID(dep, s.FileID)
	if err != nil {
		return nil, err
	}

	file, err := loadReadableFile(ctx, dep, user, fileID)
	if err != nil {
		return nil, err
	}

	params := &createParams{
		FileID:      fileID,
		Content:     s.Content,
		PositionMs:  s.PositionMs,
		Mode:        s.Mode,
		Color:       s.Color,
		FontSize:    s.FontSize,
		ClientMsgID: strings.TrimSpace(s.ClientMsgID),
	}
	if err := validateCreateParams(file, params); err != nil {
		return nil, err
	}

	row, _, err := createDanmaku(ctx, dep, user, params)
	if err != nil {
		return nil, err
	}

	return &SendResponse{
		ID:         int64(row.ID),
		Status:     row.Status,
		PositionMs: row.PositionMs,
		CreatedAt:  row.CreatedAt.UnixMilli(),
	}, nil
}

// List returns danmaku in the requested time window, sorted by position and ID.
func (s *ListService) List(c *gin.Context) (*ListResponse, error) {
	dep := dependency.FromContext(c)
	user := inventory.UserFromContext(c)
	if user == nil || user.ID == 0 {
		return nil, serializer.NewError(serializer.CodeCheckLogin, "Please login first", nil)
	}

	ctx := c.Request.Context()
	if !dep.SettingProvider().DanmakuEnabled(ctx) {
		return nil, danmakuError(serializer.CodeDanmakuDisabled, "Danmaku is disabled", nil)
	}

	fileID, err := decodeFileID(dep, s.FileID)
	if err != nil {
		return nil, err
	}

	if _, err := loadReadableFile(ctx, dep, user, fileID); err != nil {
		return nil, err
	}

	fromMs, toMs, err := normalizeWindow(s.FromMs, s.ToMs)
	if err != nil {
		return nil, err
	}

	pageSize := s.PageSize
	if pageSize <= 0 {
		pageSize = DefaultPageSize
	}
	if pageSize > MaxPageSize {
		pageSize = MaxPageSize
	}

	cur, err := decodeCursor(s.Cursor)
	if err != nil {
		return nil, err
	}

	client := dep.DBClient()
	blocked, err := blockedUserIDs(ctx, client, user.ID)
	if err != nil {
		dep.Logger().Warning("Failed to load danmaku block list: %s", err)
		blocked = nil
	}
	blockedSet := make(map[int]struct{}, len(blocked))
	for _, id := range blocked {
		blockedSet[id] = struct{}{}
	}

	var items []*DanmakuItem
	if cur == nil {
		if cached, ok := cacheReadWindow(dep, fileID, fromMs, toMs, blockedSet); ok {
			items = cached
			currentOwner := hashid.EncodeUserID(dep.HashIDEncoder(), user.ID)
			for _, item := range items {
				item.Self = item.Owner != nil && item.Owner.ID == currentOwner
			}
		}
	}

	if items == nil {
		items, err = queryDanmakuWindow(ctx, dep, client, fileID, fromMs, toMs, blocked, cur, pageSize, user.ID)
		if err != nil {
			return nil, err
		}
	}

	pending, err := queryOwnPending(ctx, dep, client, fileID, fromMs, toMs, user.ID, cur)
	if err != nil {
		dep.Logger().Warning("Failed to load own pending danmaku: %s", err)
	} else {
		items = mergeItems(items, pending)
	}

	sortItems(items)

	hasMore := len(items) > pageSize
	if hasMore {
		items = items[:pageSize]
	}

	nextCursor := ""
	if len(items) > 0 {
		nextCursor = encodeCursor(items[len(items)-1])
	}

	return &ListResponse{
		Items:      items,
		NextCursor: nextCursor,
		HasMore:    hasMore,
	}, nil
}

// Delete soft deletes a danmaku owned by the current user or by an admin.
func (s *DeleteService) Delete(c *gin.Context) error {
	dep := dependency.FromContext(c)
	user := inventory.UserFromContext(c)
	if user == nil || user.ID == 0 {
		return serializer.NewError(serializer.CodeCheckLogin, "Please login first", nil)
	}

	ctx := c.Request.Context()
	id, err := strconv.ParseInt(strings.TrimSpace(s.ID), 10, 64)
	if err != nil || id <= 0 {
		return danmakuError(serializer.CodeDanmakuNotFound, "Danmaku not found", err)
	}

	client := dep.DBClient()
	row, err := client.Danmaku.Get(ctx, int(id))
	if err != nil {
		if ent.IsNotFound(err) {
			return danmakuError(serializer.CodeDanmakuNotFound, "Danmaku not found", nil)
		}
		return serializer.NewError(serializer.CodeDBError, "Failed to load danmaku", err)
	}

	if row.Status == StatusDeleted {
		return danmakuError(serializer.CodeDanmakuNotFound, "Danmaku not found", nil)
	}

	if row.OwnerID != user.ID && !isAdmin(user) {
		return danmakuError(serializer.CodeDanmakuForbidden, "You cannot delete this danmaku", nil)
	}

	now := time.Now()
	if err := client.Danmaku.UpdateOneID(row.ID).
		SetStatus(StatusDeleted).
		SetDeletedAt(now).
		Exec(ctx); err != nil {
		return serializer.NewError(serializer.CodeDBError, "Failed to delete danmaku", err)
	}

	cacheInvalidateBucket(ctx, dep, row.FileID, row.PositionMs)
	cacheInvalidateRecent(dep, row.FileID)
	hub(dep).Broadcast(row.FileID, retractFrame(int64(row.ID)))
	writeModerationLog(ctx, dep, int64(row.ID), "audit", "delete", "", user.ID, "")
	return nil
}

// createDanmaku validates, persists and broadcasts a new danmaku. It is shared
// by the HTTP API and the websocket send frame.
func createDanmaku(ctx context.Context, dep dependency.Dep, user *ent.User, params *createParams) (*ent.Danmaku, *DanmakuItem, error) {
	client := dep.DBClient()

	if params.ClientMsgID != "" {
		existing, err := client.Danmaku.Query().Where(
			entdanmaku.FileID(params.FileID),
			entdanmaku.OwnerID(user.ID),
			entdanmaku.ClientMsgID(params.ClientMsgID),
		).First(ctx)
		if err == nil {
			if existing.Status == StatusDeleted {
				return nil, nil, danmakuError(serializer.CodeDanmakuNotFound, "Danmaku not found", nil)
			}
			return existing, buildItem(dep, existing, user, true), nil
		}
		if !ent.IsNotFound(err) {
			return nil, nil, serializer.NewError(serializer.CodeDBError, "Failed to check duplicate danmaku", err)
		}
	} else {
		params.ClientMsgID = uuid.Must(uuid.NewV4()).String()
	}

	if err := acquireSendRate(ctx, dep, user.ID); err != nil {
		return nil, nil, err
	}

	if err := acquireDuplicateCheck(ctx, dep, params.FileID, user.ID, params.Content); err != nil {
		return nil, nil, err
	}

	row, err := client.Danmaku.Create().
		SetFileID(params.FileID).
		SetOwnerID(user.ID).
		SetContent(params.Content).
		SetPositionMs(params.PositionMs).
		SetMode(params.Mode).
		SetColor(params.Color).
		SetFontSize(params.FontSize).
		// The moderation pipeline is not enabled yet. Every danmaku is
		// published immediately; status 0 stays reserved for future review.
		SetStatus(StatusPublished).
		SetClientMsgID(params.ClientMsgID).
		Save(ctx)
	if err != nil {
		if ent.IsConstraintError(err) {
			existing, getErr := client.Danmaku.Query().Where(
				entdanmaku.FileID(params.FileID),
				entdanmaku.OwnerID(user.ID),
				entdanmaku.ClientMsgID(params.ClientMsgID),
			).First(ctx)
			if getErr == nil {
				return existing, buildItem(dep, existing, user, true), nil
			}
		}
		return nil, nil, serializer.NewError(serializer.CodeDBError, "Failed to create danmaku", err)
	}

	// The broadcast frame is shared by every room member, so it must not carry
	// a per-viewer "self" marker. History responses compute it per requester.
	item := buildItem(dep, row, user, false)
	item.FileID = params.FileID
	cacheAppendSegment(dep, item)
	cacheAppendRecent(dep, params.FileID, item)
	hub(dep).Broadcast(params.FileID, danmakuFrame(item))

	return row, item, nil
}

func validateCreateParams(file fs.File, params *createParams) error {
	content, err := normalizeContent(params.Content, params.Mode)
	if err != nil {
		return err
	}
	params.Content = content

	if params.Mode == 0 {
		params.Mode = ModeScroll
	}
	switch params.Mode {
	case ModeScroll, ModeTop, ModeBottom:
	default:
		return danmakuError(serializer.CodeDanmakuInvalidOption, "Invalid danmaku mode", nil)
	}

	if params.Color == 0 {
		params.Color = DefaultColor
	}
	if _, ok := allowedColors[params.Color]; !ok {
		return danmakuError(serializer.CodeDanmakuInvalidOption, "Invalid danmaku color", nil)
	}

	if params.FontSize == 0 {
		params.FontSize = DefaultFontSize
	}
	if params.FontSize < 1 || params.FontSize > 3 {
		return danmakuError(serializer.CodeDanmakuInvalidOption, "Invalid danmaku font size", nil)
	}

	durationMs := fallbackDurationMs
	if metadata := file.Metadata(); metadata != nil {
		if raw, ok := metadata[mediameta.StreamMediaDuration]; ok {
			if seconds, err := strconv.ParseFloat(raw, 64); err == nil && seconds > 0 {
				durationMs = int(seconds*1000) + 1000
			}
		}
	}

	if params.PositionMs < 0 || params.PositionMs >= durationMs {
		return danmakuError(serializer.CodeDanmakuPositionOutOfRange, "Danmaku position is out of range", nil)
	}

	if params.ClientMsgID == "" {
		params.ClientMsgID = uuid.Must(uuid.NewV4()).String()
	}
	return nil
}

func normalizeContent(content string, mode int) (string, error) {
	content = strings.TrimSpace(content)
	var b strings.Builder
	for _, r := range content {
		switch {
		case r == '\n' || r == '\r':
			continue
		case r == '\t':
			r = ' '
		case r >= 0x200b && r <= 0x200d:
			continue
		case r == 0xfeff:
			continue
		case r < 0x20 && r != ' ':
			continue
		case unicode.IsSpace(r):
			r = ' '
		}
		b.WriteRune(r)
	}

	normalized := strings.Join(strings.Fields(b.String()), " ")
	if normalized == "" {
		return "", serializer.NewError(serializer.CodeParamErr, "Danmaku content cannot be empty", nil)
	}

	limit := MaxContentLength
	if mode == ModeTop || mode == ModeBottom {
		limit = MaxFixedContentLength
	}
	if utf8.RuneCountInString(normalized) > limit {
		return "", serializer.NewError(serializer.CodeParamErr, fmt.Sprintf("Danmaku content exceeds %d characters", limit), nil)
	}

	return normalized, nil
}

func normalizeWindow(fromMs, toMs int) (int, int, error) {
	if fromMs < 0 {
		fromMs = 0
	}
	if toMs <= 0 {
		toMs = fromMs + BucketSizeMs
	}
	if toMs <= fromMs {
		return 0, 0, serializer.NewError(serializer.CodeParamErr, "Invalid danmaku time window", nil)
	}
	if (toMs/BucketSizeMs)-(fromMs/BucketSizeMs)+1 > MaxBucketsPerRequest {
		return 0, 0, serializer.NewError(serializer.CodeParamErr, "Danmaku window exceeds 90 seconds", nil)
	}
	return fromMs, toMs, nil
}

func queryDanmakuWindow(ctx context.Context, dep dependency.Dep, client *ent.Client, fileID, fromMs, toMs int,
	blocked []int, cur *cursor, pageSize, userID int) ([]*DanmakuItem, error) {
	q := client.Danmaku.Query().Where(
		entdanmaku.FileID(fileID),
		entdanmaku.StatusEQ(StatusPublished),
		entdanmaku.PositionMsGTE(fromMs),
		entdanmaku.PositionMsLTE(toMs),
	)
	if len(blocked) > 0 {
		q = q.Where(entdanmaku.OwnerIDNotIn(blocked...))
	}
	if cur != nil {
		q = q.Where(entdanmaku.Or(
			entdanmaku.PositionMsGT(cur.PositionMs),
			entdanmaku.And(
				entdanmaku.PositionMsEQ(cur.PositionMs),
				entdanmaku.IDGT(int(cur.ID)),
			),
		))
	}

	rows, err := q.Order(ent.Asc(entdanmaku.FieldPositionMs), ent.Asc(entdanmaku.FieldID)).Limit(pageSize + 1).All(ctx)
	if err != nil {
		return nil, serializer.NewError(serializer.CodeDBError, "Failed to list danmaku", err)
	}

	owners, err := loadOwners(ctx, client, rows)
	if err != nil {
		return nil, serializer.NewError(serializer.CodeDBError, "Failed to load danmaku authors", err)
	}

	items := make([]*DanmakuItem, 0, len(rows))
	for _, row := range rows {
		owner := owners[row.OwnerID]
		items = append(items, buildItem(dep, row, owner, row.OwnerID == userID))
	}

	if cur == nil && len(items) <= pageSize {
		cacheFillWindow(dep, fileID, fromMs, toMs, items)
	}

	return items, nil
}

func queryOwnPending(ctx context.Context, dep dependency.Dep, client *ent.Client, fileID, fromMs, toMs, userID int, cur *cursor) ([]*DanmakuItem, error) {
	q := client.Danmaku.Query().Where(
		entdanmaku.FileID(fileID),
		entdanmaku.OwnerID(userID),
		entdanmaku.StatusEQ(StatusPending),
		entdanmaku.PositionMsGTE(fromMs),
		entdanmaku.PositionMsLTE(toMs),
	)
	if cur != nil {
		q = q.Where(entdanmaku.Or(
			entdanmaku.PositionMsGT(cur.PositionMs),
			entdanmaku.And(
				entdanmaku.PositionMsEQ(cur.PositionMs),
				entdanmaku.IDGT(int(cur.ID)),
			),
		))
	}

	rows, err := q.Order(ent.Asc(entdanmaku.FieldPositionMs), ent.Asc(entdanmaku.FieldID)).Limit(MaxPageSize).All(ctx)
	if err != nil {
		return nil, err
	}

	user, err := client.User.Get(ctx, userID)
	if err != nil {
		return nil, err
	}

	items := make([]*DanmakuItem, 0, len(rows))
	for _, row := range rows {
		items = append(items, buildItem(dep, row, user, true))
	}
	return items, nil
}

func loadOwners(ctx context.Context, client *ent.Client, rows []*ent.Danmaku) (map[int]*ent.User, error) {
	ids := make([]int, 0, len(rows))
	seen := make(map[int]struct{}, len(rows))
	for _, row := range rows {
		if _, ok := seen[row.OwnerID]; ok {
			continue
		}
		seen[row.OwnerID] = struct{}{}
		ids = append(ids, row.OwnerID)
	}
	if len(ids) == 0 {
		return map[int]*ent.User{}, nil
	}

	users, err := client.User.Query().Where(entuser.IDIn(ids...)).All(ctx)
	if err != nil {
		return nil, err
	}

	res := make(map[int]*ent.User, len(users))
	for _, user := range users {
		res[user.ID] = user
	}
	return res, nil
}

func blockedUserIDs(ctx context.Context, client *ent.Client, userID int) ([]int, error) {
	return client.DanmakuBlock.Query().
		Where(entdanmakublock.UserID(userID)).
		Select(entdanmakublock.FieldBlockedUserID).
		Ints(ctx)
}

func buildItem(dep dependency.Dep, row *ent.Danmaku, owner *ent.User, self bool) *DanmakuItem {
	item := &DanmakuItem{
		FileID:     row.FileID,
		ID:         int64(row.ID),
		Content:    row.Content,
		PositionMs: row.PositionMs,
		Mode:       row.Mode,
		Color:      row.Color,
		FontSize:   row.FontSize,
		Status:     row.Status,
		CreatedAt:  row.CreatedAt.UnixMilli(),
		Self:       self,
	}
	if owner != nil {
		item.Owner = &DanmakuOwner{
			ID:     hashid.EncodeUserID(dep.HashIDEncoder(), owner.ID),
			Nick:   owner.Nick,
			Avatar: owner.Avatar,
		}
	}
	return item
}

func loadReadableFile(ctx context.Context, dep dependency.Dep, user *ent.User, fileID int) (fs.File, error) {
	m := manager.NewFileManager(dep, user)
	defer m.Recycle()

	file, err := m.TraverseFile(ctx, fileID)
	if err != nil || file == nil || file.IsNil() {
		if err != nil {
			dep.Logger().Debug("Failed to traverse file %d for danmaku: %s", fileID, err)
		}
		return nil, danmakuError(serializer.CodeDanmakuNotFound, "File not found", err)
	}

	if file.Type() != types.FileTypeFile || file.InTrashBin() {
		return nil, danmakuError(serializer.CodeDanmakuNotFound, "File not found", nil)
	}

	return file, nil
}

func decodeFileID(dep dependency.Dep, raw string) (int, error) {
	id, err := dep.HashIDEncoder().Decode(strings.TrimSpace(raw), hashid.FileID)
	if err != nil || id <= 0 {
		return 0, danmakuError(serializer.CodeDanmakuNotFound, "File not found", err)
	}
	return id, nil
}

func isAdmin(user *ent.User) bool {
	if user == nil || user.Edges.Group == nil || user.Edges.Group.Permissions == nil {
		return false
	}
	return user.Edges.Group.Permissions.Enabled(int(types.GroupPermissionIsAdmin))
}

func mergeItems(base, extra []*DanmakuItem) []*DanmakuItem {
	if len(extra) == 0 {
		return base
	}

	seen := make(map[int64]struct{}, len(base))
	for _, item := range base {
		seen[item.ID] = struct{}{}
	}

	res := base
	for _, item := range extra {
		if _, ok := seen[item.ID]; ok {
			continue
		}
		res = append(res, item)
	}
	return res
}

func sortItems(items []*DanmakuItem) {
	if len(items) < 2 {
		return
	}
	// Simple insertion sort: pages are small and mostly sorted already.
	for i := 1; i < len(items); i++ {
		for j := i; j > 0; j-- {
			if items[j-1].PositionMs < items[j].PositionMs {
				break
			}
			if items[j-1].PositionMs == items[j].PositionMs && items[j-1].ID <= items[j].ID {
				break
			}
			items[j-1], items[j] = items[j], items[j-1]
		}
	}
}

func encodeCursor(item *DanmakuItem) string {
	raw := strconv.Itoa(item.PositionMs) + ":" + strconv.FormatInt(item.ID, 10)
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeCursor(raw string) (*cursor, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}

	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, serializer.NewError(serializer.CodeParamErr, "Invalid cursor", err)
	}

	parts := strings.SplitN(string(decoded), ":", 2)
	if len(parts) != 2 {
		return nil, serializer.NewError(serializer.CodeParamErr, "Invalid cursor", nil)
	}

	position, err := strconv.Atoi(parts[0])
	if err != nil || position < 0 {
		return nil, serializer.NewError(serializer.CodeParamErr, "Invalid cursor", err)
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || id <= 0 {
		return nil, serializer.NewError(serializer.CodeParamErr, "Invalid cursor", err)
	}

	return &cursor{PositionMs: position, ID: id}, nil
}

func danmakuFrame(item *DanmakuItem) []byte {
	payload := map[string]any{
		"type":    "danmaku",
		"eventId": strconv.FormatInt(item.ID, 10),
		"data":    item,
	}
	raw, _ := json.Marshal(payload)
	return raw
}

func retractFrame(id int64) []byte {
	payload := map[string]any{
		"type": "retract",
		"id":   id,
	}
	raw, _ := json.Marshal(payload)
	return raw
}

func errorFrame(code int, message string) []byte {
	payload := map[string]any{
		"type":    "error",
		"code":    code,
		"message": message,
	}
	raw, _ := json.Marshal(payload)
	return raw
}
