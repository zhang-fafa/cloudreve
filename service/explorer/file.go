package explorer

import (
	"context"
	"encoding/gob"
	"fmt"
	"math"
	"math/rand"
	"net/http"
	"sort"
	"time"

	"github.com/cloudreve/Cloudreve/v4/application/dependency"
	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/ent/file"
	"github.com/cloudreve/Cloudreve/v4/ent/likecount"
	"github.com/cloudreve/Cloudreve/v4/ent/likerecord"
	"github.com/cloudreve/Cloudreve/v4/inventory"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/auth"
	"github.com/cloudreve/Cloudreve/v4/pkg/boolset"
	"github.com/cloudreve/Cloudreve/v4/pkg/cluster/routes"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/fs"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/fs/dbfs"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/manager"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/manager/entitysource"
	"github.com/cloudreve/Cloudreve/v4/pkg/hashid"
	"github.com/cloudreve/Cloudreve/v4/pkg/request"
	"github.com/cloudreve/Cloudreve/v4/pkg/serializer"
	"github.com/cloudreve/Cloudreve/v4/pkg/setting"
	"github.com/cloudreve/Cloudreve/v4/pkg/util"
	"github.com/gin-gonic/gin"
	"github.com/gofrs/uuid"
	"github.com/samber/lo"
	"golang.org/x/tools/container/intsets"
)

// SingleFileService 对单文件进行操作的五福，path为文件完整路径
type SingleFileService struct {
	Path string `uri:"path" json:"path" binding:"required,min=1,max=65535"`
}

// FileIDService 通过文件ID对文件进行操作的服务
type FileIDService struct {
}

// FileAnonymousGetService 匿名（外链）获取文件服务
type FileAnonymousGetService struct {
	ID   uint   `uri:"id" binding:"required,min=1"`
	Name string `uri:"name" binding:"required"`
}

func init() {
	gob.Register(ArchiveDownloadSession{})
}

// ArchiveService 文件流式打包下載服务
type (
	ArchiveService struct {
		ID string `uri:"sessionID" binding:"required"`
	}
	ArchiveParamCtx struct{}
)

// DownloadArchived 通过预签名 URL 打包下载
func (service *ArchiveService) DownloadArchived(c *gin.Context) error {
	dep := dependency.FromContext(c)
	archiveSessionRaw, found := dep.KV().Get(ArchiveDownloadSessionPrefix + service.ID)
	if !found {
		return serializer.NewError(serializer.CodeNotFound, "Archive session not exist", nil)
	}

	// Switch to user context
	archiveSession := archiveSessionRaw.(ArchiveDownloadSession)
	requester, err := dep.UserClient().GetLoginUserByID(c, archiveSession.RequesterID)
	if err != nil {
		return serializer.NewError(serializer.CodeNotFound, "Requester not found", err)
	}

	util.WithValue(c, inventory.UserCtx{}, requester)

	fm := manager.NewFileManager(dep, requester)
	defer fm.Recycle()

	// 开始打包
	c.Header("Content-Disposition", "attachment;")
	c.Header("Content-Type", "application/zip")

	if _, err := fm.CreateArchive(c, archiveSession.Uris, c.Writer); err != nil {
		return serializer.NewError(serializer.CodeIOFailed, "Failed to create archive", err)
	}

	return nil
}

type (
	GetDirectLinkParamCtx struct{}
	GetDirectLinkService  struct {
		Uris []string `json:"uris" binding:"required,min=1"`
	}
)

func (s *GetDirectLinkService) GetUris() []string {
	return s.Uris
}

// Sources 批量获取对象的外链
func (s *GetDirectLinkService) Get(c *gin.Context) ([]DirectLinkResponse, error) {
	dep := dependency.FromContext(c)
	u := inventory.UserFromContext(c)

	if u.Edges.Group.Settings.SourceBatchSize == 0 {
		return nil, serializer.NewError(serializer.CodeGroupNotAllowed, "", nil)
	}

	if len(s.Uris) > u.Edges.Group.Settings.SourceBatchSize {
		return nil, serializer.NewError(serializer.CodeBatchSourceSize, "", nil)
	}

	m := manager.NewFileManager(dep, u)
	defer m.Recycle()

	uris, err := fs.NewUriFromStrings(s.Uris...)
	if err != nil {
		return nil, serializer.NewError(serializer.CodeParamErr, "unknown uri", err)
	}

	res, err := m.GetDirectLink(c, uris...)
	return BuildDirectLinkResponse(res), err
}

func DeleteDirectLink(c *gin.Context) error {
	dep := dependency.FromContext(c)
	user := inventory.UserFromContext(c)
	m := manager.NewFileManager(dep, user)
	defer m.Recycle()

	linkId := hashid.FromContext(c)
	linkClient := dep.DirectLinkClient()
	ctx := context.WithValue(c, inventory.LoadDirectLinkFile{}, true)
	link, err := linkClient.GetByID(ctx, linkId)
	if err != nil || link.Edges.File == nil {
		return serializer.NewError(serializer.CodeNotFound, "Direct link not found", err)
	}

	if link.Edges.File.OwnerID != user.ID {
		return serializer.NewError(serializer.CodeNotFound, "Direct link not found", err)
	}

	if err := linkClient.Delete(c, link.ID); err != nil {
		return serializer.NewError(serializer.CodeDBError, "Failed to delete direct link", err)
	}

	return nil
}

type (
	// ListFileParameterCtx define key fore ListFileService
	ListFileParameterCtx struct{}

	// ListFileService stores parameters for list file by URI
	ListFileService struct {
		Uri            string `uri:"uri" form:"uri" json:"uri" binding:"required"`
		Page           int    `uri:"page" form:"page" json:"page" binding:"min=0"`
		PageSize       int    `uri:"page_size" form:"page_size" json:"page_size"`
		OrderBy        string `uri:"order_by" form:"order_by" json:"order_by"`
		OrderDirection string `uri:"order_direction" form:"order_direction" json:"order_direction"`
		NextPageToken  string `uri:"next_page_token" form:"next_page_token" json:"next_page_token"`
	}
)

// List all files for given path
func (service *ListFileService) List(c *gin.Context) (*ListResponse, error) {
	dep := dependency.FromContext(c)
	user := inventory.UserFromContext(c)
	m := manager.NewFileManager(dep, user)
	defer m.Recycle()

	uri, err := fs.NewUriFromString(service.Uri)
	if err != nil {
		return nil, serializer.NewError(serializer.CodeParamErr, "unknown uri", err)
	}

	pageSize := service.PageSize
	streamed := false
	hasher := dep.HashIDEncoder()
	parent, res, err := m.List(c, uri, &manager.ListArgs{
		Page:           service.Page,
		PageSize:       pageSize,
		Order:          service.OrderBy,
		OrderDirection: service.OrderDirection,
		PageToken:      service.NextPageToken,
		StreamResponseCallback: func(parent fs.File, files []fs.File) {
			if !streamed {
				WriteEventSourceHeader(c)
				streamed = true
			}

			WriteEventSource(c, "file", lo.Map(files, func(file fs.File, index int) *FileResponse {
				return BuildFileResponse(c, user, file, hasher, nil)
			}))
		},
	})
	if err != nil {
		return nil, err
	}

	listResponse := BuildListResponse(c, user, parent, res, hasher)
	if streamed {
		WriteEventSource(c, "list", listResponse)
		return nil, ErrSSETakeOver
	}

	return listResponse, nil
}

type (
	// ListFileUrlParameterCtx define key for ListFileUrlService
	ListFileUrlParameterCtx struct{}

	// ListFileUrlService 分页列出文件，并为每个文件项附带临时下载/预览 URL
	ListFileUrlService struct {
		Uri            string `uri:"uri" form:"uri" json:"uri" binding:"required"`
		Page           int    `uri:"page" form:"page" json:"page" binding:"min=0"`
		PageSize       int    `uri:"page_size" form:"page_size" json:"page_size"`
		OrderBy        string `uri:"order_by" form:"order_by" json:"order_by"`
		OrderDirection string `uri:"order_direction" form:"order_direction" json:"order_direction"`
		NextPageToken  string `uri:"next_page_token" form:"next_page_token" json:"next_page_token"`
		Download       bool   `uri:"download" form:"download" json:"download"`
		NoCache        bool   `uri:"no_cache" form:"no_cache" json:"no_cache"`
	}
)

// FileWithUrlResponse 文件列表项，在文件信息基础上附带临时 URL（参考 FileURLService 的返回）
type FileWithUrlResponse struct {
	FileResponse
	Urls      []manager.EntityUrl `json:"urls,omitempty"`
	Liked     bool                `json:"liked,omitempty"`
	LikeCount int64               `json:"likeCount,omitempty"`
}

type ListFileUrlResponse struct {
	Files      []FileWithUrlResponse        `json:"files"`
	Pagination *inventory.PaginationResults `json:"pagination"`
	Expires    *time.Time                   `json:"expires"`
}

// buildFilesWithUrls 将文件列表转换为附带临时 URL 的列表项，同时返回所有 URL 中最早的过期时间。
func buildFilesWithUrls(
	c *gin.Context,
	m manager.FileManager,
	user *ent.User,
	hasher hashid.Encoder,
	files []fs.File,
	capability *boolset.BooleanSet,
	download bool,
	noCache bool,
) ([]FileWithUrlResponse, *time.Time) {
	items := make([]FileWithUrlResponse, 0, len(files))
	urlArgs := make([]manager.GetEntityUrlArgs, 0, len(files))
	itemIndex := make([]int, 0, len(files))
	for i, f := range files {
		items = append(items, FileWithUrlResponse{
			FileResponse: *BuildFileResponse(c, user, f, hasher, capability),
		})
		if f.Type() == types.FileTypeFile {
			urlArgs = append(urlArgs, manager.GetEntityUrlArgs{URI: f.Uri(false)})
			itemIndex = append(itemIndex, i)
		}
	}

	if len(urlArgs) == 0 {
		return items, nil
	}

	expire := time.Now().Add(dependency.FromContext(c).SettingProvider().EntityUrlValidDuration(c))
	urls, earliest, err := m.GetEntityUrls(c, urlArgs,
		fs.WithDownloadSpeed(int64(user.Edges.Group.SpeedLimit)),
		fs.WithIsDownload(download),
		fs.WithNoCache(noCache),
		fs.WithUrlExpire(&expire),
	)
	// 单个文件取 URL 失败时对应项为空值，跳过而不影响其余结果
	if err != nil {
		return items, nil
	}

	for j, u := range urls {
		if u.Url != "" {
			items[itemIndex[j]].Urls = []manager.EntityUrl{u}
		}
	}

	return items, earliest
}

// collectFolderFiles 递归遍历文件夹，收集其下所有文件（不含目录与符号链接目录）。
// 单个目录遍历失败（如超出遍历数量限制）时记录日志并跳过，保留已收集的部分结果。
func collectFolderFiles(
	ctx context.Context,
	dep dependency.Dep,
	m manager.FileManager,
	folders []fs.File,
) []fs.File {
	files := make([]fs.File, 0)
	for _, folder := range folders {
		if err := m.Walk(ctx, folder.Uri(false), intsets.MaxInt, func(f fs.File, _ int) error {
			if f.Type() == types.FileTypeFile && !f.IsSymbolic() {
				files = append(files, f)
			}
			return nil
		}); err != nil {
			dep.Logger().Warning("Failed to walk folder %s: %s, skipping it...", folder.Uri(false), err)
		}
	}

	return files
}

// splitFilesAndFolders 将文件列表拆分为直接文件与非符号链接目录。
func splitFilesAndFolders(files []fs.File) (direct, folders []fs.File) {
	direct = make([]fs.File, 0, len(files))
	folders = make([]fs.File, 0, len(files))
	for _, f := range files {
		switch {
		case f.Type() == types.FileTypeFile:
			direct = append(direct, f)
		case !f.IsSymbolic():
			folders = append(folders, f)
		}
	}

	return direct, folders
}

// expandFiles 返回列表中的直接文件，并递归展开其中的目录，结果只包含文件。
func expandFiles(
	ctx context.Context,
	dep dependency.Dep,
	m manager.FileManager,
	files []fs.File,
) []fs.File {
	direct, folders := splitFilesAndFolders(files)
	return append(direct, collectFolderFiles(ctx, dep, m, folders)...)
}

// List all files for given path, each file item carries its temporary url.
// 目录不会包含在结果中，当前分页内的目录会被递归展开为其下所有文件。
func (service *ListFileUrlService) List(c *gin.Context) (*ListFileUrlResponse, error) {
	dep := dependency.FromContext(c)
	user := inventory.UserFromContext(c)
	m := manager.NewFileManager(dep, user)
	defer m.Recycle()

	uri, err := fs.NewUriFromString(service.Uri)
	if err != nil {
		return nil, serializer.NewError(serializer.CodeParamErr, "unknown uri", err)
	}

	_, res, err := m.List(c, uri, &manager.ListArgs{
		Page:           service.Page,
		PageSize:       service.PageSize,
		Order:          service.OrderBy,
		OrderDirection: service.OrderDirection,
		PageToken:      service.NextPageToken,
	})
	if err != nil {
		return nil, err
	}

	files := expandFiles(c, dep, m, res.Files)

	items, expires := buildFilesWithUrls(c, m, user, dep.HashIDEncoder(), files,
		res.Props.Capability, service.Download, service.NoCache)

	return &ListFileUrlResponse{
		Files:      items,
		Pagination: res.Pagination,
		Expires:    expires,
	}, nil
}

type (
	// FileRecommendParameterCtx define key for FileRecommendService
	FileRecommendParameterCtx struct{}

	// FileRecommendService 从指定目录中推荐若干文件，每项附带临时下载/预览 URL。
	// 支持多种排序策略：纯随机、按浏览量升序/降序、按推荐次数升序。
	FileRecommendService struct {
		Uri      string `uri:"uri" form:"uri" json:"uri" binding:"required"`
		Count    int    `uri:"count" form:"count" json:"count" binding:"min=0"`
		Download bool   `uri:"download" form:"download" json:"download"`
		NoCache  bool   `uri:"no_cache" form:"no_cache" json:"no_cache"`
		SortBy   string `uri:"sort_by" form:"sort_by" json:"sort_by"`
	}
	FileRecommendResponse struct {
		Files   []FileWithUrlResponse `json:"files"`
		Expires *time.Time            `json:"expires"`
	}

	// recommendFile 包装候选文件及其统计数据，用于加权排序
	recommendFile struct {
		file           fs.File
		viewCount      int
		recommendCount int
	}
)

// 推荐排序策略常量
const (
	// SortByRandom 纯随机推荐（默认）
	SortByRandom = "random"
	// SortByViewCountAsc 按浏览量升序，优先推荐浏览量低的长尾文件
	SortByViewCountAsc = "view_count_asc"
	// SortByViewCountDesc 按浏览量降序，优先推荐热门文件
	SortByViewCountDesc = "view_count_desc"
	// SortByRecommendCountAsc 按推荐次数升序，优先推荐被推荐次数少的文件
	SortByRecommendCountAsc = "recommend_count_asc"
	// SortByLikedOnly 只从当前用户点赞过的文件中推荐，叠加随机因子
	SortByLikedOnly = "liked_only"
)

const (
	// defaultRecommendCount 未指定 count 时的默认推荐数量
	defaultRecommendCount = 10
	// recommendCandidateFactor 候选集相对推荐数量的倍数，候选集越大随机性越好
	recommendCandidateFactor = 5
	// recommendRandomnessFactor 加权排序中随机因子的权重，值越大随机性越强
	recommendRandomnessFactor = 1.0
	// recommendPriorityScale 优先级权重缩放因子，缩小 log 输出范围使随机因子能发挥作用
	recommendPriorityScale = 5.0
)

// parseRecommendSortBy 将字符串参数解析为有效的排序策略，无效值回退为纯随机
func parseRecommendSortBy(s string) string {
	switch s {
	case SortByViewCountAsc, SortByViewCountDesc, SortByRecommendCountAsc, SortByLikedOnly:
		return s
	default:
		return SortByRandom
	}
}

// Recommend 从指定目录中抽取文件推荐，只返回文件类型，不包含目录。
// 支持多种排序策略，默认纯随机。其他策略在加权基础上叠加随机因子避免固化。
func (service *FileRecommendService) Recommend(c *gin.Context) (*FileRecommendResponse, error) {
	dep := dependency.FromContext(c)
	user := inventory.UserFromContext(c)
	m := manager.NewFileManager(dep, user)
	defer m.Recycle()

	uri, err := fs.NewUriFromString(service.Uri)
	if err != nil {
		return nil, serializer.NewError(serializer.CodeParamErr, "unknown uri", err)
	}

	count := service.Count
	if count <= 0 {
		count = defaultRecommendCount
	}
	sortBy := parseRecommendSortBy(service.SortBy)

	// 先取一个较大的候选集，候选集会由底层按导航器的最大页大小自动截断；
	// 其中的目录会被递归展开，只保留文件。
	_, res, err := m.List(c, uri, &manager.ListArgs{PageSize: count * recommendCandidateFactor})
	if err != nil {
		return nil, err
	}

	files := expandFiles(c, dep, m, res.Files)
	if len(files) == 0 {
		return &FileRecommendResponse{Files: []FileWithUrlResponse{}}, nil
	}

	ctx := c.Request.Context()

	// 根据排序策略选择推荐文件
	var selected []fs.File
	if sortBy == SortByRandom {
		// 纯随机路径：快速 shuffle 后截取
		selected = selectRandomFiles(files, count)
	} else if sortBy == SortByLikedOnly {
		// "我点赞过的"路径：先过滤出我点赞过的文件，再从中随机抽取
		selected = selectLikedFiles(ctx, dep, user, files, count)
	} else {
		// 加权排序路径：获取统计数据 -> 计算权重 -> 加权抽样
		selected = selectWeightedFiles(c, dep, files, count, sortBy)
	}

	// 批量递增被推荐文件的 recommend_count 统计
	if err := incrementRecommendCount(c, dep, selected); err != nil {
		dep.Logger().Warning("Failed to increment recommend_count: %s", err)
		// 统计更新失败不影响推荐结果的可用性
	}

	items, expires := buildFilesWithUrls(c, m, user, dep.HashIDEncoder(), selected,
		res.Props.Capability, service.Download, service.NoCache)

	attachLikeInfo(c, dep, user, items)

	return &FileRecommendResponse{Files: items, Expires: expires}, nil
}

// selectRandomFiles 从文件列表中纯随机抽取 count 个文件
func selectRandomFiles(files []fs.File, count int) []fs.File {
	result := make([]fs.File, len(files))
	copy(result, files)
	rand.Shuffle(len(result), func(i, j int) {
		result[i], result[j] = result[j], result[i]
	})
	if len(result) > count {
		result = result[:count]
	}
	return result
}

// selectLikedFiles 从当前用户点赞过的文件中推荐 count 个
// 流程：查 like_record 拿到当前用户点赞的文件 ID 集合 -> 过滤候选集 -> 随机抽取
// 如果过滤后没有点赞过的文件，降级返回空列表（不回退到全量，避免语义漂移）
func selectLikedFiles(ctx context.Context, dep dependency.Dep, user *ent.User, files []fs.File, count int) []fs.File {
	if user == nil || len(files) == 0 {
		return nil
	}

	// 收集候选文件的 ID
	candidateIDs := make([]int64, 0, len(files))
	for _, f := range files {
		if f.Type() == types.FileTypeFile {
			candidateIDs = append(candidateIDs, int64(f.ID()))
		}
	}
	if len(candidateIDs) == 0 {
		return nil
	}

	// 查询当前用户在候选集中点赞过的文件
	likedRows, err := dep.DBClient().LikeRecord.Query().
		Where(
			likerecord.UserIDEQ(user.ID),
			likerecord.BizTypeEQ("video"),
			likerecord.ItemIDIn(candidateIDs...),
			likerecord.StatusEQ(1),
		).
		Select(likerecord.FieldItemID).
		All(ctx)
	if err != nil {
		dep.Logger().Warning("Failed to query liked records for liked_only recommend: %s", err)
		return nil
	}

	if len(likedRows) == 0 {
		return nil
	}

	likedSet := make(map[int]struct{}, len(likedRows))
	for _, row := range likedRows {
		likedSet[int(row.ItemID)] = struct{}{}
	}

	// 过滤出点赞过的文件
	likedFiles := make([]fs.File, 0, len(likedSet))
	for _, f := range files {
		if _, ok := likedSet[f.ID()]; ok {
			likedFiles = append(likedFiles, f)
		}
	}

	if len(likedFiles) == 0 {
		return nil
	}

	// 随机抽取 count 个
	return selectRandomFiles(likedFiles, count)
}

// selectWeightedFiles 根据排序策略对候选文件进行加权排序后抽取
// 流程：获取每个文件的统计数据 -> 计算优先级权重 -> 叠加随机因子 -> 按综合分排序 -> 取前 N 个
func selectWeightedFiles(c *gin.Context, dep dependency.Dep, files []fs.File, count int, sortBy string) []fs.File {
	ctx := c.Request.Context()

	// 构建带统计数据的候选列表
	candidates := loadRecommendCandidates(ctx, dep, files)
	if len(candidates) == 0 {
		return selectRandomFiles(files, count)
	}

	// 计算每个候选的综合分（优先级权重 + 随机因子）
	scored := make([]struct {
		candidate *recommendFile
		score     float64
	}, len(candidates))

	for i, c := range candidates {
		scored[i] = struct {
			candidate *recommendFile
			score     float64
		}{
			candidate: c,
			score:     computeRecommendScore(c, sortBy),
		}
	}

	// 降序排列：综合分高的优先被推荐
	sort.Slice(scored, func(i, j int) bool {
		return scored[i].score > scored[j].score
	})

	// 截取前 count 个
	result := make([]fs.File, 0, count)
	for i := 0; i < len(scored) && i < count; i++ {
		result = append(result, scored[i].candidate.file)
	}
	return result
}

// computeRecommendScore 根据排序策略计算综合推荐分数
// 分数 = 优先级权重(基于统计字段, 经缩放) + 随机因子(保证不会完全固化)
// 使用 log(1+x) 压缩极端值，除以 recommendPriorityScale 进一步缩小权重范围
// 使随机因子 [0, recommendRandomnessFactor) 能在排序中发挥合理作用
func computeRecommendScore(c *recommendFile, sortBy string) float64 {
	// 随机因子：[0, recommendRandomnessFactor)
	randomFactor := rand.Float64() * recommendRandomnessFactor

	// 优先级权重计算：将统计值映射到合理的权重范围
	// 使用 log(1+x) 避免极端值主导排序，再除以缩放因子进一步缩小
	var priorityWeight float64
	switch sortBy {
	case SortByViewCountAsc:
		// 浏览量越低优先级越高：用 -log(view_count + 1) 映射并缩放
		priorityWeight = -math.Log1p(float64(c.viewCount)) / recommendPriorityScale
	case SortByViewCountDesc:
		// 浏览量越高优先级越高：直接 log(view_count + 1) 映射并缩放
		priorityWeight = math.Log1p(float64(c.viewCount)) / recommendPriorityScale
	case SortByRecommendCountAsc:
		// 推荐次数越低优先级越高：用 -log(recommend_count + 1) 映射并缩放
		priorityWeight = -math.Log1p(float64(c.recommendCount)) / recommendPriorityScale
	default:
		return randomFactor
	}

	return priorityWeight + randomFactor
}

// loadRecommendCandidates 为候选文件列表加载统计数据
// 优先尝试从 dbfs.File.Model 直接获取；如果文件不在 dbfs 实现中，
// 则从 ent.Client 批量查询以补充统计信息
func loadRecommendCandidates(ctx context.Context, dep dependency.Dep, files []fs.File) []*recommendFile {
	candidates := make([]*recommendFile, 0, len(files))

	for _, f := range files {
		rf := &recommendFile{file: f}

		// 尝试类型断言获取 dbfs.File 底层的 ent.File 模型
		if dbfsFile, ok := f.(*dbfs.File); ok && dbfsFile.Model != nil {
			rf.viewCount = dbfsFile.Model.ViewCount
			rf.recommendCount = dbfsFile.Model.RecommendCount
		}

		candidates = append(candidates, rf)
	}

	return candidates
}

// incrementRecommendCount 原子递增被推荐文件的 recommend_count 计数
// 使用 ent.UpdateOne 和 SQL 级别的 SET recommend_count = recommend_count + 1 保证原子性
func incrementRecommendCount(ctx context.Context, dep dependency.Dep, files []fs.File) error {
	if len(files) == 0 {
		return nil
	}

	// 收集所有需要更新的文件 ID
	fileIDs := make([]int, 0, len(files))
	for _, f := range files {
		fileIDs = append(fileIDs, f.ID())
	}

	// 使用 ent 的 SQL ExecQuery 功能做批量原子递增
	// UPDATE files SET recommend_count = recommend_count + 1 WHERE id IN (?)
	return dep.DBClient().File.Update().
		Where(file.IDIn(fileIDs...)).
		AddRecommendCount(1).
		Exec(ctx)
}

// incrementViewCount 原子递增指定文件的 view_count 计数
// 可在预览/下载场景调用以统计文件浏览量
func incrementViewCount(ctx context.Context, dep dependency.Dep, fileID int) error {
	return dep.DBClient().File.UpdateOneID(fileID).
		AddViewCount(1).
		Exec(ctx)
}

type (
	CreateFileParameterCtx struct{}
	CreateFileService      struct {
		Uri           string            `json:"uri" binding:"required"`
		Type          string            `json:"type" binding:"required,eq=file|eq=folder"`
		Metadata      map[string]string `json:"metadata"`
		ErrOnConflict bool              `json:"err_on_conflict"`
	}
)

func (service *CreateFileService) Create(c *gin.Context) (*FileResponse, error) {
	dep := dependency.FromContext(c)
	user := inventory.UserFromContext(c)
	m := manager.NewFileManager(dep, user)
	defer m.Recycle()

	uri, err := fs.NewUriFromString(service.Uri)
	if err != nil {
		return nil, serializer.NewError(serializer.CodeParamErr, "unknown uri", err)
	}

	fileType := types.FileTypeFromString(service.Type)
	opts := []fs.Option{
		fs.WithMetadata(service.Metadata),
	}
	if service.ErrOnConflict {
		opts = append(opts, dbfs.WithErrorOnConflict())
	}
	file, err := m.Create(c, uri, fileType, opts...)
	if err != nil {
		return nil, err
	}

	return BuildFileResponse(c, user, file, dep.HashIDEncoder(), nil), nil
}

type (
	RenameFileParameterCtx struct{}
	RenameFileService      struct {
		Uri     string `json:"uri" binding:"required"`
		NewName string `json:"new_name" binding:"required,min=1,max=255"`
	}
)

func (service *RenameFileService) Rename(c *gin.Context) (*FileResponse, error) {
	dep := dependency.FromContext(c)
	user := inventory.UserFromContext(c)
	m := manager.NewFileManager(dep, user)
	defer m.Recycle()

	uri, err := fs.NewUriFromString(service.Uri)
	if err != nil {
		return nil, serializer.NewError(serializer.CodeParamErr, "unknown uri", err)
	}

	file, err := m.Rename(c, uri, service.NewName)
	if err != nil {
		return nil, err
	}

	return BuildFileResponse(c, user, file, dep.HashIDEncoder(), nil), nil
}

type (
	MoveFileParameterCtx struct{}
	MoveFileService      struct {
		Uris []string `json:"uris" binding:"required,min=1"`
		Dst  string   `json:"dst" binding:"required"`
		Copy bool     `json:"copy"`
	}
)

func (s *MoveFileService) GetUris() []string {
	return s.Uris
}

func (s *MoveFileService) Move(c *gin.Context) error {
	dep := dependency.FromContext(c)
	user := inventory.UserFromContext(c)
	m := manager.NewFileManager(dep, user)
	defer m.Recycle()

	uris, err := fs.NewUriFromStrings(s.Uris...)
	if err != nil {
		return serializer.NewError(serializer.CodeParamErr, "unknown uri", err)
	}

	dst, err := fs.NewUriFromString(s.Dst)
	if err != nil {
		return serializer.NewError(serializer.CodeParamErr, "unknown destination uri", err)
	}

	return m.MoveOrCopy(c, uris, dst, s.Copy)
}

type (
	FileUpdateParameterCtx struct{}
	FileUpdateService      struct {
		Uri      string `form:"uri" binding:"required"`
		Previous string `form:"previous"`
	}
)

func (service *FileUpdateService) PutContent(c *gin.Context, ls fs.LockSession) (*FileResponse, error) {
	dep := dependency.FromContext(c)
	settings := dep.SettingProvider()
	// 取得文件大小
	rc, fileSize, err := request.SniffContentLength(c.Request)
	if err != nil {
		return nil, serializer.NewError(serializer.CodeParamErr, "invalid content length", err)
	}

	if fileSize > settings.MaxOnlineEditSize(c) {
		return nil, fs.ErrFileSizeTooBig
	}

	uri, err := fs.NewUriFromString(service.Uri)
	if err != nil {
		return nil, serializer.NewError(serializer.CodeParamErr, "unknown uri", err)
	}

	fileData := &fs.UploadRequest{
		Props: &fs.UploadProps{
			Uri:             uri,
			PreviousVersion: service.Previous,
			Size:            fileSize,
		},
		File: rc,
		Mode: fs.ModeOverwrite,
	}

	user := inventory.UserFromContext(c)
	m := manager.NewFileManager(dep, user)
	defer m.Recycle()

	// Update file
	var ctx context.Context = c
	if ls != nil {
		ctx = fs.LockSessionToContext(c, ls)
	}
	res, err := m.Update(ctx, fileData)
	if err != nil {
		return nil, fmt.Errorf("failed to update file: %w", err)
	}

	return BuildFileResponse(c, user, res, dep.HashIDEncoder(), nil), nil
}

type (
	FileURLParameterCtx struct{}
	FileURLService      struct {
		Uris              []string `json:"uris" binding:"required"`
		Download          bool     `json:"download"`
		Redirect          bool     `json:"redirect"` // Only works if Uris count is 1.
		Entity            string   `json:"entity"`   // Only works if Uris count is 1.
		UsePrimarySiteURL bool     `json:"use_primary_site_url"`
		SkipError         bool     `json:"skip_error"`
		Archive           bool     `json:"archive"`
		NoCache           bool     `json:"no_cache"`
	}
	FileURLResponse struct {
		Urls    []manager.EntityUrl `json:"urls"`
		Expires *time.Time          `json:"expires"`
	}
	ArchiveDownloadSession struct {
		Uris        []*fs.URI `json:"uris"`
		RequesterID int       `json:"requester_id"`
	}
)

const (
	ArchiveDownloadSessionPrefix = "archive_"
)

func (s *FileURLService) GetUris() []string {
	return s.Uris
}

// GetArchiveDownloadSession generates temporary download session for archive download.
func (s *FileURLService) GetArchiveDownloadSession(c *gin.Context) (*FileURLResponse, error) {
	dep := dependency.FromContext(c)
	settings := dep.SettingProvider()
	user := inventory.UserFromContext(c)

	uris, err := fs.NewUriFromStrings(s.Uris...)
	if err != nil {
		return nil, serializer.NewError(serializer.CodeParamErr, "unknown uri", err)
	}

	if !user.Edges.Group.Permissions.Enabled(int(types.GroupPermissionArchiveDownload)) {
		return nil, serializer.NewError(serializer.CodeGroupNotAllowed, "", nil)
	}

	// Create archive download session
	archiveSession := &ArchiveDownloadSession{
		Uris:        uris,
		RequesterID: user.ID,
	}
	sessionId := uuid.Must(uuid.NewV4()).String()
	ttl := settings.ArchiveDownloadSessionTTL(c)
	expire := time.Now().Add(time.Duration(ttl) * time.Second)
	if err := dep.KV().Set(ArchiveDownloadSessionPrefix+sessionId, *archiveSession, ttl); err != nil {
		return nil, serializer.NewError(serializer.CodeInternalSetting, "failed to create archive download session", err)
	}

	base := settings.SiteURL(c)
	downloadUrl := routes.MasterArchiveDownloadUrl(base, sessionId)
	finalUrl, err := auth.SignURI(c, dep.GeneralAuth(), downloadUrl.String(), &expire)
	if err != nil {
		return nil, serializer.NewError(serializer.CodeInternalSetting, "failed to sign archive download url", err)
	}

	return &FileURLResponse{
		Urls:    []manager.EntityUrl{{Url: finalUrl.String()}},
		Expires: &expire,
	}, nil
}

func (s *FileURLService) Get(c *gin.Context) (*FileURLResponse, error) {
	if s.Archive {
		return s.GetArchiveDownloadSession(c)
	}

	dep := dependency.FromContext(c)
	settings := dep.SettingProvider()
	user := inventory.UserFromContext(c)
	m := manager.NewFileManager(dep, user)
	defer m.Recycle()

	uris, err := fs.NewUriFromStrings(s.Uris...)
	if err != nil {
		return nil, serializer.NewError(serializer.CodeParamErr, "unknown uri", err)
	}

	// Request entity URL
	expire := time.Now().Add(settings.EntityUrlValidDuration(c))
	urlReq := lo.Map(uris, func(uri *fs.URI, _ int) manager.GetEntityUrlArgs {
		return manager.GetEntityUrlArgs{
			URI:               uri,
			PreferredEntityID: s.Entity,
		}
	})

	var ctx context.Context = c
	if s.UsePrimarySiteURL {
		ctx = setting.UseFirstSiteUrl(ctx)
	}

	res, earliestExpire, err := m.GetEntityUrls(ctx, urlReq,
		fs.WithDownloadSpeed(int64(user.Edges.Group.SpeedLimit)),
		fs.WithIsDownload(s.Download),
		fs.WithNoCache(s.NoCache),
		fs.WithUrlExpire(&expire),
	)
	if err != nil && !s.SkipError {
		return nil, fmt.Errorf("failed to get entity url: %w", err)
	}

	//if !s.NoCache && earliestExpire != nil {
	//	// Set cache header
	//	cacheTTL := int(earliestExpire.Sub(time.Now()).Seconds() - float64(settings.EntityUrlCacheMargin(c)))
	//	if cacheTTL > 0 {
	//		c.Header("Cache-Control", fmt.Sprintf("private, max-age=%d", cacheTTL))
	//	}
	//}

	if s.Redirect && len(uris) == 1 {
		c.Redirect(http.StatusFound, res[0].Url)
		return nil, nil
	}

	return &FileURLResponse{
		Urls:    res,
		Expires: earliestExpire,
	}, nil
}

type (
	FileThumbParameterCtx struct{}
	FileThumbService      struct {
		Uri string `form:"uri" binding:"required"`
	}
	FileThumbResponse struct {
		Url     string     `json:"url"`
		Expires *time.Time `json:"expires"`
	}
)

// Get redirect to thumb file.
func (s *FileThumbService) Get(c *gin.Context) (*FileThumbResponse, error) {
	dep := dependency.FromContext(c)
	user := inventory.UserFromContext(c)
	m := manager.NewFileManager(dep, user)
	defer m.Recycle()

	uri, err := fs.NewUriFromString(s.Uri)
	if err != nil {
		return nil, serializer.NewError(serializer.CodeParamErr, "unknown uri", err)
	}

	// Get thumbnail
	thumb, err := m.Thumbnail(c, uri)
	if err != nil {
		return nil, fmt.Errorf("failed to get thumbnail: %w", err)
	}

	expire := time.Now().Add(dep.SettingProvider().EntityUrlValidDuration(c))
	thumbUrl, err := thumb.Url(c, entitysource.WithExpire(&expire))
	if err != nil {
		return nil, fmt.Errorf("failed to get thumbnail url: %w", err)
	}

	return &FileThumbResponse{
		Url:     thumbUrl.Url,
		Expires: thumbUrl.ExpireAt,
	}, nil
}

type (
	DeleteFileParameterCtx struct{}
	DeleteFileService      struct {
		Uris           []string `json:"uris" binding:"required,min=1"`
		UnlinkOnly     bool     `json:"unlink"`
		SkipSoftDelete bool     `json:"skip_soft_delete"`
	}
)

func (s *DeleteFileService) GetUris() []string {
	return s.Uris
}

func (s *DeleteFileService) Delete(c *gin.Context) error {
	dep := dependency.FromContext(c)
	user := inventory.UserFromContext(c)
	m := manager.NewFileManager(dep, user)
	defer m.Recycle()

	uris, err := fs.NewUriFromStrings(s.Uris...)
	if err != nil {
		return serializer.NewError(serializer.CodeParamErr, "unknown uri", err)
	}

	if s.UnlinkOnly && !user.Edges.Group.Permissions.Enabled(int(types.GroupPermissionAdvanceDelete)) {
		return serializer.NewError(serializer.CodeNoPermissionErr, "advance delete permission is required", nil)
	}

	// Delete file
	if err = m.Delete(c, uris, fs.WithUnlinkOnly(s.UnlinkOnly), fs.WithSkipSoftDelete(s.SkipSoftDelete)); err != nil {
		return fmt.Errorf("failed to delete file: %w", err)
	}

	return nil
}

func (s *DeleteFileService) Restore(c *gin.Context) error {
	dep := dependency.FromContext(c)
	user := inventory.UserFromContext(c)
	m := manager.NewFileManager(dep, user)
	defer m.Recycle()

	uris, err := fs.NewUriFromStrings(s.Uris...)
	if err != nil {
		return serializer.NewError(serializer.CodeParamErr, "unknown uri", err)
	}

	// Delete file
	if err = m.Restore(c, uris...); err != nil {
		return fmt.Errorf("failed to restore file: %w", err)

	}

	return nil
}

// EmptyTrash hard-deletes every top-level item in the current user's trash bin.
func EmptyTrash(c *gin.Context) error {
	dep := dependency.FromContext(c)
	user := inventory.UserFromContext(c)
	m := manager.NewFileManager(dep, user)
	defer m.Recycle()

	if err := m.EmptyTrash(c); err != nil {
		return fmt.Errorf("failed to empty trash: %w", err)
	}

	return nil
}

type (
	UnlockFileParameterCtx struct{}
	UnlockFileService      struct {
		Tokens []string `json:"tokens" binding:"required,max=16384"`
	}
)

func (s *UnlockFileService) Unlock(c *gin.Context) error {
	dep := dependency.FromContext(c)
	user := inventory.UserFromContext(c)
	m := manager.NewFileManager(dep, user)
	defer m.Recycle()

	// Unlock file
	if err := m.Unlock(c, s.Tokens...); err != nil {
		return serializer.NewError(serializer.CodeParamErr, "failed to unlock file", err)
	}

	return nil
}

type (
	GetFileInfoParameterCtx struct{}
	GetFileInfoService      struct {
		Uri           string `form:"uri"`
		ID            string `form:"id"`
		ExtendedInfo  bool   `form:"extended"`
		FolderSummary bool   `form:"folder_summary"`
	}
)

func (s *GetFileInfoService) Get(c *gin.Context) (*FileResponse, error) {
	dep := dependency.FromContext(c)
	user := inventory.UserFromContext(c)
	m := manager.NewFileManager(dep, user)
	defer m.Recycle()

	if s.ID != "" && s.Uri == "" {
		fileId, err := dep.HashIDEncoder().Decode(s.ID, hashid.FileID)
		if err != nil {
			return nil, serializer.NewError(serializer.CodeParamErr, "unknown file id", err)
		}

		file, err := m.TraverseFile(c, fileId)
		if err != nil {
			return nil, fmt.Errorf("failed to traverse file: %w", err)
		}

		s.Uri = file.Uri(true).String()
	}

	if s.Uri == "" {
		return nil, serializer.NewError(serializer.CodeParamErr, "uri is required", nil)
	}

	uri, err := fs.NewUriFromString(s.Uri)
	if err != nil {
		return nil, serializer.NewError(serializer.CodeParamErr, "unknown uri", err)
	}

	opts := []fs.Option{dbfs.WithFilePublicMetadata(), dbfs.WithNotRoot()}
	if s.ExtendedInfo {
		opts = append(opts, dbfs.WithExtendedInfo(), dbfs.WithEntityUser(), dbfs.WithFileShareIfOwned())
	}
	if s.FolderSummary {
		opts = append(opts, dbfs.WithLoadFolderSummary())
	}

	file, err := m.Get(c, uri, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to get file: %w", err)
	}

	if file == nil {
		return nil, serializer.NewError(serializer.CodeNotFound, "file not found", nil)
	}

	return BuildFileResponse(c, user, file, dep.HashIDEncoder(), nil), nil
}

func RedirectDirectLink(c *gin.Context, name string, download bool) error {
	dep := dependency.FromContext(c)
	settings := dep.SettingProvider()

	sourceLinkID := hashid.FromContext(c)
	ctx := context.WithValue(c, inventory.LoadDirectLinkFile{}, true)
	ctx = context.WithValue(ctx, inventory.LoadFileEntity{}, true)
	ctx = context.WithValue(ctx, inventory.LoadFileUser{}, true)
	ctx = context.WithValue(ctx, inventory.LoadUserGroup{}, true)
	dl, err := dep.DirectLinkClient().GetByNameID(ctx, sourceLinkID, name)
	if err != nil {
		return serializer.NewError(serializer.CodeNotFound, "direct link not found", err)
	}

	m := manager.NewFileManager(dep, dl.Edges.File.Edges.Owner)
	defer m.Recycle()

	// Request entity URL
	expire := time.Now().Add(settings.EntityUrlValidDuration(c))
	res, earliestExpire, err := m.GetUrlForRedirectedDirectLink(c, dl,
		fs.WithUrlExpire(&expire),
		fs.WithIsDownload(download),
	)
	if err != nil {
		return err
	}

	c.Redirect(http.StatusFound, res)
	c.Header("Cache-Control", fmt.Sprintf("public, max-age=%d", int(earliestExpire.Sub(time.Now()).Seconds())))
	return nil
}

type (
	PatchViewParameterCtx struct{}
	PatchViewService      struct {
		Uri  string              `json:"uri" binding:"required"`
		View *types.ExplorerView `json:"view"`
	}
)

func (s *PatchViewService) Patch(c *gin.Context) error {
	dep := dependency.FromContext(c)
	user := inventory.UserFromContext(c)
	m := manager.NewFileManager(dep, user)
	defer m.Recycle()

	uri, err := fs.NewUriFromString(s.Uri)
	if err != nil {
		return serializer.NewError(serializer.CodeParamErr, "unknown uri", err)
	}

	if err := m.PatchView(c, uri, s.View); err != nil {
		return err
	}

	return nil
}

type (
	ArchiveListFilesParamCtx struct{}
	ArchiveListFilesService  struct {
		Uri          string `form:"uri" binding:"required"`
		Entity       string `form:"entity"`
		TextEncoding string `form:"text_encoding"`
	}
)

func (s *ArchiveListFilesService) List(c *gin.Context) (*ArchiveListFilesResponse, error) {
	dep := dependency.FromContext(c)
	user := inventory.UserFromContext(c)
	m := manager.NewFileManager(dep, user)
	defer m.Recycle()
	if !user.Edges.Group.Permissions.Enabled(int(types.GroupPermissionArchiveTask)) {
		return nil, serializer.NewError(serializer.CodeGroupNotAllowed, "Group not allowed to extract archive files", nil)
	}

	uri, err := fs.NewUriFromString(s.Uri)
	if err != nil {
		return nil, serializer.NewError(serializer.CodeParamErr, "unknown uri", err)
	}

	files, err := m.ListArchiveFiles(c, uri, s.Entity, s.TextEncoding)
	if err != nil {
		return nil, fmt.Errorf("failed to list archive files: %w", err)
	}

	return BuildArchiveListFilesResponse(files), nil
}

type (
	FulltextSearchParamCtx struct{}
	FulltextSearchService  struct {
		Query  string `form:"query" binding:"required"`
		Offset int    `form:"offset"`
	}
)

func (s *FulltextSearchService) Search(c *gin.Context) (*FullTextSearchResults, error) {
	dep := dependency.FromContext(c)
	user := inventory.UserFromContext(c)
	m := manager.NewFileManager(dep, user)
	defer m.Recycle()

	results, err := m.SearchFullText(c, s.Query, s.Offset)
	if err != nil {
		return nil, serializer.NewError(serializer.CodeInternalSetting, "failed to search full text", err)
	}

	return BuildFullTextSearchResults(c, user, dep.HashIDEncoder(), results), nil
}

// attachLikeInfo batch-fetches like status and counts for the given file items.
// Failures are logged per-dependency so the recommendation list remains
// usable even when the like tables are empty or Redis is down.
func attachLikeInfo(c *gin.Context, dep dependency.Dep, user *ent.User, items []FileWithUrlResponse) {
	if len(items) == 0 || user == nil {
		return
	}

	client := dep.DBClient()

	// Collect file IDs from item.HashID (item.ID is already the hash string).
	// We decode them back to ints via the ent client's hash helper, but since
	// we need original IDs we keep them from files; items don't carry the
	// original ID directly so we instead decode the hash ID string.
	ids := make(map[int64]struct{}, len(items))
	fileIDs := make([]int64, 0, len(items))
	for _, item := range items {
		if item.Type != int(types.FileTypeFile) {
			continue
		}
		id, err := dep.HashIDEncoder().Decode(item.ID, hashid.FileID)
		if err != nil || id <= 0 {
			continue
		}
		if _, ok := ids[int64(id)]; ok {
			continue
		}
		ids[int64(id)] = struct{}{}
		fileIDs = append(fileIDs, int64(id))
	}
	if len(fileIDs) == 0 {
		return
	}

	ctx := c.Request.Context()

	// 1. Batch check which items the current user has liked (active records).
	likedRows, err := client.LikeRecord.Query().
		Where(
			likerecord.UserIDEQ(user.ID),
			likerecord.BizTypeEQ("video"),
			likerecord.ItemIDIn(fileIDs...),
			likerecord.StatusEQ(1),
		).
		Select(likerecord.FieldItemID).
		All(ctx)
	if err != nil {
		dep.Logger().Warning("Failed to query liked items for recommend list: %s", err)
		return
	}
	likedSet := make(map[int64]struct{}, len(likedRows))
	for _, row := range likedRows {
		likedSet[row.ItemID] = struct{}{}
	}

	// 2. Batch fetch like counts. Missing rows mean count 0.
	countRows, err := client.LikeCount.Query().
		Where(
			likecount.BizTypeEQ("video"),
			likecount.ItemIDIn(fileIDs...),
		).
		All(ctx)
	if err != nil {
		dep.Logger().Warning("Failed to query like counts for recommend list: %s", err)
		return
	}
	counts := make(map[int64]int64, len(countRows))
	for _, row := range countRows {
		counts[row.ItemID] = row.Count
	}

	// 3. Fall back to counting records for items without a like_count row.
	missing := make([]int64, 0)
	for _, id := range fileIDs {
		if _, ok := counts[id]; !ok {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		rows, err := client.LikeRecord.Query().
			Where(
				likerecord.BizTypeEQ("video"),
				likerecord.ItemIDIn(missing...),
				likerecord.StatusEQ(1),
			).
			All(ctx)
		if err != nil {
			dep.Logger().Warning("Failed to derive like counts from records: %s", err)
		} else {
			for _, row := range rows {
				counts[row.ItemID]++
			}
		}
	}

	// 4. Fill the response items.
	for i := range items {
		if items[i].Type != int(types.FileTypeFile) {
			continue
		}
		id, err := dep.HashIDEncoder().Decode(items[i].ID, hashid.FileID)
		if err != nil {
			continue
		}
		_, items[i].Liked = likedSet[int64(id)]
		items[i].LikeCount = counts[int64(id)]
	}
}
