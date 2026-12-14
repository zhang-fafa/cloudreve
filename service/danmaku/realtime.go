package danmaku

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/cloudreve/Cloudreve/v4/application/dependency"
	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/inventory"
	rtdanmaku "github.com/cloudreve/Cloudreve/v4/pkg/danmaku"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/fs"
	"github.com/cloudreve/Cloudreve/v4/pkg/serializer"
	"github.com/gin-gonic/gin"
	"github.com/gofrs/uuid"
	"github.com/gorilla/websocket"
)

const (
	wsWriteWait      = 10 * time.Second
	wsPongWait       = 60 * time.Second
	wsPingPeriod     = 25 * time.Second
	wsReadLimit      = 4096
	ssePingEvery     = 15 * time.Second
	maxSendPerSecond = 5
)

type wsClientFrame struct {
	Type        string `json:"type"`
	TS          int64  `json:"ts"`
	FileID      string `json:"fileId"`
	LastEventID string `json:"lastEventId"`
	ClientMsgID string `json:"clientMsgId"`
	Content     string `json:"content"`
	PositionMs  int    `json:"positionMs"`
	Mode        int    `json:"mode"`
	Color       int    `json:"color"`
	FontSize    int    `json:"fontSize"`
}

// Create issues a one-time websocket ticket bound to the current user and file.
func (s *WSTicketService) Create(c *gin.Context) (*WSTicketResponse, error) {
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

	ticket, err := randomTicket()
	if err != nil {
		return nil, serializer.NewError(serializer.CodeInternalSetting, "Failed to issue ticket", err)
	}
	if err := storeTicket(dep, ticket, wsTicket{UserID: user.ID, FileID: fileID}); err != nil {
		return nil, serializer.NewError(serializer.CodeCacheOperation, "Failed to store ticket", err)
	}

	return &WSTicketResponse{
		Ticket:    ticket,
		ExpiresIn: WSTicketTTL,
		WSURL: "/api/v4/danmaku/ws?fileId=" + url.QueryEscape(s.FileID) +
			"&ticket=" + url.QueryEscape(ticket),
	}, nil
}

// Connect upgrades the request to a websocket connection.
func (s *WSConnectService) Connect(c *gin.Context) {
	dep := dependency.FromContext(c)
	ctx := c.Request.Context()

	if !dep.SettingProvider().DanmakuEnabled(ctx) {
		c.JSON(http.StatusOK, serializer.ErrWithDetails(c, serializer.CodeDanmakuDisabled, "Danmaku is disabled", nil))
		return
	}

	fileID, err := decodeFileID(dep, s.FileID)
	if err != nil {
		c.JSON(http.StatusOK, serializer.Err(c, err))
		return
	}

	user, err := resolveRealtimeUser(ctx, dep, c, fileID, s.Ticket)
	if err != nil {
		c.JSON(http.StatusOK, serializer.Err(c, err))
		return
	}

	file, err := loadReadableFile(ctx, dep, user, fileID)
	if err != nil {
		c.JSON(http.StatusOK, serializer.Err(c, err))
		return
	}

	upgrader := websocket.Upgrader{
		ReadBufferSize:  1024,
		WriteBufferSize: 4096,
		CheckOrigin:     originChecker(dep, c),
	}
	conn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		dep.Logger().Debug("Failed to upgrade danmaku websocket: %s", err)
		return
	}

	client := rtdanmaku.NewClient(uuid.Must(uuid.NewV4()).String(), user.ID, fileID)
	h := hub(dep)
	if err := h.Join(client); err != nil {
		_ = conn.WriteMessage(websocket.TextMessage, errorFrame(serializer.CodeDanmakuRoomFull, "Danmaku room is full"))
		_ = conn.Close()
		return
	}

	requestCtx := contextWithDep(context.Background(), dep)

	go s.writePump(dep, conn, client)

	client.Enqueue(joinedFrame(fileID))
	for _, frame := range recentFrames(dep, fileID) {
		client.Enqueue(frame)
	}

	s.readPump(requestCtx, dep, conn, client, user, file, fileID)

	h.Leave(client)
	client.Close()
	_ = conn.Close()
}

func (s *WSConnectService) readPump(ctx context.Context, dep dependency.Dep, conn *websocket.Conn,
	client *rtdanmaku.Client, user *ent.User, file fs.File, fileID int) {
	conn.SetReadLimit(wsReadLimit)
	_ = conn.SetReadDeadline(time.Now().Add(wsPongWait))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(wsPongWait))
	})

	limiter := &connectionLimiter{}
	for {
		_, message, err := conn.ReadMessage()
		if err != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(wsPongWait))

		var frame wsClientFrame
		if err := json.Unmarshal(message, &frame); err != nil {
			// Invalid JSON closes the connection as required by the protocol.
			return
		}

		switch frame.Type {
		case "ping":
			client.Enqueue(pongFrame(frame.TS))
		case "pong":
			continue
		case "leave":
			return
		case "join":
			client.Enqueue(joinedFrame(fileID))
			for _, recent := range recentFrames(dep, fileID) {
				client.Enqueue(recent)
			}
		case "send":
			if !limiter.allow() {
				client.Enqueue(errorFrame(serializer.CodeDanmakuTooFrequent, "You are sending danmaku too fast"))
				continue
			}
			s.handleSend(ctx, dep, client, user, file, fileID, &frame)
		default:
			// Unknown frames are ignored.
			continue
		}
	}
}

func (s *WSConnectService) handleSend(ctx context.Context, dep dependency.Dep, client *rtdanmaku.Client,
	user *ent.User, file fs.File, fileID int, frame *wsClientFrame) {
	params := &createParams{
		FileID:      fileID,
		Content:     frame.Content,
		PositionMs:  frame.PositionMs,
		Mode:        frame.Mode,
		Color:       frame.Color,
		FontSize:    frame.FontSize,
		ClientMsgID: strings.TrimSpace(frame.ClientMsgID),
	}

	if err := validateCreateParams(file, params); err != nil {
		code, msg := errorDetails(err)
		client.Enqueue(errorFrame(code, msg))
		return
	}

	row, _, err := createDanmaku(ctx, dep, user, params)
	if err != nil {
		code, msg := errorDetails(err)
		client.Enqueue(errorFrame(code, msg))
		return
	}

	ack, _ := json.Marshal(map[string]any{
		"type":        "ack",
		"clientMsgId": params.ClientMsgID,
		"id":          int64(row.ID),
		"status":      row.Status,
	})
	client.Enqueue(ack)
}

func (s *WSConnectService) writePump(dep dependency.Dep, conn *websocket.Conn, client *rtdanmaku.Client) {
	ticker := time.NewTicker(wsPingPeriod)
	defer ticker.Stop()

	for {
		select {
		case <-client.Done():
			_ = conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
			_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
			_ = conn.Close()
			return
		case message := <-client.Send:
			_ = conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
			if err := conn.WriteMessage(websocket.TextMessage, message); err != nil {
				client.Close()
				_ = conn.Close()
				return
			}
		case <-ticker.C:
			ping, _ := json.Marshal(map[string]any{
				"type": "ping",
				"ts":   time.Now().UnixMilli(),
			})
			_ = conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
			if err := conn.WriteMessage(websocket.TextMessage, ping); err != nil {
				client.Close()
				_ = conn.Close()
				return
			}
		}
	}
}

// Stream serves the SSE fallback of the danmaku room.
func (s *StreamService) Stream(c *gin.Context) error {
	dep := dependency.FromContext(c)
	ctx := c.Request.Context()

	if !dep.SettingProvider().DanmakuEnabled(ctx) {
		return danmakuError(serializer.CodeDanmakuDisabled, "Danmaku is disabled", nil)
	}

	fileID, err := decodeFileID(dep, s.FileID)
	if err != nil {
		return err
	}

	user, err := resolveRealtimeUser(ctx, dep, c, fileID, s.Ticket)
	if err != nil {
		return err
	}

	if _, err := loadReadableFile(ctx, dep, user, fileID); err != nil {
		return err
	}

	client := rtdanmaku.NewClient(uuid.Must(uuid.NewV4()).String(), user.ID, fileID)
	h := hub(dep)
	if err := h.Join(client); err != nil {
		return danmakuError(serializer.CodeDanmakuRoomFull, "Danmaku room is full", err)
	}
	defer func() {
		h.Leave(client)
		client.Close()
	}()

	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")
	c.Status(http.StatusOK)
	c.Writer.Flush()

	writeEvent := func(payload []byte) error {
		if _, err := fmt.Fprintf(c.Writer, "data: %s\n\n", payload); err != nil {
			return err
		}
		c.Writer.Flush()
		return nil
	}

	if err := writeEvent(joinedFrame(fileID)); err != nil {
		return nil
	}
	for _, frame := range recentFrames(dep, fileID) {
		if err := writeEvent(frame); err != nil {
			return nil
		}
	}

	ticker := time.NewTicker(ssePingEvery)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-client.Done():
			return nil
		case message := <-client.Send:
			if err := writeEvent(message); err != nil {
				return nil
			}
		case <-ticker.C:
			if _, err := fmt.Fprint(c.Writer, ": ping\n\n"); err != nil {
				return nil
			}
			c.Writer.Flush()
		}
	}
}

func resolveRealtimeUser(ctx context.Context, dep dependency.Dep, c *gin.Context, fileID int, ticket string) (*ent.User, error) {
	if ticket != "" {
		payload, ok := consumeTicket(dep, ticket)
		if !ok || payload.FileID != fileID {
			return nil, danmakuError(serializer.CodeDanmakuInvalidTicket, "Invalid or expired ticket", nil)
		}

		user, err := dep.UserClient().GetLoginUserByID(ctx, payload.UserID)
		if err != nil || user == nil || user.ID == 0 {
			return nil, danmakuError(serializer.CodeDanmakuInvalidTicket, "Invalid or expired ticket", err)
		}
		return user, nil
	}

	user := inventory.UserFromContext(c)
	if user == nil || user.ID == 0 {
		return nil, serializer.NewError(serializer.CodeCheckLogin, "Please login first", nil)
	}
	return user, nil
}

func originChecker(dep dependency.Dep, c *gin.Context) func(*http.Request) bool {
	allowed := make(map[string]struct{})
	for _, siteURL := range dep.SettingProvider().AllSiteURLs(c) {
		if siteURL == nil || siteURL.Host == "" {
			continue
		}
		allowed[strings.ToLower(siteURL.Host)] = struct{}{}
	}

	return func(r *http.Request) bool {
		origin := strings.TrimSpace(r.Header.Get("Origin"))
		if origin == "" {
			return true
		}

		parsed, err := url.Parse(origin)
		if err != nil {
			return false
		}
		host := strings.ToLower(parsed.Host)
		if strings.EqualFold(host, strings.ToLower(r.Host)) {
			return true
		}
		_, ok := allowed[host]
		return ok
	}
}

func joinedFrame(fileID int) []byte {
	payload, _ := json.Marshal(map[string]any{
		"type":       "joined",
		"room":       fmt.Sprintf("video:%d", fileID),
		"serverTime": time.Now().UnixMilli(),
	})
	return payload
}

func pongFrame(ts int64) []byte {
	if ts <= 0 {
		ts = time.Now().UnixMilli()
	}
	payload, _ := json.Marshal(map[string]any{
		"type": "pong",
		"ts":   ts,
	})
	return payload
}

// recentFrames turns the recent cache into danmaku frames inside the reconnect
// window.
func recentFrames(dep dependency.Dep, fileID int) [][]byte {
	cutoff := time.Now().Add(-RecentWindowMs * time.Millisecond).UnixMilli()
	cached := cacheRecent(dep, fileID)

	frames := make([][]byte, 0, len(cached))
	for _, item := range cached {
		if item.CreatedAt < cutoff {
			continue
		}
		frames = append(frames, danmakuFrame(item))
	}
	return frames
}

func randomTicket() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func errorDetails(err error) (int, string) {
	var appErr serializer.AppError
	if errors.As(err, &appErr) {
		return appErr.ErrCode(), appErr.Msg
	}
	return serializer.CodeNotSet, err.Error()
}

type connectionLimiter struct {
	windowStart time.Time
	count       int
}

func (l *connectionLimiter) allow() bool {
	now := time.Now()
	if l.windowStart.IsZero() || now.Sub(l.windowStart) >= time.Second {
		l.windowStart = now
		l.count = 0
	}
	if l.count >= maxSendPerSecond {
		return false
	}
	l.count++
	return true
}
