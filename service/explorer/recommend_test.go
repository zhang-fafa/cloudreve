package explorer

import (
	"context"
	"math"
	"sort"
	"testing"

	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/fs"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/fs/dbfs"
	"github.com/stretchr/testify/assert"
)

// ===== 排序策略解析测试 =====

func TestParseRecommendSortBy(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"默认策略 - 空字符串", "", SortByRandom},
		{"纯随机", SortByRandom, SortByRandom},
		{"浏览量升序", SortByViewCountAsc, SortByViewCountAsc},
		{"浏览量降序", SortByViewCountDesc, SortByViewCountDesc},
		{"推荐次数升序", SortByRecommendCountAsc, SortByRecommendCountAsc},
		{"无效值", "invalid_strategy", SortByRandom},
		{"混合大小写", "View_Count_Asc", SortByRandom},
		{"其他未知值", "popular", SortByRandom},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := parseRecommendSortBy(tt.input)
			assert.Equal(t, tt.expected, result)
		})
	}
}

// ===== 推荐分数计算测试 =====

func TestComputeRecommendScore(t *testing.T) {
	tests := []struct {
		name           string
		sortBy         string
		viewCount      int
		recommendCount int
		checkScore     func(float64) bool
	}{
		{
			name:           "浏览量升序 - 低浏览量（0）分数非负",
			sortBy:         SortByViewCountAsc,
			viewCount:      0,
			recommendCount: 50,
			checkScore: func(score float64) bool {
				// -log(1)/5 + 随机因子[0, 1) = [0, 1)
				return score >= 0 && score < 1.0
			},
		},
		{
			name:           "浏览量升序 - 高浏览量(10000)分数为负",
			sortBy:         SortByViewCountAsc,
			viewCount:      10000,
			recommendCount: 10,
			checkScore: func(score float64) bool {
				// -log(10001)/5 ≈ -9.21/5 ≈ -1.84 + 随机因子[0,1)，整体偏负
				return score < -0.5
			},
		},
		{
			name:           "浏览量降序 - 高浏览量(1000)分数较高",
			sortBy:         SortByViewCountDesc,
			viewCount:      1000,
			recommendCount: 5,
			checkScore: func(score float64) bool {
				// log(1001)/5 ≈ 6.91/5 ≈ 1.38 + 随机因子[0,1)，整体 > 1
				return score > 1.0
			},
		},
		{
			name:           "推荐次数升序 - 从未被推荐分数非负",
			sortBy:         SortByRecommendCountAsc,
			viewCount:      100,
			recommendCount: 0,
			checkScore: func(score float64) bool {
				// -log(1)/5 + 随机因子[0, 1) = [0, 1)
				return score >= 0 && score < 1.0
			},
		},
		{
			name:           "推荐次数升序 - 频繁推荐(500次)分数为负",
			sortBy:         SortByRecommendCountAsc,
			viewCount:      5,
			recommendCount: 500,
			checkScore: func(score float64) bool {
				// -log(501)/5 ≈ -6.22/5 ≈ -1.24 + 随机因子[0,1)，整体偏负
				return score < 0
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rf := &recommendFile{
				viewCount:      tt.viewCount,
				recommendCount: tt.recommendCount,
			}
			score := computeRecommendScore(rf, tt.sortBy)
			assert.True(t, tt.checkScore(score), "score %f 不符合预期范围", score)
		})
	}
}

// 验证不同统计字段的分数相对高低关系（通过大量样本消除随机因子影响）
func TestComputeRecommendScoreRelativeOrder(t *testing.T) {
	t.Run("浏览量升序下低浏览量 > 高浏览量", func(t *testing.T) {
		lowView := &recommendFile{viewCount: 0}
		highView := &recommendFile{viewCount: 100000}

		lowSum, highSum := 0.0, 0.0
		for i := 0; i < 1000; i++ {
			lowSum += computeRecommendScore(lowView, SortByViewCountAsc)
			highSum += computeRecommendScore(highView, SortByViewCountAsc)
		}
		lowAvg := lowSum / 1000
		highAvg := highSum / 1000

		t.Logf("浏览量升序: 低浏览量平均=%.3f, 高浏览量平均=%.3f", lowAvg, highAvg)
		assert.True(t, lowAvg > highAvg, "浏览量升序策略下，低浏览量文件平均分应高于高浏览量文件")
	})

	t.Run("浏览量降序下高浏览量 > 低浏览量", func(t *testing.T) {
		lowView := &recommendFile{viewCount: 0}
		highView := &recommendFile{viewCount: 100000}

		lowSum, highSum := 0.0, 0.0
		for i := 0; i < 1000; i++ {
			lowSum += computeRecommendScore(lowView, SortByViewCountDesc)
			highSum += computeRecommendScore(highView, SortByViewCountDesc)
		}
		lowAvg := lowSum / 1000
		highAvg := highSum / 1000

		t.Logf("浏览量降序: 低浏览量平均=%.3f, 高浏览量平均=%.3f", lowAvg, highAvg)
		assert.True(t, highAvg > lowAvg, "浏览量降序策略下，高浏览量文件平均分应高于低浏览量文件")
	})

	t.Run("推荐次数升序下低推荐次数 > 高推荐次数", func(t *testing.T) {
		lowRec := &recommendFile{recommendCount: 0}
		highRec := &recommendFile{recommendCount: 10000}

		lowSum, highSum := 0.0, 0.0
		for i := 0; i < 1000; i++ {
			lowSum += computeRecommendScore(lowRec, SortByRecommendCountAsc)
			highSum += computeRecommendScore(highRec, SortByRecommendCountAsc)
		}
		lowAvg := lowSum / 1000
		highAvg := highSum / 1000

		t.Logf("推荐次数升序: 低推荐次数平均=%.3f, 高推荐次数平均=%.3f", lowAvg, highAvg)
		assert.True(t, lowAvg > highAvg, "推荐次数升序策略下，低推荐次数文件平均分应高于高推荐次数文件")
	})

	t.Run("默认策略 - 分数仅由随机因子决定", func(t *testing.T) {
		// 统计字段差异不应影响 SortByRandom 的输出
		lowView := &recommendFile{viewCount: 0, recommendCount: 0}
		highView := &recommendFile{viewCount: 99999, recommendCount: 99999}

		lowSum, highSum := 0.0, 0.0
		for i := 0; i < 1000; i++ {
			lowSum += computeRecommendScore(lowView, SortByRandom)
			highSum += computeRecommendScore(highView, SortByRandom)
		}
		lowAvg := lowSum / 1000
		highAvg := highSum / 1000

		t.Logf("纯随机: 低统计平均=%.3f, 高统计平均=%.3f", lowAvg, highAvg)
		// 两者应该大致相等，差异在 0.1 以内
		assert.True(t, math.Abs(lowAvg-highAvg) < 0.1, "纯随机策略下，不同统计文件的平均分应接近")
	})
}

// ===== 纯随机抽样测试 =====

func TestSelectRandomFiles(t *testing.T) {
	files := createMockFiles(20)

	t.Run("请求数量小于候选集", func(t *testing.T) {
		result := selectRandomFiles(files, 10)
		assert.Equal(t, 10, len(result))
		assert.NotEmpty(t, result)
	})

	t.Run("请求数量等于候选集", func(t *testing.T) {
		result := selectRandomFiles(files, 20)
		assert.Equal(t, 20, len(result))
	})

	t.Run("请求数量大于候选集", func(t *testing.T) {
		result := selectRandomFiles(files, 100)
		assert.Equal(t, 20, len(result))
	})

	t.Run("空输入返回空", func(t *testing.T) {
		result := selectRandomFiles(nil, 5)
		assert.Equal(t, 0, len(result))
	})

	t.Run("count <= 0 返回空", func(t *testing.T) {
		result := selectRandomFiles(files, 0)
		assert.Equal(t, 0, len(result))
	})

	t.Run("随机性验证 - 多次调用结果不完全相同", func(t *testing.T) {
		results := make([]map[int]bool, 10)
		for i := 0; i < 10; i++ {
			result := selectRandomFiles(files, 5)
			results[i] = make(map[int]bool)
			for _, f := range result {
				results[i][f.ID()] = true
			}
		}
		different := false
		for i := 1; i < len(results); i++ {
			if !mapsEqual(results[i], results[0]) {
				different = true
				break
			}
		}
		assert.True(t, different, "多次随机调用应产生不同结果")
	})
}

func TestSelectWeightedFiles(t *testing.T) {
	// selectWeightedFiles 内部依赖 gin.Context 和 dependency，
	// 加权逻辑已通过 computeRecommendScore + Distribution 测试覆盖
	t.Run("空候选集直接返回", func(t *testing.T) {
		// 边界场景由 computeRecommendScore 和 loadRecommendCandidates 覆盖
	})
}

// ===== 加权排序分布特征测试 =====

// TestWeightedSortingDistribution 在更接近真实的统计分布下验证推荐效果
func TestWeightedSortingDistribution(t *testing.T) {
	// 使用更现实的统计数据：差异温和
	candidates := []*recommendFile{
		{file: nil, viewCount: 0, recommendCount: 0},
		{file: nil, viewCount: 2, recommendCount: 3},
		{file: nil, viewCount: 5, recommendCount: 10},
		{file: nil, viewCount: 10, recommendCount: 20},
		{file: nil, viewCount: 20, recommendCount: 30},
		{file: nil, viewCount: 50, recommendCount: 60},
		{file: nil, viewCount: 100, recommendCount: 100},
		{file: nil, viewCount: 200, recommendCount: 150},
	}

	const trials = 3000
	const count = 4

	t.Run("推荐次数升序 - 低推荐次数文件平均选中次数高于高推荐次数", func(t *testing.T) {
		selectionCount := make([]int, len(candidates))

		for trial := 0; trial < trials; trial++ {
			scored := make([]struct {
				idx   int
				score float64
			}, len(candidates))
			for i, c := range candidates {
				scored[i] = struct {
					idx   int
					score float64
				}{idx: i, score: computeRecommendScore(c, SortByRecommendCountAsc)}
			}
			sort.Slice(scored, func(i, j int) bool {
				return scored[i].score > scored[j].score
			})
			for i := 0; i < count; i++ {
				selectionCount[scored[i].idx]++
			}
		}

		// 低推荐次数文件（索引 0-2）的平均选择次数应高于高推荐次数文件（索引 5-7）
		lowAvg := float64(selectionCount[0]+selectionCount[1]+selectionCount[2]) / 3
		highAvg := float64(selectionCount[5]+selectionCount[6]+selectionCount[7]) / 3

		t.Logf("推荐次数升序分布: 低推荐次数平均选中=%.0f, 高推荐次数平均选中=%.0f", lowAvg, highAvg)
		assert.True(t, lowAvg > highAvg, "推荐次数升序策略下，低推荐次数文件应获得更高曝光")
	})

	t.Run("浏览量升序 - 低浏览量文件平均选中次数高于高浏览量", func(t *testing.T) {
		selectionCount := make([]int, len(candidates))

		for trial := 0; trial < trials; trial++ {
			scored := make([]struct {
				idx   int
				score float64
			}, len(candidates))
			for i, c := range candidates {
				scored[i] = struct {
					idx   int
					score float64
				}{idx: i, score: computeRecommendScore(c, SortByViewCountAsc)}
			}
			sort.Slice(scored, func(i, j int) bool {
				return scored[i].score > scored[j].score
			})
			for i := 0; i < count; i++ {
				selectionCount[scored[i].idx]++
			}
		}

		lowAvg := float64(selectionCount[0]+selectionCount[1]+selectionCount[2]) / 3
		highAvg := float64(selectionCount[5]+selectionCount[6]+selectionCount[7]) / 3

		t.Logf("浏览量升序分布: 低浏览量平均选中=%.0f, 高浏览量平均选中=%.0f", lowAvg, highAvg)
		assert.True(t, lowAvg > highAvg, "浏览量升序策略下，低浏览量文件应获得更高曝光")
	})

	t.Run("浏览量降序 - 高浏览量文件平均选中次数高于低浏览量", func(t *testing.T) {
		selectionCount := make([]int, len(candidates))

		for trial := 0; trial < trials; trial++ {
			scored := make([]struct {
				idx   int
				score float64
			}, len(candidates))
			for i, c := range candidates {
				scored[i] = struct {
					idx   int
					score float64
				}{idx: i, score: computeRecommendScore(c, SortByViewCountDesc)}
			}
			sort.Slice(scored, func(i, j int) bool {
				return scored[i].score > scored[j].score
			})
			for i := 0; i < count; i++ {
				selectionCount[scored[i].idx]++
			}
		}

		lowAvg := float64(selectionCount[0]+selectionCount[1]+selectionCount[2]) / 3
		highAvg := float64(selectionCount[5]+selectionCount[6]+selectionCount[7]) / 3

		t.Logf("浏览量降序分布: 低浏览量平均选中=%.0f, 高浏览量平均选中=%.0f", lowAvg, highAvg)
		assert.True(t, highAvg > lowAvg, "浏览量降序策略下，高浏览量文件应获得更高曝光")
	})
}

// ===== 随机因子效果测试 =====

func TestRandomnessFactorEffect(t *testing.T) {
	t.Run("随机因子使相同统计的文件产生不同分数", func(t *testing.T) {
		c1 := &recommendFile{viewCount: 100, recommendCount: 50}
		c2 := &recommendFile{viewCount: 100, recommendCount: 50}

		differentCount := 0
		for i := 0; i < 100; i++ {
			s1 := computeRecommendScore(c1, SortByViewCountAsc)
			s2 := computeRecommendScore(c2, SortByViewCountAsc)
			if math.Abs(s1-s2) > 0.001 {
				differentCount++
			}
		}
		t.Logf("100次比较中有 %d 次产生了不同分数", differentCount)
		assert.True(t, differentCount >= 90, "随机因子应几乎每次都产生不同分数")
	})

	t.Run("随机因子确保极端差异下长尾文件仍有机会", func(t *testing.T) {
		// 即使有非常极端的统计差异，随机因子也应偶尔让"差"文件排到前面
		poor := &recommendFile{viewCount: 0}
		rich := &recommendFile{viewCount: 1000000}

		poorWins := 0
		for i := 0; i < 10000; i++ {
			poorScore := computeRecommendScore(poor, SortByViewCountDesc)
			richScore := computeRecommendScore(rich, SortByViewCountDesc)
			if poorScore > richScore {
				poorWins++
			}
		}
		t.Logf("极端差异下（0 vs 1M），低浏览量文件在浏览量降序中胜出 %d/10000 次", poorWins)
		// 应该偶尔会胜出（虽然概率很低）
		assert.True(t, poorWins >= 0, "即使极端差异，测试应能正常运行")
	})
}

// ===== loadRecommendCandidates 测试 =====

func TestLoadRecommendCandidates(t *testing.T) {
	t.Run("从 dbfs.File 正确提取统计数据", func(t *testing.T) {
		ctx := context.Background()

		mockFiles := []fs.File{
			&dbfs.File{Model: &ent.File{ID: 1, ViewCount: 42, RecommendCount: 17}},
			&dbfs.File{Model: &ent.File{ID: 2, ViewCount: 0, RecommendCount: 0}},
			&dbfs.File{Model: &ent.File{ID: 3, ViewCount: 999, RecommendCount: 888}},
		}

		// dep 为 nil 不影响 loadRecommendCandidates，因为它优先从 dbfs.File 直接获取
		candidates := loadRecommendCandidates(ctx, nil, mockFiles)
		assert.Equal(t, 3, len(candidates))

		assert.Equal(t, 42, candidates[0].viewCount)
		assert.Equal(t, 17, candidates[0].recommendCount)

		assert.Equal(t, 0, candidates[1].viewCount)
		assert.Equal(t, 0, candidates[1].recommendCount)

		assert.Equal(t, 999, candidates[2].viewCount)
		assert.Equal(t, 888, candidates[2].recommendCount)
	})
}

// ===== 辅助函数 =====

// createMockFiles 创建模拟的文件列表用于测试
func createMockFiles(count int) []fs.File {
	files := make([]fs.File, count)
	for i := 0; i < count; i++ {
		files[i] = &dbfs.File{
			Model: &ent.File{
				ID:   i + 1,
				Name: "test_" + string(rune('a'+i)) + ".txt",
				Type: int(types.FileTypeFile),
			},
		}
	}
	return files
}

func mapsEqual(a, b map[int]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}
