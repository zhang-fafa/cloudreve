package danmaku

import (
	"context"
	"sync"

	"github.com/cloudreve/Cloudreve/v4/application/dependency"
	rtdanmaku "github.com/cloudreve/Cloudreve/v4/pkg/danmaku"
	"github.com/cloudreve/Cloudreve/v4/pkg/serializer"
)

const (
	// StatusPending means the danmaku is waiting for moderation and is only
	// visible to its author.
	StatusPending = 0
	// StatusPublished means the danmaku is visible to everyone.
	StatusPublished = 1
	// StatusRejected means moderation rejected the danmaku.
	StatusRejected = 2
	// StatusDeleted means the author or an administrator deleted the danmaku.
	StatusDeleted = 3
	// StatusHidden means the danmaku was hidden after reports or by an admin.
	StatusHidden = 4

	// ModeScroll is a right-to-left danmaku.
	ModeScroll = 1
	// ModeTop is a fixed danmaku at the top of the player.
	ModeTop = 2
	// ModeBottom is a fixed danmaku at the bottom of the player.
	ModeBottom = 3

	// DefaultColor is white.
	DefaultColor = 0xFFFFFF
	// DefaultFontSize is the normal size.
	DefaultFontSize = 1

	// MaxContentLength is the rune limit for scrolling danmaku.
	MaxContentLength = 50
	// MaxFixedContentLength is the rune limit for top/bottom danmaku.
	MaxFixedContentLength = 30
	// MaxPageSize is the maximum number of items returned in one list request.
	MaxPageSize = 200
	// DefaultPageSize is the default list page size.
	DefaultPageSize = 100

	// BucketSizeMs is the segment cache bucket size.
	BucketSizeMs = 30000
	// MaxBucketsPerRequest limits a list request to 90 seconds.
	MaxBucketsPerRequest = 3
	// SegmentCacheSize is the maximum number of items kept per bucket.
	SegmentCacheSize = 200
	// RecentCacheSize is the maximum number of recent items kept per file.
	RecentCacheSize = 200
	// RecentWindowMs is the reconnect replay window.
	RecentWindowMs = 30000

	// WSTicketTTL is the lifetime of a one-time websocket ticket.
	WSTicketTTL = 60
	// MaxUserDailyDanmaku limits how many danmaku a user can send per day.
	MaxUserDailyDanmaku = 200
	// MaxUserMinuteDanmaku limits how many danmaku a user can send per minute.
	MaxUserMinuteDanmaku = 20
	// UserSendIntervalMs is the minimum interval between two sends.
	UserSendIntervalMs = 2000
	// ReportAutoHideThreshold is the number of distinct reporters within 24
	// hours that hides an item automatically.
	ReportAutoHideThreshold = 3
)

var allowedColors = map[int]struct{}{
	0xFFFFFF: {},
	0xFF0000: {},
	0x00FF00: {},
	0x0000FF: {},
	0xFFFF00: {},
	0xFF00FF: {},
	0x00FFFF: {},
	0xFF8800: {},
}

type (
	// SendParamCtx is the context key of SendService.
	SendParamCtx struct{}
	// ListParamCtx is the context key of ListService.
	ListParamCtx struct{}
	// DeleteParamCtx is the context key of DeleteService.
	DeleteParamCtx struct{}
	// WSTicketParamCtx is the context key of WSTicketService.
	WSTicketParamCtx struct{}
	// WSConnectParamCtx is the context key of WSConnectService.
	WSConnectParamCtx struct{}
	// StreamParamCtx is the context key of StreamService.
	StreamParamCtx struct{}
	// ReportParamCtx is the context key of ReportService.
	ReportParamCtx struct{}

	// SendService creates a danmaku on a video.
	SendService struct {
		FileID      string `json:"fileId" binding:"required"`
		Content     string `json:"content" binding:"required"`
		PositionMs  int    `json:"positionMs"`
		Mode        int    `json:"mode"`
		Color       int    `json:"color"`
		FontSize    int    `json:"fontSize"`
		ClientMsgID string `json:"clientMsgId" binding:"max=64"`
	}

	// ListService lists danmaku in a time window.
	ListService struct {
		FileID   string `form:"fileId" binding:"required"`
		FromMs   int    `form:"fromMs"`
		ToMs     int    `form:"toMs"`
		Cursor   string `form:"cursor"`
		PageSize int    `form:"pageSize"`
	}

	// DeleteService deletes a danmaku owned by the current user or by an admin.
	DeleteService struct {
		ID string `uri:"id" binding:"required"`
	}

	// WSTicketService issues a one-time websocket ticket.
	WSTicketService struct {
		FileID string `json:"fileId" binding:"required"`
	}

	// WSConnectService upgrades an HTTP request to a websocket connection.
	WSConnectService struct {
		FileID string `form:"fileId" binding:"required"`
		Ticket string `form:"ticket"`
	}

	// StreamParamCtx ...
	StreamService struct {
		FileID string `form:"fileId" binding:"required"`
		Ticket string `form:"ticket"`
	}

	// ReportService reports a danmaku.
	ReportService struct {
		BizType    string `json:"bizType" binding:"required"`
		ItemID     int64  `json:"itemId" binding:"required"`
		ReasonCode int    `json:"reasonCode" binding:"required,min=1,max=6"`
		Detail     string `json:"detail" binding:"max=500"`
	}

	// DanmakuOwner is the redacted author information embedded in a danmaku.
	DanmakuOwner struct {
		ID     string `json:"id"`
		Nick   string `json:"nick"`
		Avatar string `json:"avatar,omitempty"`
	}

	// DanmakuItem is the public representation of a danmaku.
	DanmakuItem struct {
		// FileID is used internally for cache routing and is never serialized.
		FileID     int           `json:"-"`
		ID         int64         `json:"id"`
		Content    string        `json:"content"`
		PositionMs int           `json:"positionMs"`
		Mode       int           `json:"mode"`
		Color      int           `json:"color"`
		FontSize   int           `json:"fontSize"`
		Status     int           `json:"status"`
		CreatedAt  int64         `json:"createdAt"`
		Owner      *DanmakuOwner `json:"owner,omitempty"`
		Self       bool          `json:"self,omitempty"`
	}

	// SendResponse is the response of the send API and websocket ack.
	SendResponse struct {
		ID         int64 `json:"id"`
		Status     int   `json:"status"`
		PositionMs int   `json:"positionMs"`
		CreatedAt  int64 `json:"createdAt"`
	}

	// ListResponse is the response of the list API.
	ListResponse struct {
		Items      []*DanmakuItem `json:"items"`
		NextCursor string         `json:"nextCursor"`
		HasMore    bool           `json:"hasMore"`
	}

	// WSTicketResponse is the response of the ws-ticket API.
	WSTicketResponse struct {
		Ticket    string `json:"ticket"`
		ExpiresIn int    `json:"expiresIn"`
		WSURL     string `json:"wsUrl"`
	}

	// ReportResponse is the response of reporting a danmaku.
	ReportResponse struct {
		Reported bool `json:"reported"`
	}

	// wsTicket is the payload stored in the KV store for a one-time ticket.
	wsTicket struct {
		UserID int `json:"userId"`
		FileID int `json:"fileId"`
	}

	// cursor encodes the position and ID of the last returned danmaku.
	cursor struct {
		PositionMs int
		ID         int64
	}
)

var (
	sharedHub     *rtdanmaku.Hub
	sharedHubOnce sync.Once
)

// hub returns the process-wide realtime hub.
func hub(dep dependency.Dep) *rtdanmaku.Hub {
	sharedHubOnce.Do(func() {
		sharedHub = rtdanmaku.NewHub(dep.KV(), dep.Logger())
	})
	return sharedHub
}

func danmakuError(code int, msg string, err error) error {
	return serializer.NewError(code, msg, err)
}

// contextWithDep returns a context carrying the dependency manager. It is used
// by websocket and SSE handlers after the gin request context is no longer
// available.
func contextWithDep(ctx context.Context, dep dependency.Dep) context.Context {
	if _, ok := ctx.Value(dependency.DepCtx{}).(dependency.Dep); ok {
		return ctx
	}
	return dep.ForkWithLogger(ctx, dep.Logger())
}
