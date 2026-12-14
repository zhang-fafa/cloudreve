package danmaku

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudreve/Cloudreve/v4/pkg/cache"
	"github.com/cloudreve/Cloudreve/v4/pkg/logging"
	"github.com/gomodule/redigo/redis"
)

const (
	// SendBufferSize is the per-connection outgoing buffer. When the buffer is
	// full new messages are dropped for that client so a slow consumer cannot
	// block the room.
	SendBufferSize = 256

	// MaxConnectionsPerRoom limits local connections per room per instance.
	MaxConnectionsPerRoom = 5000

	// MaxConnectionsPerUser limits connections of one user in a room. The
	// oldest connection is closed when the limit is exceeded.
	MaxConnectionsPerUser = 3

	// maxOverflowBeforeClose closes a client after its buffer stayed full for
	// this many consecutive broadcasts.
	maxOverflowBeforeClose = 10
)

// ErrRoomFull is returned when a room reached its local connection limit.
var ErrRoomFull = &RoomFullError{}

// RoomFullError indicates the room cannot accept more connections.
type RoomFullError struct{}

func (e *RoomFullError) Error() string {
	return "danmaku room is full"
}

// Envelope is the cross-instance broadcast wrapper published to Redis.
type Envelope struct {
	FileID  int             `json:"fileId"`
	Origin  string          `json:"origin"`
	Payload json.RawMessage `json:"payload"`
}

// Client is one local realtime connection of a user watching a video.
type Client struct {
	ID     string
	UserID int
	FileID int

	// Send carries serialized server-to-client frames.
	Send chan []byte

	joinedAt  time.Time
	overflow  atomic.Int64
	done      chan struct{}
	closeOnce sync.Once
}

// NewClient creates a client with an initialized send buffer.
func NewClient(id string, userID, fileID int) *Client {
	return &Client{
		ID:       id,
		UserID:   userID,
		FileID:   fileID,
		Send:     make(chan []byte, SendBufferSize),
		joinedAt: time.Now(),
		done:     make(chan struct{}),
	}
}

// Done is closed when the client is closed.
func (c *Client) Done() <-chan struct{} {
	return c.done
}

// Close marks the client as closed. It is safe to call multiple times.
func (c *Client) Close() {
	c.closeOnce.Do(func() {
		close(c.done)
	})
}

// Enqueue writes a frame without blocking. When the client buffer is full the
// oldest frame is discarded to make room. The second return value reports
// whether the frame was enqueued.
func (c *Client) Enqueue(payload []byte) bool {
	select {
	case <-c.done:
		return false
	case c.Send <- payload:
		c.overflow.Store(0)
		return true
	default:
	}

	// Drop the oldest frame and retry.
	select {
	case <-c.Send:
	default:
	}

	select {
	case <-c.done:
		return false
	case c.Send <- payload:
		if c.overflow.Add(1) >= maxOverflowBeforeClose {
			c.Close()
		}
		return true
	default:
		if c.overflow.Add(1) >= maxOverflowBeforeClose {
			c.Close()
		}
		return false
	}
}

type room struct {
	clients map[*Client]struct{}
	sub     *subscriber
}

type subscriber struct {
	psc       redis.PubSubConn
	closeOnce sync.Once
}

func (s *subscriber) Close() {
	s.closeOnce.Do(func() {
		_ = s.psc.Close()
	})
}

// Hub keeps track of local rooms and bridges messages between instances via
// Redis Pub/Sub. A single Hub is shared by the whole process.
type Hub struct {
	mu         sync.Mutex
	rooms      map[int]*room
	instanceID string
	kv         cache.Driver
	logger     logging.Logger
}

// NewHub creates a Hub.
func NewHub(kv cache.Driver, logger logging.Logger) *Hub {
	return &Hub{
		rooms:      make(map[int]*room),
		instanceID: randomID(),
		kv:         kv,
		logger:     logger,
	}
}

// InstanceID returns the identifier of this process.
func (h *Hub) InstanceID() string {
	return h.instanceID
}

// Join adds a client to a room, subscribing to the Redis channel when this is
// the first local connection of the room.
func (h *Hub) Join(c *Client) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	r, ok := h.rooms[c.FileID]
	if !ok {
		r = &room{clients: make(map[*Client]struct{})}
		h.rooms[c.FileID] = r
	}

	if len(r.clients) >= MaxConnectionsPerRoom {
		return ErrRoomFull
	}

	if r.sub == nil {
		h.subscribeLocked(c.FileID, r)
	}

	r.clients[c] = struct{}{}
	h.enforceUserLimitLocked(r, c)
	return nil
}

func (h *Hub) enforceUserLimitLocked(r *room, joined *Client) {
	sameUser := make([]*Client, 0, 4)
	for existing := range r.clients {
		if existing.UserID == joined.UserID {
			sameUser = append(sameUser, existing)
		}
	}
	if len(sameUser) <= MaxConnectionsPerUser {
		return
	}

	sort.Slice(sameUser, func(i, j int) bool {
		return sameUser[i].joinedAt.Before(sameUser[j].joinedAt)
	})
	for _, stale := range sameUser[:len(sameUser)-MaxConnectionsPerUser] {
		stale.Close()
	}
}

// Leave removes a client from its room, unsubscribing when the room becomes
// empty.
func (h *Hub) Leave(c *Client) {
	h.mu.Lock()
	defer h.mu.Unlock()

	r, ok := h.rooms[c.FileID]
	if !ok {
		return
	}

	delete(r.clients, c)
	if len(r.clients) > 0 {
		return
	}

	if r.sub != nil {
		r.sub.Close()
	}
	delete(h.rooms, c.FileID)
}

// LocalConnectionCount returns the number of local connections in a room.
func (h *Hub) LocalConnectionCount(fileID int) int {
	h.mu.Lock()
	defer h.mu.Unlock()

	if r, ok := h.rooms[fileID]; ok {
		return len(r.clients)
	}
	return 0
}

// Broadcast delivers a frame to local clients and publishes it to other
// instances. The frame is delivered exactly as provided.
func (h *Hub) Broadcast(fileID int, payload []byte) {
	h.broadcastLocal(fileID, payload)
	h.publish(fileID, payload)
}

func (h *Hub) broadcastLocal(fileID int, payload []byte) {
	h.mu.Lock()
	r, ok := h.rooms[fileID]
	if !ok {
		h.mu.Unlock()
		return
	}
	clients := make([]*Client, 0, len(r.clients))
	for c := range r.clients {
		clients = append(clients, c)
	}
	h.mu.Unlock()

	for _, c := range clients {
		if !c.Enqueue(payload) {
			// Slow client: drop this frame. The client keeps receiving future
			// frames and the room is never blocked by one consumer.
			if h.logger != nil {
				h.logger.Debug("Danmaku frame dropped for slow client %s in room %d", c.ID, fileID)
			}
		}
	}
}

func (h *Hub) publish(fileID int, payload []byte) {
	conn := h.redisConn()
	if conn == nil {
		return
	}
	defer conn.Close()

	env, err := json.Marshal(Envelope{
		FileID:  fileID,
		Origin:  h.instanceID,
		Payload: payload,
	})
	if err != nil {
		return
	}

	if _, err := conn.Do("PUBLISH", channelName(fileID), env); err != nil && h.logger != nil {
		h.logger.Warning("Failed to publish danmaku to Redis room %d: %s", fileID, err)
	}
}

func (h *Hub) subscribeLocked(fileID int, r *room) {
	conn := h.redisConn()
	if conn == nil {
		return
	}

	psc := redis.PubSubConn{Conn: conn}
	if err := psc.Subscribe(channelName(fileID)); err != nil {
		_ = psc.Close()
		if h.logger != nil {
			h.logger.Warning("Failed to subscribe danmaku room %d: %s", fileID, err)
		}
		return
	}

	sub := &subscriber{psc: psc}
	r.sub = sub

	go h.consume(fileID, sub)
}

func (h *Hub) consume(fileID int, sub *subscriber) {
	defer sub.Close()

	for {
		switch v := sub.psc.Receive().(type) {
		case redis.Message:
			var env Envelope
			if err := json.Unmarshal(v.Data, &env); err != nil {
				continue
			}
			if env.Origin == h.instanceID || env.FileID != fileID {
				continue
			}
			h.broadcastLocal(fileID, env.Payload)
		case redis.Subscription:
			// Subscription confirmation, nothing to do.
			continue
		case error:
			if h.logger != nil {
				h.logger.Warning("Danmaku room %d subscription closed: %s", fileID, v)
			}
			return
		default:
			continue
		}
	}
}

type redisConnProvider interface {
	Conn() redis.Conn
}

func (h *Hub) redisConn() redis.Conn {
	if h.kv == nil {
		return nil
	}
	provider, ok := h.kv.(redisConnProvider)
	if !ok {
		return nil
	}
	return provider.Conn()
}

func channelName(fileID int) string {
	return "danmaku:room:" + strconv.Itoa(fileID)
}

func randomID() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "instance"
	}
	return hex.EncodeToString(buf)
}
