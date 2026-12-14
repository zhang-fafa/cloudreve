package danmaku

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/cloudreve/Cloudreve/v4/application/dependency"
	"github.com/cloudreve/Cloudreve/v4/ent"
	entdanmaku "github.com/cloudreve/Cloudreve/v4/ent/danmaku"
	entinteractionreport "github.com/cloudreve/Cloudreve/v4/ent/interactionreport"
	entuser "github.com/cloudreve/Cloudreve/v4/ent/user"
	"github.com/cloudreve/Cloudreve/v4/inventory"
	"github.com/cloudreve/Cloudreve/v4/pkg/hashid"
	"github.com/cloudreve/Cloudreve/v4/pkg/serializer"
	"github.com/gin-gonic/gin"
)

const (
	// ReportBizDanmaku is the business type used by interaction reports.
	ReportBizDanmaku = "danmaku"

	reportDefaultPageSize = 20
	reportMaxPageSize     = 100
)

type (
	// AdminReportsParamCtx is the context key of AdminListReportsService.
	AdminReportsParamCtx struct{}
	// AdminListReportsService lists danmaku reports for administrators.
	AdminListReportsService struct {
		Page     int  `form:"page"`
		PageSize int  `form:"pageSize"`
		Status   *int `form:"status"`
	}

	// AdminHideParamCtx is the context key of AdminHideService.
	AdminHideParamCtx struct{}
	// AdminHideService hides or restores a danmaku.
	AdminHideService struct {
		ID     string `uri:"id" binding:"required"`
		Hidden *bool  `json:"hidden" binding:"required"`
	}

	// AdminReportItem is one report with its danmaku snapshot.
	AdminReportItem struct {
		ID         int64         `json:"id"`
		BizType    string        `json:"bizType"`
		ItemID     int64         `json:"itemId"`
		ReasonCode int           `json:"reasonCode"`
		Detail     string        `json:"detail"`
		Status     int           `json:"status"`
		CreatedAt  int64         `json:"createdAt"`
		Reporter   *DanmakuOwner `json:"reporter,omitempty"`
		Danmaku    *DanmakuItem  `json:"danmaku,omitempty"`
	}

	// AdminReportListResponse is the response of the report list API.
	AdminReportListResponse struct {
		Items    []*AdminReportItem `json:"items"`
		Total    int                `json:"total"`
		Page     int                `json:"page"`
		PageSize int                `json:"pageSize"`
	}

	// AdminHideResponse is the response of the hide/restore API.
	AdminHideResponse struct {
		ID     int64 `json:"id"`
		Status int   `json:"status"`
	}
)

// Report submits a report for a danmaku.
func (s *ReportService) Report(c *gin.Context) (*ReportResponse, error) {
	dep := dependency.FromContext(c)
	user := inventory.UserFromContext(c)
	if user == nil || user.ID == 0 {
		return nil, serializer.NewError(serializer.CodeCheckLogin, "Please login first", nil)
	}

	if strings.ToLower(strings.TrimSpace(s.BizType)) != ReportBizDanmaku {
		return nil, serializer.NewError(serializer.CodeInteractInvalidBizType, "Unsupported business type", nil)
	}
	if s.ItemID <= 0 {
		return nil, serializer.NewError(serializer.CodeParamErr, "Invalid itemId", nil)
	}
	if s.ReasonCode < 1 || s.ReasonCode > 6 {
		return nil, serializer.NewError(serializer.CodeParamErr, "Invalid report reason", nil)
	}

	ctx := c.Request.Context()
	client := dep.DBClient()

	row, err := client.Danmaku.Get(ctx, int(s.ItemID))
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, danmakuError(serializer.CodeDanmakuNotFound, "Danmaku not found", nil)
		}
		return nil, serializer.NewError(serializer.CodeDBError, "Failed to load danmaku", err)
	}
	if row.Status == StatusDeleted || row.Status == StatusRejected {
		return nil, danmakuError(serializer.CodeDanmakuNotFound, "Danmaku not found", nil)
	}
	if row.OwnerID == user.ID {
		return nil, danmakuError(serializer.CodeDanmakuReportDuplicate, "You cannot report your own danmaku", nil)
	}

	_, err = client.InteractionReport.Create().
		SetBizType(ReportBizDanmaku).
		SetItemID(int64(row.ID)).
		SetReporterID(user.ID).
		SetReasonCode(s.ReasonCode).
		SetDetail(strings.TrimSpace(s.Detail)).
		Save(ctx)
	if err != nil {
		if ent.IsConstraintError(err) {
			return nil, danmakuError(serializer.CodeDanmakuReportDuplicate, "You already reported this danmaku", nil)
		}
		return nil, serializer.NewError(serializer.CodeDBError, "Failed to create report", err)
	}
	writeModerationLog(ctx, dep, int64(row.ID), "report", "report", strconv.Itoa(s.ReasonCode), user.ID, s.Detail)

	count, err := client.InteractionReport.Query().Where(
		entinteractionreport.BizTypeEQ(ReportBizDanmaku),
		entinteractionreport.ItemID(int64(row.ID)),
		entinteractionreport.CreatedAtGTE(time.Now().Add(-24*time.Hour)),
	).Count(ctx)
	if err != nil {
		dep.Logger().Warning("Failed to count danmaku reports: %s", err)
	}

	if count >= ReportAutoHideThreshold && row.Status == StatusPublished {
		if err := client.Danmaku.UpdateOneID(row.ID).SetStatus(StatusHidden).Exec(ctx); err != nil {
			dep.Logger().Warning("Failed to hide reported danmaku %d: %s", row.ID, err)
		} else {
			cacheInvalidateBucket(ctx, dep, row.FileID, row.PositionMs)
			cacheInvalidateRecent(dep, row.FileID)
			hub(dep).Broadcast(row.FileID, retractFrame(int64(row.ID)))
			writeModerationLog(ctx, dep, int64(row.ID), "report", "hide", "auto_threshold", 0, "")
		}
	}

	return &ReportResponse{Reported: true}, nil
}

// List returns danmaku reports for administrators.
func (s *AdminListReportsService) List(c *gin.Context) (*AdminReportListResponse, error) {
	dep := dependency.FromContext(c)
	ctx := c.Request.Context()
	client := dep.DBClient()

	page := s.Page
	if page <= 0 {
		page = 1
	}
	pageSize := s.PageSize
	if pageSize <= 0 {
		pageSize = reportDefaultPageSize
	}
	if pageSize > reportMaxPageSize {
		pageSize = reportMaxPageSize
	}

	q := client.InteractionReport.Query().Where(entinteractionreport.BizTypeEQ(ReportBizDanmaku))
	if s.Status != nil {
		q = q.Where(entinteractionreport.StatusEQ(*s.Status))
	}

	total, err := q.Clone().Count(ctx)
	if err != nil {
		return nil, serializer.NewError(serializer.CodeDBError, "Failed to count reports", err)
	}

	rows, err := q.Order(ent.Desc(entinteractionreport.FieldCreatedAt)).
		Offset((page - 1) * pageSize).
		Limit(pageSize).
		All(ctx)
	if err != nil {
		return nil, serializer.NewError(serializer.CodeDBError, "Failed to list reports", err)
	}

	items, err := buildAdminReportItems(ctx, dep, rows)
	if err != nil {
		return nil, err
	}

	return &AdminReportListResponse{
		Items:    items,
		Total:    total,
		Page:     page,
		PageSize: pageSize,
	}, nil
}

// Hide hides or restores a danmaku for administrators.
func (s *AdminHideService) Hide(c *gin.Context) (*AdminHideResponse, error) {
	dep := dependency.FromContext(c)
	admin := inventory.UserFromContext(c)
	if admin == nil || admin.ID == 0 {
		return nil, serializer.NewError(serializer.CodeCheckLogin, "Please login first", nil)
	}

	id, err := strconv.ParseInt(strings.TrimSpace(s.ID), 10, 64)
	if err != nil || id <= 0 {
		return nil, danmakuError(serializer.CodeDanmakuNotFound, "Danmaku not found", err)
	}
	if s.Hidden == nil {
		return nil, serializer.NewError(serializer.CodeParamErr, "hidden is required", nil)
	}

	ctx := c.Request.Context()
	client := dep.DBClient()

	row, err := client.Danmaku.Get(ctx, int(id))
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, danmakuError(serializer.CodeDanmakuNotFound, "Danmaku not found", nil)
		}
		return nil, serializer.NewError(serializer.CodeDBError, "Failed to load danmaku", err)
	}
	if row.Status == StatusDeleted {
		return nil, danmakuError(serializer.CodeDanmakuNotFound, "Danmaku not found", nil)
	}

	target := StatusPublished
	if *s.Hidden {
		target = StatusHidden
	}

	if row.Status != target {
		if err := client.Danmaku.UpdateOneID(row.ID).SetStatus(target).Exec(ctx); err != nil {
			return nil, serializer.NewError(serializer.CodeDBError, "Failed to update danmaku", err)
		}
		cacheInvalidateBucket(ctx, dep, row.FileID, row.PositionMs)
		cacheInvalidateRecent(dep, row.FileID)
		if target == StatusHidden {
			hub(dep).Broadcast(row.FileID, retractFrame(int64(row.ID)))
			writeModerationLog(ctx, dep, int64(row.ID), "admin", "hide", "", admin.ID, "")
		} else {
			writeModerationLog(ctx, dep, int64(row.ID), "admin", "restore", "", admin.ID, "")
		}
	}

	if *s.Hidden {
		now := time.Now()
		if _, err := client.InteractionReport.Update().
			Where(
				entinteractionreport.BizTypeEQ(ReportBizDanmaku),
				entinteractionreport.ItemID(int64(row.ID)),
				entinteractionreport.StatusEQ(0),
			).
			SetStatus(1).
			SetHandledBy(admin.ID).
			SetHandledAt(now).
			Save(ctx); err != nil {
			dep.Logger().Warning("Failed to mark danmaku reports as handled: %s", err)
		}
	}

	return &AdminHideResponse{ID: int64(row.ID), Status: target}, nil
}

func buildAdminReportItems(ctx context.Context, dep dependency.Dep, rows []*ent.InteractionReport) ([]*AdminReportItem, error) {
	reporters := make(map[int]*DanmakuOwner)
	danmakuIDs := make([]int, 0, len(rows))
	reporterIDs := make([]int, 0, len(rows))
	seenReporters := make(map[int]struct{}, len(rows))
	seenDanmaku := make(map[int]struct{}, len(rows))

	for _, row := range rows {
		if _, ok := seenReporters[row.ReporterID]; !ok {
			seenReporters[row.ReporterID] = struct{}{}
			reporterIDs = append(reporterIDs, row.ReporterID)
		}
		if _, ok := seenDanmaku[int(row.ItemID)]; !ok {
			seenDanmaku[int(row.ItemID)] = struct{}{}
			danmakuIDs = append(danmakuIDs, int(row.ItemID))
		}
	}

	client := dep.DBClient()
	if len(reporterIDs) > 0 {
		users, err := client.User.Query().Where(entuser.IDIn(reporterIDs...)).All(ctx)
		if err != nil {
			return nil, serializer.NewError(serializer.CodeDBError, "Failed to load reporters", err)
		}
		for _, user := range users {
			reporters[user.ID] = &DanmakuOwner{
				ID:     hashid.EncodeUserID(dep.HashIDEncoder(), user.ID),
				Nick:   user.Nick,
				Avatar: user.Avatar,
			}
		}
	}

	danmakuMap := make(map[int64]*DanmakuItem, len(danmakuIDs))
	if len(danmakuIDs) > 0 {
		danmakuRows, err := client.Danmaku.Query().Where(entdanmaku.IDIn(danmakuIDs...)).All(ctx)
		if err != nil {
			return nil, serializer.NewError(serializer.CodeDBError, "Failed to load reported danmaku", err)
		}
		owners, err := loadOwners(ctx, client, danmakuRows)
		if err != nil {
			return nil, serializer.NewError(serializer.CodeDBError, "Failed to load danmaku authors", err)
		}
		for _, row := range danmakuRows {
			danmakuMap[int64(row.ID)] = buildItem(dep, row, owners[row.OwnerID], false)
		}
	}

	items := make([]*AdminReportItem, 0, len(rows))
	for _, row := range rows {
		items = append(items, &AdminReportItem{
			ID:         int64(row.ID),
			BizType:    row.BizType,
			ItemID:     row.ItemID,
			ReasonCode: row.ReasonCode,
			Detail:     row.Detail,
			Status:     row.Status,
			CreatedAt:  row.CreatedAt.UnixMilli(),
			Reporter:   reporters[row.ReporterID],
			Danmaku:    danmakuMap[row.ItemID],
		})
	}
	return items, nil
}
