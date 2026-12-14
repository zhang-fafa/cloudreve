package interact

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/ent/enttest"
	"github.com/cloudreve/Cloudreve/v4/ent/likerecord"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/boolset"
	"github.com/stretchr/testify/require"
)

func newTestClient(t *testing.T) *ent.Client {
	t.Helper()

	client := enttest.Open(t, "sqlite3", filepath.Join(t.TempDir(), "interact.db"))
	t.Cleanup(func() {
		require.NoError(t, client.Close())
	})

	return client
}

func TestApplyLikeChangeDBIdempotent(t *testing.T) {
	ctx := context.Background()
	client := newTestClient(t)

	event := likeEvent{
		UserID:  1,
		BizType: BizTypeVideo,
		ItemID:  1001,
		Action:  likeActionLike,
	}

	changed, err := applyLikeChangeDB(ctx, client, event)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int64(1), mustLikeCount(t, ctx, client, BizTypeVideo, 1001))

	// Duplicate like is a no-op.
	changed, err = applyLikeChangeDB(ctx, client, event)
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, int64(1), mustLikeCount(t, ctx, client, BizTypeVideo, 1001))

	// Cancelling an unknown/liked item behaves idempotently.
	cancel := event
	cancel.Action = likeActionCancel
	changed, err = applyLikeChangeDB(ctx, client, cancel)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int64(0), mustLikeCount(t, ctx, client, BizTypeVideo, 1001))

	changed, err = applyLikeChangeDB(ctx, client, cancel)
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, int64(0), mustLikeCount(t, ctx, client, BizTypeVideo, 1001))

	// Liking again restores the counter.
	changed, err = applyLikeChangeDB(ctx, client, event)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int64(1), mustLikeCount(t, ctx, client, BizTypeVideo, 1001))
}

func TestApplyLikeChangesDBBatch(t *testing.T) {
	ctx := context.Background()
	client := newTestClient(t)

	events := []likeEvent{
		{UserID: 1, BizType: BizTypeVideo, ItemID: 2001, Action: likeActionLike},
		{UserID: 2, BizType: BizTypeVideo, ItemID: 2001, Action: likeActionLike},
		{UserID: 1, BizType: BizTypeVideo, ItemID: 2001, Action: likeActionLike},
		{UserID: 1, BizType: BizTypeVideo, ItemID: 2001, Action: likeActionCancel},
	}

	require.NoError(t, applyLikeChangesDB(ctx, client, events))
	require.Equal(t, int64(1), mustLikeCount(t, ctx, client, BizTypeVideo, 2001))

	liked, err := likedDB(ctx, client, 1, BizTypeVideo, 2001)
	require.NoError(t, err)
	require.False(t, liked)

	liked, err = likedDB(ctx, client, 2, BizTypeVideo, 2001)
	require.NoError(t, err)
	require.True(t, liked)
}

func TestLikedPageDBOrdering(t *testing.T) {
	ctx := context.Background()
	client := newTestClient(t)

	base := time.Now().Add(-time.Hour)
	itemIDs := []int64{101, 102, 103}
	for i, itemID := range itemIDs {
		event := likeEvent{UserID: 1, BizType: BizTypeVideo, ItemID: itemID, Action: likeActionLike}
		changed, err := applyLikeChangeDB(ctx, client, event)
		require.NoError(t, err)
		require.True(t, changed)

		likedAt := base.Add(time.Duration(i) * time.Minute)
		_, err = client.LikeRecord.Update().
			Where(likerecord.UserIDEQ(1), likerecord.ItemIDEQ(itemID)).
			SetUpdatedAt(likedAt).
			Save(ctx)
		require.NoError(t, err)
	}

	records, hasMore, err := likedPageDB(ctx, client, 1, BizTypeVideo, 0, 2)
	require.NoError(t, err)
	require.True(t, hasMore)
	require.Len(t, records, 2)
	require.Equal(t, int64(103), records[0].ItemID)
	require.Equal(t, int64(102), records[1].ItemID)

	records, hasMore, err = likedPageDB(ctx, client, 1, BizTypeVideo, 2, 2)
	require.NoError(t, err)
	require.False(t, hasMore)
	require.Len(t, records, 1)
	require.Equal(t, int64(101), records[0].ItemID)

	// Re-liking a cancelled item moves it back to the top.
	event := likeEvent{UserID: 1, BizType: BizTypeVideo, ItemID: 102, Action: likeActionCancel}
	_, err = applyLikeChangeDB(ctx, client, event)
	require.NoError(t, err)
	event.Action = likeActionLike
	_, err = applyLikeChangeDB(ctx, client, event)
	require.NoError(t, err)

	records, _, err = likedPageDB(ctx, client, 1, BizTypeVideo, 0, 2)
	require.NoError(t, err)
	require.Equal(t, int64(102), records[0].ItemID)
}

func TestLikeCountsDBBatch(t *testing.T) {
	ctx := context.Background()
	client := newTestClient(t)

	for _, event := range []likeEvent{
		{UserID: 1, BizType: BizTypeVideo, ItemID: 301, Action: likeActionLike},
		{UserID: 2, BizType: BizTypeVideo, ItemID: 301, Action: likeActionLike},
		{UserID: 3, BizType: BizTypeVideo, ItemID: 302, Action: likeActionLike},
	} {
		_, err := applyLikeChangeDB(ctx, client, event)
		require.NoError(t, err)
	}

	counts, err := likeCountsDB(ctx, client, BizTypeVideo, []int64{301, 302, 303})
	require.NoError(t, err)
	require.Equal(t, int64(2), counts[301])
	require.Equal(t, int64(1), counts[302])
	require.Equal(t, int64(0), counts[303])
}

func TestNormalizeBizType(t *testing.T) {
	bizType, err := normalizeBizType(" VIDEO ")
	require.NoError(t, err)
	require.Equal(t, BizTypeVideo, bizType)

	bizType, err = normalizeBizType("comment")
	require.NoError(t, err)
	require.Equal(t, BizTypeComment, bizType)

	_, err = normalizeBizType("unknown")
	require.ErrorIs(t, err, errInvalidBizType)
}

func TestSplitUserLikeMember(t *testing.T) {
	bizType, itemID, ok := splitUserLikeMember("video:1001")
	require.True(t, ok)
	require.Equal(t, BizTypeVideo, bizType)
	require.Equal(t, int64(1001), itemID)

	_, _, ok = splitUserLikeMember("video")
	require.False(t, ok)

	_, _, ok = splitUserLikeMember("video:")
	require.False(t, ok)

	_, _, ok = splitUserLikeMember(":1001")
	require.False(t, ok)
}

func TestMemoryRepeatLock(t *testing.T) {
	lock := &memoryRepeatLock{entries: make(map[string]time.Time)}

	require.True(t, lock.tryAcquire("repeat:1:like"))
	require.False(t, lock.tryAcquire("repeat:1:like"))
	require.True(t, lock.tryAcquire("repeat:2:like"))

	// A failed request releases the lock so the client can retry right away.
	lock.release("repeat:1:like")
	require.True(t, lock.tryAcquire("repeat:1:like"))
}

func TestRepeatSubmitKeyIncludesItem(t *testing.T) {
	first := repeatSubmitKey(1, "like", BizTypeVideo, 101)
	second := repeatSubmitKey(1, "like", BizTypeVideo, 102)

	require.NotEqual(t, first, second)
	require.Equal(t, "repeat:1:like:video:101", first)
}

func TestLikeServiceItemIDUnmarshal(t *testing.T) {
	var service LikeService

	// The like list API returns numeric IDs, so a numeric itemId must bind too.
	require.NoError(t, json.Unmarshal([]byte(`{"bizType":"video","itemId":2,"action":1}`), &service))
	require.Equal(t, LikeItemID("2"), service.ItemID)

	// The file list API returns HashID strings.
	require.NoError(t, json.Unmarshal([]byte(`{"bizType":"video","itemId":"leTR","action":1}`), &service))
	require.Equal(t, LikeItemID("leTR"), service.ItemID)

	// Decimal numbers are rejected later by resolveItemID, not by binding.
	require.NoError(t, json.Unmarshal([]byte(`{"bizType":"video","itemId":1.5,"action":0}`), &service))
	_, err := resolveItemID(string(service.ItemID), BizTypeVideo, nil)
	require.ErrorIs(t, err, errInvalidItemID)
}

func TestUserRateLimiter(t *testing.T) {
	limiter := newUserRateLimiter()

	for i := 0; i < userRateLimitPerMinute; i++ {
		require.True(t, limiter.allow(1), "request %d should be allowed", i)
	}
	require.False(t, limiter.allow(1))
	require.True(t, limiter.allow(2))
}

func TestFileInfoDBBuildsPath(t *testing.T) {
	ctx := context.Background()
	client := newTestClient(t)

	group, err := client.Group.Create().
		SetName("test").
		SetPermissions(&boolset.BooleanSet{}).
		Save(ctx)
	require.NoError(t, err)

	user, err := client.User.Create().
		SetEmail("like@example.com").
		SetNick("like").
		SetGroupID(group.ID).
		Save(ctx)
	require.NoError(t, err)

	createFile := func(name string, parent int, fileType types.FileType) *ent.File {
		stm := client.File.Create().
			SetName(name).
			SetOwnerID(user.ID).
			SetType(int(fileType))
		if parent > 0 {
			stm.SetFileChildren(parent)
		}
		f, err := stm.Save(ctx)
		require.NoError(t, err)
		return f
	}

	root := createFile("", 0, types.FileTypeFolder)
	folder := createFile("movies", root.ID, types.FileTypeFolder)
	sub := createFile("2024", folder.ID, types.FileTypeFolder)
	video := createFile("demo.mp4", sub.ID, types.FileTypeFile)

	files, paths, err := fileInfoDB(ctx, client, []int64{int64(video.ID), int64(folder.ID)})
	require.NoError(t, err)
	require.Len(t, files, 2)
	require.Equal(t, "cloudreve://my/movies/2024/demo.mp4", paths[int64(video.ID)])
	require.Equal(t, "cloudreve://my/movies", paths[int64(folder.ID)])
}

func TestBuildFilePathSkipsRoot(t *testing.T) {
	root := &ent.File{ID: 1, Name: ""}
	folder := &ent.File{ID: 2, Name: "movies", FileChildren: 1}
	video := &ent.File{ID: 3, Name: "demo.mp4", FileChildren: 2}

	all := map[int]*ent.File{1: root, 2: folder, 3: video}
	require.Equal(t, "cloudreve://my/movies/demo.mp4", buildFilePath(video, all))
	require.Equal(t, "cloudreve://my", buildFilePath(root, all))
}

func mustLikeCount(t *testing.T, ctx context.Context, client *ent.Client, bizType string, itemID int64) int64 {
	t.Helper()

	count, err := likeCountDB(ctx, client, bizType, itemID)
	require.NoError(t, err)
	return count
}
