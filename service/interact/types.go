package interact

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/cloudreve/Cloudreve/v4/service/explorer"
)

const (
	// BizTypeVideo is the only enabled business type for now. Comment likes can
	// be enabled later without changing the storage layout.
	BizTypeVideo   = "video"
	BizTypeComment = "comment"

	likeActionLike   = 1
	likeActionCancel = 0

	// likeCacheTTL is the hot data TTL used by both relation and counter keys.
	likeCacheTTL = 7 * 24 * 60 * 60

	// userLikeListLimit caps the number of entries kept in a user's like ZSet.
	// Older entries fall back to the database.
	userLikeListLimit = 1000

	defaultLikePageSize = 20
	maxLikePageSize     = 100

	repeatSubmitLockSeconds = 3
	userRateLimitPerMinute  = 60
)

const (
	likeRelationKeyPrefix = "like:relation:"
	likeRelationLoadedKey = "like:relation:loaded:"
	likeCountKeyPrefix    = "like:count:"
	userLikeKeyPrefix     = "user_like:"
	userLikeLoadedKey     = "user_like:loaded:"
	repeatSubmitKeyPrefix = "repeat:"
)

type (
	// LikeItemID accepts the item ID either as a JSON string (HashID or numeric
	// string) or as a JSON number. The file list API returns HashID strings while
	// the like list API returns numeric IDs, so both shapes must be accepted or
	// the request fails to bind before reaching the service.
	LikeItemID string

	// LikeResponse is the response of the like/unlike API.
	LikeResponse struct {
		Liked     bool  `json:"liked"`
		LikeCount int64 `json:"likeCount"`
	}

	// LikeStatusResponse is the response of the like status API.
	LikeStatusResponse struct {
		Liked bool `json:"liked"`
	}

	// LikeItem is one entry in a user's "liked" list.
	LikeItem struct {
		BizType   string                        `json:"bizType"`
		ItemID    int64                         `json:"itemId"`
		LikedAt   int64                         `json:"likedAt"`
		LikeCount int64                         `json:"likeCount"`
		File      *explorer.FileWithUrlResponse `json:"file,omitempty"`
	}

	// ListLikeResponse is the response of the like list API.
	ListLikeResponse struct {
		Items      []*LikeItem `json:"items"`
		NextCursor int         `json:"nextCursor"`
		HasMore    bool        `json:"hasMore"`
	}

	// userLikeEntry is the cached representation of a liked item.
	userLikeEntry struct {
		BizType string
		ItemID  int64
		LikedAt time.Time
	}
)

// UnmarshalJSON accepts both `"leTR"` and `123` for itemId. Numbers are kept as
// their decimal representation so the same resolution logic applies.
func (id *LikeItemID) UnmarshalJSON(data []byte) error {
	raw := strings.TrimSpace(string(data))
	if raw == "" || raw == "null" {
		return nil
	}

	if raw[0] == '"' {
		var value string
		if err := json.Unmarshal(data, &value); err != nil {
			return err
		}
		*id = LikeItemID(value)
		return nil
	}

	var number json.Number
	if err := json.Unmarshal(data, &number); err != nil {
		return err
	}
	*id = LikeItemID(number.String())
	return nil
}

func relationKey(bizType string, itemID int64) string {
	return likeRelationKeyPrefix + bizType + ":" + strconv.FormatInt(itemID, 10)
}

func relationLoadedMarkerKey(bizType string, itemID int64) string {
	return likeRelationLoadedKey + bizType + ":" + strconv.FormatInt(itemID, 10)
}

func countKey(bizType string, itemID int64) string {
	return likeCountKeyPrefix + bizType + ":" + strconv.FormatInt(itemID, 10)
}

func userLikeKey(userID int) string {
	return userLikeKeyPrefix + strconv.Itoa(userID)
}

func userLikeLoadedMarkerKey(userID int) string {
	return userLikeLoadedKey + strconv.Itoa(userID)
}

// repeatSubmitKey scopes the lock to the target item as well: liking different
// items in a row must not be rejected, only duplicate submissions of the same
// item.
func repeatSubmitKey(userID int, path, bizType string, itemID int64) string {
	return repeatSubmitKeyPrefix + strconv.Itoa(userID) + ":" + path + ":" + bizType + ":" + strconv.FormatInt(itemID, 10)
}

func userLikeMember(bizType string, itemID int64) string {
	return bizType + ":" + strconv.FormatInt(itemID, 10)
}

func splitUserLikeMember(member string) (string, int64, bool) {
	idx := strings.LastIndexByte(member, ':')
	if idx <= 0 || idx == len(member)-1 {
		return "", 0, false
	}

	itemID, err := strconv.ParseInt(member[idx+1:], 10, 64)
	if err != nil {
		return "", 0, false
	}

	return member[:idx], itemID, true
}

func normalizeBizType(bizType string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(bizType))
	switch normalized {
	case BizTypeVideo, BizTypeComment:
		return normalized, nil
	default:
		return "", errInvalidBizType
	}
}
