package danmaku

import (
	"context"
	"time"

	"github.com/cloudreve/Cloudreve/v4/application/dependency"
	"github.com/cloudreve/Cloudreve/v4/ent"
	entdanmaku "github.com/cloudreve/Cloudreve/v4/ent/danmaku"
	"github.com/cloudreve/Cloudreve/v4/ent/file"
	"github.com/cloudreve/Cloudreve/v4/inventory"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/manager"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/manager/entitysource"
	"github.com/cloudreve/Cloudreve/v4/pkg/hashid"
	"github.com/cloudreve/Cloudreve/v4/pkg/serializer"
	"github.com/cloudreve/Cloudreve/v4/service/explorer"
	"github.com/gin-gonic/gin"
)

const (
	// mineDefaultPageSize is the default page size of the "my danmaku" list.
	mineDefaultPageSize = 20
	// mineMaxPageSize is the maximum page size of the "my danmaku" list.
	mineMaxPageSize = 100
)

type (
	// MineParamCtx is the context key of MineService.
	MineParamCtx struct{}
	// MineService lists danmaku sent by the current user, newest first.
	MineService struct {
		Page     int `form:"page"`
		PageSize int `form:"pageSize"`
	}

	// MineDanmakuItem is a danmaku with the file it belongs to.
	MineDanmakuItem struct {
		DanmakuItem
		File *explorer.FileWithUrlResponse `json:"file,omitempty"`
	}

	// MineListResponse is the response of the "my danmaku" list API.
	MineListResponse struct {
		Items    []*MineDanmakuItem `json:"items"`
		Total    int                `json:"total"`
		Page     int                `json:"page"`
		PageSize int                `json:"pageSize"`
		Expires  *time.Time         `json:"expires,omitempty"`
	}
)

// List returns a page of danmaku sent by the current user, newest first. Each
// item carries the source file with a temporary playable URL.
func (s *MineService) List(c *gin.Context) (*MineListResponse, error) {
	dep := dependency.FromContext(c)
	user := inventory.UserFromContext(c)
	if user == nil || user.ID == 0 {
		return nil, serializer.NewError(serializer.CodeCheckLogin, "Please login first", nil)
	}

	ctx := c.Request.Context()
	if !dep.SettingProvider().DanmakuEnabled(ctx) {
		return nil, danmakuError(serializer.CodeDanmakuDisabled, "Danmaku is disabled", nil)
	}

	page := s.Page
	if page <= 0 {
		page = 1
	}
	pageSize := s.PageSize
	if pageSize <= 0 {
		pageSize = mineDefaultPageSize
	}
	if pageSize > mineMaxPageSize {
		pageSize = mineMaxPageSize
	}

	client := dep.DBClient()
	q := client.Danmaku.Query().Where(
		entdanmaku.OwnerID(user.ID),
		entdanmaku.StatusNEQ(StatusDeleted),
	)

	total, err := q.Clone().Count(ctx)
	if err != nil {
		return nil, serializer.NewError(serializer.CodeDBError, "Failed to count own danmaku", err)
	}

	rows, err := q.Order(ent.Desc(entdanmaku.FieldCreatedAt), ent.Desc(entdanmaku.FieldID)).
		Offset((page - 1) * pageSize).
		Limit(pageSize).
		All(ctx)
	if err != nil {
		return nil, serializer.NewError(serializer.CodeDBError, "Failed to list own danmaku", err)
	}

	items := make([]*MineDanmakuItem, 0, len(rows))
	for _, row := range rows {
		items = append(items, &MineDanmakuItem{DanmakuItem: *buildItem(dep, row, user, true)})
	}

	expires := attachMineFileInfo(ctx, dep, client, dep.HashIDEncoder(), items, user)

	return &MineListResponse{
		Items:    items,
		Total:    total,
		Page:     page,
		PageSize: pageSize,
		Expires:  expires,
	}, nil
}

// attachMineFileInfo fills the file info of each danmaku and returns the
// earliest expiration time of the generated URLs.
func attachMineFileInfo(ctx context.Context, dep dependency.Dep, client *ent.Client, hasher hashid.Encoder,
	items []*MineDanmakuItem, requester *ent.User) *time.Time {
	if len(items) == 0 {
		return nil
	}

	ids := make([]int, 0, len(items))
	seen := make(map[int]struct{}, len(items))
	for _, item := range items {
		if item.FileID <= 0 {
			continue
		}
		if _, ok := seen[item.FileID]; ok {
			continue
		}
		seen[item.FileID] = struct{}{}
		ids = append(ids, item.FileID)
	}
	if len(ids) == 0 {
		return nil
	}

	files, err := client.File.Query().Where(file.IDIn(ids...)).All(ctx)
	if err != nil {
		dep.Logger().Warning("Failed to load files for own danmaku: %s", err)
		return nil
	}

	fileMap := make(map[int]*ent.File, len(files))
	for _, f := range files {
		fileMap[f.ID] = f
	}

	for _, item := range items {
		f, ok := fileMap[item.FileID]
		if !ok {
			continue
		}

		item.File = &explorer.FileWithUrlResponse{
			FileResponse: explorer.FileResponse{
				Type:      f.Type,
				ID:        hashid.EncodeFileID(hasher, f.ID),
				Name:      f.Name,
				CreatedAt: f.CreatedAt,
				UpdatedAt: f.UpdatedAt,
				Size:      f.Size,
				Owned:     f.OwnerID == requester.ID,
			},
		}
	}

	return attachMineFileUrls(ctx, dep, items, fileMap, requester)
}

// attachMineFileUrls generates temporary playable URLs for the files of the
// requester. The primary entity is used directly so path lookup does not block
// URL generation, and one failed file does not affect the remaining items.
func attachMineFileUrls(ctx context.Context, dep dependency.Dep, items []*MineDanmakuItem,
	files map[int]*ent.File, requester *ent.User) *time.Time {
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

		f, ok := files[item.FileID]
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
		return nil
	}

	m := manager.NewFileManager(dep, requester)
	defer m.Recycle()

	expires := time.Now().Add(dep.SettingProvider().EntityUrlValidDuration(ctx))
	speedLimit := int64(0)
	if requester.Edges.Group != nil {
		speedLimit = int64(requester.Edges.Group.SpeedLimit)
	}

	generated := false
	for _, target := range targets {
		source, err := m.GetEntitySource(ctx, target.entityID)
		if err != nil {
			dep.Logger().Warning("Failed to load entity source for danmaku file %d: %s", target.entityID, err)
			continue
		}

		url, err := source.Url(ctx,
			entitysource.WithExpire(&expires),
			entitysource.WithDownload(false),
			entitysource.WithSpeedLimit(speedLimit),
			entitysource.WithDisplayName(target.name),
		)
		if err != nil {
			dep.Logger().Warning("Failed to generate URL for danmaku file %d: %s", target.entityID, err)
			continue
		}
		if url.Url == "" {
			continue
		}

		items[target.index].File.Urls = []manager.EntityUrl{{Url: url.Url}}
		if url.ExpireAt != nil && url.ExpireAt.Before(expires) {
			expires = *url.ExpireAt
		}
		generated = true
	}

	if !generated {
		return nil
	}
	return &expires
}
